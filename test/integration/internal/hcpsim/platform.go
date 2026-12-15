//go:build hcpsim

// Package hcpsim owns the lifetime and composition of a local simulator scenario.
package hcpsim

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/pkg/manifests"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/awsapi"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/imageprovider"
	"github.com/openshift/hypershift/support/statuspatching"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Topology selects real reconciliations and their infrastructure dependencies.
// Workers runs NodePool and CAPI together; registering Nodes is left to the test.
type Topology struct {
	ManagementMirrors   bool
	Guest               bool
	HostedControlPlane  bool
	IgnitionConfig      bool
	KubeAPIServerConfig bool
	GuestImagePolicy    bool
	Workers             bool
}

// Scenario defines the initial state. The harness creates inputs before starting
// watches, so an existing guest object can be tested without racing its controller.
type Scenario struct {
	Topology               Topology
	FeatureSet             configv1.FeatureSet
	HostedCluster          *hyperv1.HostedCluster
	ManagementObjects      []client.Object
	GuestObjects           []client.Object
	CPOWorkloads           []component.ControlPlaneComponent
	ReleaseImages          imageprovider.ReleaseImageProvider
	WorkerSecurityGroupEC2 awsapi.EC2API
}

// Config locates the local assets for a run. Only assets needed by the scenario are required.
type Config struct {
	HyperShiftCRDs string
	OpenShiftAPI   string
	CAPIBinary     string
	CAPICRDs       string
}

// Environment exposes the two API surfaces and the scenario's object identity.
// Guest is nil in management-only scenarios.
type Environment struct {
	Management               client.Client
	Guest                    client.Client
	Namespace                string
	ControlPlaneNamespace    string
	HostedCluster            client.ObjectKey
	ManagementKubeconfigPath string
	GuestKubeconfigPath      string
	CAPI                     CAPIProcess
	managementConfig         *rest.Config
	guestConfig              *rest.Config
	dir                      string
	cleanup                  []func() error
	closeOnce                sync.Once
	closeErr                 error
}

// Start validates the scenario, starts the APIs, seeds fixtures, and starts the
// selected controllers. A failed startup cleans up everything already started.
// The caller owns Close on success. Reconciliation results remain asynchronous.
func Start(ctx context.Context, cfg Config, scenario Scenario) (_ *Environment, err error) {
	managementCRDs, guestCRDs, err := scenario.crds(cfg)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "hcpsim-")
	if err != nil {
		return nil, fmt.Errorf("create simulator directory: %w", err)
	}
	e := &Environment{dir: dir, cleanup: []func() error{func() error { return os.RemoveAll(dir) }}}
	defer func() {
		if err != nil {
			err = errors.Join(err, e.Close())
		}
	}()
	if err = e.startAPIs(scenario.Topology.Guest, managementCRDs, guestCRDs); err != nil {
		return nil, err
	}
	if err = e.seed(ctx, scenario); err != nil {
		return nil, err
	}
	if scenario.Topology.HostedControlPlane {
		if err = e.startControllers(ctx, scenario); err != nil {
			return nil, err
		}
	}
	if scenario.Topology.Workers {
		e.CAPI, err = e.startCAPI(ctx, cfg.CAPIBinary, scenario.HostedCluster)
		if err != nil {
			return nil, err
		}
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return e, nil
}

// Close stops controllers before APIs, and removes the temporary credentials.
// It always attempts all cleanup steps and can be called more than once.
func (e *Environment) Close() error {
	e.closeOnce.Do(func() {
		for i := len(e.cleanup) - 1; i >= 0; i-- {
			e.closeErr = errors.Join(e.closeErr, e.cleanup[i]())
		}
	})
	return e.closeErr
}

func (s Scenario) validateTopology() error {
	topology := s.Topology
	switch {
	case len(s.CPOWorkloads) > 0 && (!topology.HostedControlPlane || s.ReleaseImages == nil):
		return fmt.Errorf("CPO workloads require HostedControlPlane reconciliation and release images")
	case (topology.IgnitionConfig || topology.KubeAPIServerConfig || topology.GuestImagePolicy || topology.Workers) && !topology.HostedControlPlane:
		return fmt.Errorf("ignition, kube-apiserver config, guest image policy and workers require HostedControlPlane reconciliation")
	case (topology.GuestImagePolicy || topology.Workers || len(s.GuestObjects) > 0) && !topology.Guest:
		return fmt.Errorf("guest image policy, workers and guest fixtures require a guest API")
	case topology.HostedControlPlane && (s.HostedCluster == nil || s.HostedCluster.Name == "" || s.HostedCluster.Namespace == ""):
		return fmt.Errorf("HostedControlPlane reconciliation requires a HostedCluster with a name and namespace")
	case s.HostedCluster != nil && !topology.HostedControlPlane:
		return fmt.Errorf("HostedCluster input requires HostedControlPlane reconciliation")
	case s.WorkerSecurityGroupEC2 != nil && (s.HostedCluster == nil || s.HostedCluster.Spec.Platform.Type != hyperv1.AWSPlatform || s.HostedCluster.Spec.Platform.AWS == nil || s.HostedCluster.Spec.Platform.AWS.CloudProviderConfig == nil):
		return fmt.Errorf("worker security group reconciliation requires an AWS HostedCluster with a VPC configuration")
	case topology.Workers && (s.HostedCluster.Spec.Platform.Type != hyperv1.AWSPlatform || s.HostedCluster.Spec.Platform.AWS == nil):
		return fmt.Errorf("the worker topology requires an AWS HostedCluster fixture")
	}
	return nil
}

func (s Scenario) crds(cfg Config) (management, guest []string, err error) {
	if err := s.validateTopology(); err != nil {
		return nil, nil, err
	}
	topology := s.Topology
	if topology.HostedControlPlane {
		var variant string
		switch s.FeatureSet {
		case configv1.Default:
			variant = "Default"
		case configv1.TechPreviewNoUpgrade:
			variant = string(configv1.TechPreviewNoUpgrade)
		default:
			return nil, nil, fmt.Errorf("unsupported simulator CRD feature set %q", s.FeatureSet)
		}
		dir := filepath.Join(cfg.HyperShiftCRDs, "hypershift-operator/zz_generated.crd-manifests")
		for _, resource := range []string{"hostedclusters-Hypershift", "hostedcontrolplanes-Hypershift", "nodepools"} {
			management = append(management, filepath.Join(dir, resource+"-"+variant+".crd.yaml"))
		}
		if len(s.CPOWorkloads) > 0 {
			management = append(management, filepath.Join(dir, "controlplanecomponents.crd.yaml"))
		}
	}
	if topology.ManagementMirrors || topology.GuestImagePolicy {
		if cfg.OpenShiftAPI == "" {
			return nil, nil, fmt.Errorf("set HCP_SIM_OPENSHIFT_API_DIR to the github.com/openshift/api module directory")
		}
		mirrors := []string{
			filepath.Join(cfg.OpenShiftAPI, "config/v1/zz_generated.crd-manifests/0000_10_config-operator_01_imagedigestmirrorsets.crd.yaml"),
			filepath.Join(cfg.OpenShiftAPI, "operator/v1alpha1/zz_generated.crd-manifests/0000_10_config-operator_01_imagecontentsourcepolicies.crd.yaml"),
		}
		if topology.ManagementMirrors {
			management = append(management, mirrors...)
		}
		if topology.GuestImagePolicy {
			guest = mirrors
		}
	}
	if topology.Workers {
		workerManifests, err := workerCRDs(cfg)
		if err != nil {
			return nil, nil, err
		}
		management = append(management, workerManifests...)
	}
	for _, set := range [][]string{management, guest} {
		for _, path := range set {
			if _, err := os.Stat(path); err != nil {
				return nil, nil, fmt.Errorf("find simulator CRD: %w", err)
			}
		}
	}
	return management, guest, nil
}

func (e *Environment) startAPIs(withGuest bool, management, guest []string) error {
	var err error
	e.managementConfig, e.Management, e.ManagementKubeconfigPath, err = e.startAPI("management", management)
	if err != nil || !withGuest {
		return err
	}
	e.guestConfig, e.Guest, e.GuestKubeconfigPath, err = e.startAPI("guest", guest)
	return err
}

func (e *Environment) startAPI(name string, crds []string) (*rest.Config, client.Client, string, error) {
	dir := filepath.Join(e.dir, name)
	dataDir, certDir := filepath.Join(dir, "etcd"), filepath.Join(dir, "apiserver")
	for _, path := range []string{dataDir, certDir} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return nil, nil, "", fmt.Errorf("create %s API directory: %w", name, err)
		}
	}
	local := false
	environment := &envtest.Environment{
		// Keep envtest data under the scenario directory even if envtest retries startup.
		ControlPlane: envtest.ControlPlane{
			Etcd:      &envtest.Etcd{DataDir: dataDir},
			APIServer: &envtest.APIServer{CertDir: certDir},
		},
		CRDDirectoryPaths: crds, ErrorIfCRDPathMissing: true, UseExistingCluster: &local,
	}
	// Start can fail after envtest has already started etcd or the API server.
	e.cleanup = append(e.cleanup, func() error {
		if err := environment.Stop(); err != nil {
			return fmt.Errorf("stop %s API: %w", name, err)
		}
		return nil
	})
	config, err := environment.Start()
	if err != nil {
		return nil, nil, "", fmt.Errorf("start %s API: %w", name, err)
	}
	c, err := client.New(config, client.Options{Scheme: api.Scheme})
	if err != nil {
		return nil, nil, "", fmt.Errorf("create %s client: %w", name, err)
	}
	path := filepath.Join(e.dir, name+".kubeconfig")
	if err := clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{"local": {Server: config.Host, CertificateAuthorityData: config.CAData}},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{"admin": {ClientCertificateData: config.CertData, ClientKeyData: config.KeyData}},
		Contexts:       map[string]*clientcmdapi.Context{"local": {Cluster: "local", AuthInfo: "admin"}},
		CurrentContext: "local",
	}, path); err != nil {
		return nil, nil, "", fmt.Errorf("write %s kubeconfig: %w", name, err)
	}
	return config, c, path, nil
}

func (e *Environment) seed(ctx context.Context, scenario Scenario) error {
	if scenario.HostedCluster != nil {
		hc := scenario.HostedCluster.DeepCopy()
		e.HostedCluster = client.ObjectKeyFromObject(hc)
		e.Namespace = hc.Namespace
		e.ControlPlaneNamespace = manifests.HostedControlPlaneNamespace(hc.Namespace, hc.Name)
		for _, ns := range []string{e.Namespace, e.ControlPlaneNamespace} {
			if err := e.Management.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
				return fmt.Errorf("create namespace %s: %w", ns, err)
			}
		}
		if err := e.Management.Create(ctx, hc); err != nil {
			return fmt.Errorf("create HostedCluster %s: %w", e.HostedCluster, err)
		}
		if e.Guest != nil {
			if err := e.seedGuestAccess(ctx, hc); err != nil {
				return fmt.Errorf("supply guest access: %w", err)
			}
		}
		if scenario.Topology.Workers {
			if err := e.configureBootstrap(ctx, hc); err != nil {
				return fmt.Errorf("supply worker bootstrap inputs: %w", err)
			}
		}
	}
	if err := seedObjects(ctx, e.Management, scenario.ManagementObjects); err != nil {
		return fmt.Errorf("seed management: %w", err)
	}
	if err := seedObjects(ctx, e.Guest, scenario.GuestObjects); err != nil {
		return fmt.Errorf("seed guest: %w", err)
	}
	return nil
}

func seedObjects(ctx context.Context, c client.Client, objects []client.Object) error {
	for _, object := range objects {
		if err := c.Create(ctx, object.DeepCopyObject().(client.Object)); err != nil {
			return fmt.Errorf("create %T %s: %w", object, client.ObjectKeyFromObject(object), err)
		}
	}
	return nil
}

func (e *Environment) seedGuestAccess(ctx context.Context, hc *hyperv1.HostedCluster) error {
	kubeconfig, err := os.ReadFile(e.GuestKubeconfigPath)
	if err != nil {
		return err
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "guest-access", Namespace: hc.Namespace},
		Data:       map[string][]byte{"kubeconfig": kubeconfig},
	}
	if err := e.Management.Create(ctx, secret); err != nil {
		return err
	}
	return statuspatching.PatchStatus(ctx, e.Management, hc, func() error {
		hc.Status.KubeConfig = &corev1.LocalObjectReference{Name: secret.Name}
		return nil
	})
}

// ManagementConfig returns a copy for callers needing a typed client or API discovery.
func (e *Environment) ManagementConfig() *rest.Config { return rest.CopyConfig(e.managementConfig) }

// APIServerSummary reports the listening URLs for interactive inspection.
func (e *Environment) APIServerSummary() string {
	summary := "Management KAS: " + e.managementConfig.Host
	if e.guestConfig != nil {
		summary += "\nGuest KAS:      " + e.guestConfig.Host
	}
	return summary
}

// EventuallyTimeout is the default convergence budget for local API writes.
const EventuallyTimeout = 20 * time.Second
