//go:build hcpsim

package hcpsim

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/ignitionserver"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/statuspatching"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"

	capiaws "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var awsWorkerCRDs = []string{"awsclusters", "awsmachines", "awsmachinetemplates"}

func workerCRDs(cfg Config) ([]string, error) {
	if cfg.CAPIBinary == "" || cfg.CAPICRDs == "" {
		return nil, fmt.Errorf("the worker scenario requires HCP_SIM_CAPI_BIN and HCP_SIM_CAPI_CRD_DIR; unset both to let make test-hcpsim-workers prepare CAPI")
	}
	if _, err := exec.LookPath(cfg.CAPIBinary); err != nil {
		return nil, fmt.Errorf("find local CAPI binary: %w", err)
	}
	entries, err := os.ReadDir(cfg.CAPICRDs)
	if err != nil {
		return nil, fmt.Errorf("read CAPI CRD directory: %w", err)
	}
	var paths []string
	for _, entry := range entries {
		if !entry.IsDir() && filepath.Ext(entry.Name()) == ".yaml" {
			paths = append(paths, filepath.Join(cfg.CAPICRDs, entry.Name()))
		}
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no CAPI CRD manifests in %s", cfg.CAPICRDs)
	}
	for _, kind := range awsWorkerCRDs {
		paths = append(paths, filepath.Join(cfg.HyperShiftCRDs, "cluster-api-provider-aws", "infrastructure.cluster.x-k8s.io_"+kind+".yaml"))
	}
	return paths, nil
}

// CAPIProcess provides diagnostics for the locally started CAPI manager.
type CAPIProcess struct {
	PID     int
	LogPath string
}

func (e *Environment) startCAPI(ctx context.Context, binary string, hc *hyperv1.HostedCluster) (CAPIProcess, error) {
	hcpKey := client.ObjectKey{Name: hc.Name, Namespace: e.ControlPlaneNamespace}
	// HO owns creation of the control plane object that CAPI references.
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, EventuallyTimeout, true, func(ctx context.Context) (bool, error) {
		err := e.Management.Get(ctx, hcpKey, &hyperv1.HostedControlPlane{})
		return err == nil, client.IgnoreNotFound(err)
	}); err != nil {
		return CAPIProcess{}, fmt.Errorf("wait for HostedControlPlane %s before starting CAPI: %w", hcpKey, err)
	}
	if err := e.createCAPICluster(ctx, hc); err != nil {
		return CAPIProcess{}, fmt.Errorf("supply CAPI cluster inputs: %w", err)
	}
	return e.startCAPIProcess(ctx, binary)
}

func (e *Environment) configureBootstrap(ctx context.Context, hc *hyperv1.HostedCluster) error {
	if err := statuspatching.PatchStatus(ctx, e.Management, hc, func() error {
		hc.Status.IgnitionEndpoint = "ignition.example.invalid:443"
		hc.Status.PayloadArch = hyperv1.AMD64
		return nil
	}); err != nil {
		return fmt.Errorf("set ignition endpoint: %w", err)
	}
	if err := e.Management.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: hc.Spec.PullSecret.Name, Namespace: hc.Namespace},
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
	}); err != nil {
		return fmt.Errorf("create fixture pull secret: %w", err)
	}
	ca := ignitionserver.IgnitionCACertSecret(e.ControlPlaneNamespace)
	ca.Data = map[string][]byte{corev1.TLSCertKey: e.guestConfig.CAData}
	if err := e.Management.Create(ctx, ca); err != nil {
		return fmt.Errorf("create fixture ignition CA: %w", err)
	}
	// The normal CPO HAProxy producer is outside the selected ignition-core watch.
	return e.Management.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "ignition-config-apiserver-haproxy", Namespace: e.ControlPlaneNamespace, Labels: map[string]string{"hypershift.openshift.io/core-ignition-config": "true"}},
		Data:       map[string]string{"config": "apiVersion: machineconfiguration.openshift.io/v1\nkind: MachineConfig\nmetadata:\n  name: haproxy-fixture\nspec:\n  config:\n    ignition:\n      version: 3.2.0\n"},
	})
}

func (e *Environment) createCAPICluster(ctx context.Context, hc *hyperv1.HostedCluster) error {
	for _, kind := range awsWorkerCRDs {
		// Use the provider's served v1beta2 schema with its legacy readiness fields.
		if err := e.labelContract(ctx, kind+".infrastructure.cluster.x-k8s.io", "v1beta1", "v1beta2"); err != nil {
			return err
		}
	}
	if err := e.labelContract(ctx, "hostedcontrolplanes.hypershift.openshift.io", "v1beta2", "v1beta1"); err != nil {
		return err
	}
	hcp := &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Name: hc.Name, Namespace: e.ControlPlaneNamespace}}
	// The local guest API replaces the externally managed control plane workload.
	if err := statuspatching.PatchStatus(ctx, e.Management, hcp, func() error {
		hcp.Status.Initialization.ControlPlaneInitialized = ptr.To(true)
		hcp.Status.ExternalManagedControlPlane = ptr.To(true)
		return nil
	}); err != nil {
		return fmt.Errorf("supply external control plane readiness: %w", err)
	}

	name, namespace := hc.Spec.InfraID, e.ControlPlaneNamespace
	endpoint, err := url.Parse(e.guestConfig.Host)
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(endpoint.Port())
	if err != nil {
		return err
	}
	infra := &capiaws.AWSCluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: capiaws.AWSClusterSpec{Region: hc.Spec.Platform.AWS.Region}}
	if err := e.Management.Create(ctx, infra); err != nil {
		return fmt.Errorf("create fixture AWSCluster: %w", err)
	}
	infra.Status.Ready = true
	if err := e.Management.Status().Update(ctx, infra); err != nil {
		return fmt.Errorf("supply AWSCluster readiness: %w", err)
	}
	guestAccess, err := os.ReadFile(e.GuestKubeconfigPath)
	if err != nil {
		return err
	}
	if err := e.Management.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-kubeconfig", Namespace: namespace, Labels: map[string]string{capiv1.ClusterNameLabel: name}},
		Type:       "cluster.x-k8s.io/secret", Data: map[string][]byte{"value": guestAccess},
	}); err != nil {
		return fmt.Errorf("supply guest kubeconfig to CAPI: %w", err)
	}
	return e.Management.Create(ctx, &capiv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: capiv1.ClusterSpec{ControlPlaneEndpoint: capiv1.APIEndpoint{Host: endpoint.Hostname(), Port: int32(port)},
			ControlPlaneRef:   capiv1.ContractVersionedObjectReference{APIGroup: hyperv1.GroupVersion.Group, Kind: "HostedControlPlane", Name: hc.Name},
			InfrastructureRef: capiv1.ContractVersionedObjectReference{APIGroup: capiaws.GroupVersion.Group, Kind: "AWSCluster", Name: name}},
	})
}

func (e *Environment) labelContract(ctx context.Context, name, contract, version string) error {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := e.Management.Get(ctx, client.ObjectKey{Name: name}, crd); err != nil {
		return err
	}
	if crd.Labels == nil {
		crd.Labels = map[string]string{}
	}
	crd.Labels["cluster.x-k8s.io/"+contract] = version
	return e.Management.Update(ctx, crd)
}

func (e *Environment) startCAPIProcess(ctx context.Context, binary string) (CAPIProcess, error) {
	privateKey, certificate, err := certs.GenerateSelfSignedCertificate(&certs.CertCfg{
		Subject:      pkix.Name{CommonName: "hcpsim-capi-webhook", OrganizationalUnit: []string{"HyperShift integration tests"}},
		DNSNames:     []string{"localhost"},
		ExtKeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		Validity:     24 * time.Hour,
	})
	if err != nil {
		return CAPIProcess{}, fmt.Errorf("generate CAPI webhook certificate: %w", err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return CAPIProcess{}, err
	}
	if err := os.WriteFile(filepath.Join(e.dir, "tls.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw}), 0600); err != nil {
		return CAPIProcess{}, err
	}
	if err := os.WriteFile(filepath.Join(e.dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0600); err != nil {
		return CAPIProcess{}, err
	}
	// CAPI treats --webhook-port=0 as the default port 9443. Pick a free port
	// explicitly so another local demo or test process does not block this run.
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return CAPIProcess{}, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		return CAPIProcess{}, err
	}

	log, err := os.Create(filepath.Join(e.dir, "capi.log"))
	if err != nil {
		return CAPIProcess{}, err
	}
	stopCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	command := exec.CommandContext(stopCtx, binary, "--kubeconfig="+e.ManagementKubeconfigPath,
		"--leader-elect=false", "--health-addr=127.0.0.1:0", "--diagnostics-address=0", "--webhook-port="+strconv.Itoa(port), "--webhook-cert-dir="+e.dir)
	command.Cancel = func() error { return command.Process.Signal(os.Interrupt) }
	command.WaitDelay = 5 * time.Second
	command.Stdout, command.Stderr = log, log
	err = command.Start()
	closeErr := log.Close()
	if err != nil {
		cancel()
		return CAPIProcess{}, fmt.Errorf("start CAPI: %w", err)
	}
	done := make(chan struct{})
	var processErr error
	go func() {
		processErr = command.Wait()
		close(done)
	}()
	processFailure := func() error {
		if processErr != nil {
			return capiErrorWithLogs(fmt.Errorf("CAPI exited unexpectedly: %w", processErr), log.Name())
		}
		return capiErrorWithLogs(errors.New("CAPI exited unexpectedly with status zero"), log.Name())
	}
	e.cleanup = append(e.cleanup, func() error {
		defer cancel()
		select {
		case <-done:
			return processFailure()
		default:
			cancel()
		}
		select {
		case <-done:
			var exitErr *exec.ExitError
			if errors.Is(processErr, context.Canceled) || (errors.As(processErr, &exitErr) && exitErr.Sys().(syscall.WaitStatus).Signal() == syscall.SIGINT) {
				return nil
			}
			return processFailure()
		case <-time.After(10 * time.Second):
			return fmt.Errorf("timed out stopping CAPI PID %d", command.Process.Pid)
		}
	})
	if closeErr != nil {
		return CAPIProcess{}, closeErr
	}
	// A different process may have claimed the port before CAPI bound it.
	// Trust only the certificate generated for this invocation.
	roots := x509.NewCertPool()
	roots.AddCert(certificate)
	dialer := tls.Dialer{NetDialer: &net.Dialer{Timeout: time.Second}, Config: &tls.Config{RootCAs: roots, ServerName: "localhost", MinVersion: tls.VersionTLS12}}
	var lastProbeErr error
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, EventuallyTimeout, true, func(ctx context.Context) (bool, error) {
		select {
		case <-done:
			return true, nil
		default:
		}
		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if conn != nil {
			return true, conn.Close()
		}
		lastProbeErr = err
		return false, nil
	}); err != nil {
		return CAPIProcess{}, capiErrorWithLogs(fmt.Errorf("wait for CAPI webhook listener: %w", errors.Join(err, lastProbeErr)), log.Name())
	}
	select {
	case <-done:
		return CAPIProcess{}, processFailure()
	default:
	}
	return CAPIProcess{PID: command.Process.Pid, LogPath: log.Name()}, nil
}

func capiErrorWithLogs(err error, path string) error {
	log, openErr := os.Open(path)
	if openErr != nil {
		return errors.Join(err, fmt.Errorf("open CAPI log: %w", openErr))
	}
	defer log.Close()
	info, statErr := log.Stat()
	if statErr != nil {
		return errors.Join(err, fmt.Errorf("stat CAPI log: %w", statErr))
	}
	const logLimit = 16 * 1024
	start := max(info.Size()-logLimit, 0)
	output, readErr := io.ReadAll(io.NewSectionReader(log, start, logLimit))
	return fmt.Errorf("%w\nCAPI log tail:\n%s", errors.Join(err, readErr), output)
}

// ProvisionMachine supplies the infrastructure provider's state for a Machine
// created by CAPI. It does not register a Node or touch the Machine status.
func (e *Environment) ProvisionMachine(ctx context.Context, machine *capiv1.Machine) (string, error) {
	providerID := "aws:///eu-west-1a/" + machine.Name
	key := client.ObjectKey{Namespace: machine.Namespace, Name: machine.Spec.InfrastructureRef.Name}
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		infra := &capiaws.AWSMachine{}
		if err := e.Management.Get(ctx, key, infra); err != nil {
			return err
		}
		infra.Spec.ProviderID = &providerID
		if err := e.Management.Update(ctx, infra); err != nil {
			return err
		}
		infra.Status.Ready = true
		return e.Management.Status().Update(ctx, infra)
	}); err != nil {
		return "", fmt.Errorf("provision fixture AWSMachine %s: %w", key, err)
	}
	return providerID, nil
}

// RegisterWorker supplies kubelet state. Only CAPI computes Machine health and NodeRef.
func (e *Environment) RegisterWorker(ctx context.Context, name, providerID string) error {
	if e.Guest == nil {
		return fmt.Errorf("registering a worker requires a guest API")
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.NodeSpec{ProviderID: providerID}}
	if err := e.Guest.Create(ctx, node); err != nil {
		return err
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := e.Guest.Get(ctx, client.ObjectKeyFromObject(node), node); err != nil {
			return err
		}
		node.Status.NodeInfo = corev1.NodeSystemInfo{KubeletVersion: "v1.34.0", OperatingSystem: "linux", Architecture: "amd64"}
		node.Status.Conditions = []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "SimulatedKubelet"},
			{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse, Reason: "SimulatedKubelet"},
			{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse, Reason: "SimulatedKubelet"},
			{Type: corev1.NodePIDPressure, Status: corev1.ConditionFalse, Reason: "SimulatedKubelet"},
		}
		return e.Guest.Status().Update(ctx, node)
	})
}
