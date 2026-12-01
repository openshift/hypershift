package dump

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hyperkarpenterv1 "github.com/openshift/hypershift/api/karpenter/v1"
	scheduling "github.com/openshift/hypershift/api/scheduling/v1alpha1"
	"github.com/openshift/hypershift/cmd/log"
	"github.com/openshift/hypershift/cmd/util"
	"github.com/openshift/hypershift/hypershift-operator/controllers/sharedingress"
	kvinfra "github.com/openshift/hypershift/kubevirtexternalinfra"
	"github.com/openshift/hypershift/pkg/manifests"
	hyperapi "github.com/openshift/hypershift/support/api"
	supportforwarder "github.com/openshift/hypershift/support/forwarder"
	"github.com/openshift/hypershift/support/netutil"

	configv1 "github.com/openshift/api/config/v1"
	imagev1 "github.com/openshift/api/image/v1"
	routev1 "github.com/openshift/api/route/v1"
	securityv1 "github.com/openshift/api/security/v1"
	agentv1 "github.com/openshift/cluster-api-provider-agent/api/v1beta1"

	awskarpenterv1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	vpaautoscalingv1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/client-go/discovery"
	kubeclient "k8s.io/client-go/kubernetes"
	restclient "k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	capiaws "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	capiazure "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	capigcp "sigs.k8s.io/cluster-api-provider-gcp/api/v1beta1"
	capiibm "sigs.k8s.io/cluster-api-provider-ibmcloud/api/v1beta2"
	capikubevirt "sigs.k8s.io/cluster-api-provider-kubevirt/api/v1alpha1"
	capiopenstackv1alpha1 "sigs.k8s.io/cluster-api-provider-openstack/api/v1alpha1"
	capiopenstackv1beta2 "sigs.k8s.io/cluster-api-provider-openstack/api/v1beta2"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpenterv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	secretsstorev1 "sigs.k8s.io/secrets-store-csi-driver/apis/v1"

	"github.com/go-logr/logr"
	orcv1alpha1 "github.com/k-orc/openstack-resource-controller/v2/api/v1alpha1"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v6/apis/volumesnapshot/v1"
	prometheusoperatorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"github.com/spf13/cobra"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdiv1beta1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	sigsyaml "sigs.k8s.io/yaml"
)

// DumpGuestClusterPolicy controls guest-cluster dump behavior.
// Policies which can be parsed as a bool are not supported.
type DumpGuestClusterPolicy string

const (
	hypershiftNamespace                               = "hypershift"
	kubevirtNamespace                                 = "openshift-cnv"
	DirectKubeApiServiceAccess DumpGuestClusterPolicy = "direct-kube-api-service-access"
	FailOnError                DumpGuestClusterPolicy = "fail-on-error"
)

var (
	coreResources = []client.Object{
		&appsv1.DaemonSet{},
		&appsv1.Deployment{},
		&appsv1.ReplicaSet{},
		&appsv1.StatefulSet{},
		&batchv1.Job{},
		&batchv1.CronJob{},
		&corev1.ConfigMap{},
		//nolint:staticcheck // SA1019: corev1.Endpoints is intentionally used for backward compatibility
		&corev1.Endpoints{},
		&corev1.Event{},
		&corev1.PersistentVolumeClaim{},
		&corev1.Pod{},
		&corev1.ReplicationController{},
		&corev1.Service{},
	}

	// capiCoreResources holds the core CAPI resources, dumped on every platform
	// alongside coreResources.
	capiCoreResources = []client.Object{
		&capiv1.Cluster{},
		&capiv1.MachineDeployment{},
		&capiv1.Machine{},
		&capiv1.MachineSet{},
	}

	ocpResources = []client.Object{
		&routev1.Route{},
		&imagev1.ImageStream{},
	}

	kubevirtResources = []client.Object{
		&cdiv1beta1.DataVolume{},
		&kubevirtv1.VirtualMachine{},
		&kubevirtv1.VirtualMachineInstance{},
	}

	karpenterResources = []client.Object{
		&karpenterv1.NodeClaim{},
		&karpenterv1.NodePool{},
		&awskarpenterv1.EC2NodeClass{},
		&hyperkarpenterv1.OpenshiftEC2NodeClass{},
	}

	monitoringResources = []client.Object{
		&prometheusoperatorv1.ServiceMonitor{},
		&prometheusoperatorv1.PodMonitor{},
	}

	allowedDumpGuestClusterPolicies = map[DumpGuestClusterPolicy]struct{}{
		DirectKubeApiServiceAccess: {},
		FailOnError:                {},
	}
)

type DumpOptions struct {
	Namespace   string
	Name        string
	Kubeconfig  string
	ArtifactDir string
	ArchiveDump bool
	Azure       *AzureDumpOptions
	// LogCheckers is a list of functions that will
	// get run over all raw logs if set.
	LogCheckers []LogChecker
	// AgentNamespace is the namespace where Agents
	// are located, when using the agent platform.
	AgentNamespace string

	IsDumpingGuestCluster    bool
	DumpGuestClusterPolicies map[DumpGuestClusterPolicy]struct{}

	ImpersonateAs string

	Log logr.Logger

	Client         client.Client
	ClientProvider *util.ClientProvider

	// DumpClusterWithRetry reuses these options. Retry diagnostics setup failures,
	// but do not repeat collection after it has been attempted.
	azureDiagnosticsAttempted bool
}

func (opts *DumpOptions) managementClient() (client.Client, error) {
	if opts.ImpersonateAs == "" && opts.Client != nil {
		return opts.Client, nil
	}
	if opts.ClientProvider == nil {
		return nil, fmt.Errorf("management-cluster client provider is not configured")
	}
	var (
		c   client.Client
		err error
	)
	if opts.ImpersonateAs != "" {
		c, err = opts.ClientProvider.ImpersonatedClientFor(opts.Kubeconfig, opts.ImpersonateAs)
	} else {
		c, err = opts.ClientProvider.ControllerRuntimeClientFor(opts.Kubeconfig)
	}
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, fmt.Errorf("management-cluster client provider returned a nil client")
	}
	opts.Client = c
	return c, nil
}

func (opts *DumpOptions) managementConfig() (*restclient.Config, error) {
	if opts == nil || opts.ClientProvider == nil {
		return nil, fmt.Errorf("REST config provider is not configured")
	}
	return opts.ClientProvider.ConfigFor(opts.Kubeconfig)
}

type DumpCallback func(ctx context.Context, opts *DumpOptions) error

func NewDumpCommand(dumpCallback DumpCallback, clientProviders ...*util.ClientProvider) *cobra.Command {
	const defaultDumpGuestClusterPolicy = "default-policy" // Not a real policy, placeholder to allow --dump-guest-cluster to be specified without a value
	var dumpGuestClusterFlag string
	var dumpGuestClusterThroughKubeService bool
	var azureCredentialsFile string

	cmd := &cobra.Command{
		Use:          "cluster",
		Short:        "Dumps hostedcluster diagnostic info",
		SilenceUsage: true,
	}

	opts := &DumpOptions{
		Namespace:                "clusters",
		Name:                     "example",
		ArtifactDir:              "",
		ArchiveDump:              true,
		AgentNamespace:           "",
		DumpGuestClusterPolicies: map[DumpGuestClusterPolicy]struct{}{},
		Log:                      log.Log,
	}
	opts.ClientProvider = util.ResolveClientProvider(clientProviders...)

	cmd.Flags().StringVar(&opts.Namespace, "namespace", opts.Namespace, "The namespace of the hostedcluster to dump")
	cmd.Flags().StringVar(&opts.Name, "name", opts.Name, "The name of the hostedcluster to dump")
	cmd.Flags().StringVar(&opts.ImpersonateAs, "as", opts.ImpersonateAs, "The user or service account to impersonate to and used to execute the cluster dump command")
	cmd.Flags().StringVar(&opts.ArtifactDir, "artifact-dir", opts.ArtifactDir, "Destination directory for dump files")
	cmd.Flags().BoolVar(&opts.ArchiveDump, "archive-dump", opts.ArchiveDump, "Create a tar archive of the artifact directory")
	cmd.Flags().StringVar(&azureCredentialsFile, "azure-creds", "", "Azure credentials file for worker machine diagnostics")
	cmd.Flags().StringVar(&opts.AgentNamespace, "agent-namespace", opts.AgentNamespace, "For agent platform, the namespace where the agents are located")
	cmd.Flags().StringVar(&dumpGuestClusterFlag, "dump-guest-cluster", "", "Dump data plane content as well. "+
		"Optionally takes an argument, a comma separated list of policies, here are the possible values: "+
		"'"+string(DirectKubeApiServiceAccess)+"' tells the hypershift CLI to directly access the kube API service of the hosted cluster without port-forwarding it; "+
		"this is only possible if the hypershift CLI is run from within a cluster; this is suitable if this (management) cluster has its debug handlers disabled. "+
		"'"+string(FailOnError)+"' makes the hypershift CLI exit in error if the dump fails instead of just logging a warning.")
	// Deprecated, replaced by --dump-guest-cluster direct-kube-api-service-access
	cmd.Flags().BoolVar(&dumpGuestClusterThroughKubeService, "dump-guest-cluster-through-kube-service", false, "")

	_ = cmd.MarkFlagRequired("artifact-dir")
	cmd.Flags().Lookup("dump-guest-cluster").NoOptDefVal = defaultDumpGuestClusterPolicy // allow to set --dump-guest-cluster without a value
	cmd.MarkFlagsMutuallyExclusive("dump-guest-cluster", "dump-guest-cluster-through-kube-service")
	_ = cmd.Flags().MarkDeprecated("dump-guest-cluster-through-kube-service", "use --dump-guest-cluster=direct-kube-api-service-access instead")

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("azure-creds") {
			opts.Azure = &AzureDumpOptions{CredentialsFile: azureCredentialsFile}
		}
		isDumpingGuestCluster, err := strconv.ParseBool(dumpGuestClusterFlag)
		if err == nil {
			// Backward compatibility: when --dump-guest-cluster used to be a boolean flag
			opts.IsDumpingGuestCluster = isDumpingGuestCluster
		} else if len(dumpGuestClusterFlag) > 0 {
			opts.IsDumpingGuestCluster = true

			if dumpGuestClusterFlag != defaultDumpGuestClusterPolicy {
				for _, policy := range strings.Split(dumpGuestClusterFlag, ",") {
					if _, ok := allowedDumpGuestClusterPolicies[DumpGuestClusterPolicy(policy)]; !ok {
						return fmt.Errorf("unsupported --dump-guest-cluster policy: %v", policy)
					}
					opts.DumpGuestClusterPolicies[DumpGuestClusterPolicy(policy)] = struct{}{}
				}
			}
		}

		if dumpGuestClusterThroughKubeService {
			opts.IsDumpingGuestCluster = true
			opts.DumpGuestClusterPolicies[DirectKubeApiServiceAccess] = struct{}{}
		}

		return dumpCallback(cmd.Context(), opts)
	}
	return cmd
}

// DumpClusterWithRetry retries DumpCluster on a fixed 5-second interval until
// it succeeds or the context is canceled. Every error is treated as retryable —
// the caller controls the deadline via the context.
func DumpClusterWithRetry(ctx context.Context, opts *DumpOptions) error {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		// 1. Attempt the operation immediately on every iteration
		err := DumpCluster(ctx, opts)
		if err == nil {
			return nil
		}

		opts.Log.Info("Retrying cluster dump after error", "error", err)

		// 2. Wait for either context cancellation or the next tick before looping
		select {
		case <-ctx.Done():
			opts.Log.Error(err, "Context canceled during cluster dump retries")
			return err
		case <-ticker.C:
			// Loop repeats to try DumpCluster again
		}
	}
}

func dumpGuestCluster(ctx context.Context, opts *DumpOptions) error {
	start := time.Now()
	c, err := opts.managementClient()

	if err != nil {
		return err
	}
	hostedCluster := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: opts.Namespace, Name: opts.Name}}
	if err := c.Get(ctx, client.ObjectKeyFromObject(hostedCluster), hostedCluster); err != nil {
		return fmt.Errorf("failed to get hosted cluster %s/%s: %w", opts.Namespace, opts.Name, err)
	}
	cpNamespace := manifests.HostedControlPlaneNamespace(opts.Namespace, opts.Name)

	var localPort int
	var forwarderStop chan struct{}

	if _, ok := opts.DumpGuestClusterPolicies[DirectKubeApiServiceAccess]; ok {
		localPort = -1 // Indicates connection via kube-apiserver service instead of port-forward
	} else {
		localPort = rand.IntN(45000-32767) + 32767
		podToForward, err := supportforwarder.GetRunningKubeAPIServerPod(ctx, c, cpNamespace)
		if err != nil {
			return fmt.Errorf("failed to get running kube-apiserver pod for guest cluster: %w", err)
		}

		restConfig, err := opts.managementConfig()
		if err != nil {
			return fmt.Errorf("failed to get a config for management cluster: %w", err)
		}

		if len(opts.ImpersonateAs) > 0 {
			restConfig.Impersonate = restclient.ImpersonationConfig{
				UserName: opts.ImpersonateAs,
			}
		}

		kubeClient, err := kubeclient.NewForConfig(restConfig)
		if err != nil {
			return fmt.Errorf("failed to get a kubernetes client: %w", err)
		}
		forwarderOutput := &bytes.Buffer{}
		forwarder := supportforwarder.PortForwarder{
			Namespace: podToForward.Namespace,
			PodName:   podToForward.Name,
			Config:    restConfig,
			Client:    kubeClient,
			Out:       forwarderOutput,
			ErrOut:    forwarderOutput,
		}
		podPort := netutil.KASPodPortFromHostedCluster(hostedCluster)
		forwarderStop = make(chan struct{})
		if err := forwarder.ForwardPorts([]string{fmt.Sprintf("%d:%d", localPort, podPort)}, forwarderStop); err != nil {
			return fmt.Errorf("cannot forward kube apiserver port: %w, output: %s", err, forwarderOutput.String())
		}
	}
	defer func() {
		if forwarderStop != nil {
			close(forwarderStop)
		}
	}()

	kubeconfigFileName, err := createGuestKubeconfig(ctx, c, cpNamespace, localPort, opts.Log)
	if err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(kubeconfigFileName); err != nil {
			opts.Log.Error(err, "Failed to cleanup temporary kubeconfig")
		}
	}()

	target := filepath.Join(opts.ArtifactDir, "hostedcluster-"+opts.Name)
	if err := os.MkdirAll(target, 0755); err != nil {
		return err
	}

	opts.Log.Info("Dumping guestcluster", "target", target)
	if err := DumpGuestCluster(ctx, opts.Log, kubeconfigFileName, target); err != nil {
		return fmt.Errorf("failed to dump guest cluster: %w", err)
	}
	opts.Log.Info("Successfully dumped guest cluster", "duration", time.Since(start).String())

	return nil
}

func createGuestKubeconfig(ctx context.Context, c client.Client, cpNamespace string, localPort int, log logr.Logger) (string, error) {

	localhostKubeconfigSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "localhost-kubeconfig",
			Namespace: cpNamespace,
		},
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(localhostKubeconfigSecret), localhostKubeconfigSecret); err != nil {
		return "", fmt.Errorf("failed to get hostedcluster localhost kubeconfig: %w", err)
	}
	kubeconfigFile, err := os.CreateTemp(os.TempDir(), "kubeconfig-")
	if err != nil {
		return "", fmt.Errorf("failed to create tempfile for kubeconfig: %w", err)
	}
	defer func() {
		if err := kubeconfigFile.Sync(); err != nil {
			log.Error(err, "Failed to sync temporary kubeconfig file")
		}
		if err := kubeconfigFile.Close(); err != nil {
			log.Error(err, "Failed to close temporary kubeconfig file")
		}
	}()
	localhostKubeconfig, err := clientcmd.Load(localhostKubeconfigSecret.Data["kubeconfig"])
	if err != nil {
		return "", fmt.Errorf("failed to parse localhost kubeconfig: %w", err)
	}
	if len(localhostKubeconfig.Clusters) == 0 {
		return "", fmt.Errorf("no clusters found in localhost kubeconfig")
	}

	var kubeUrl string
	if localPort > 0 {
		kubeUrl = fmt.Sprintf("https://localhost:%d", localPort)
	} else {
		kubeUrl = fmt.Sprintf("https://kube-apiserver.%s.svc.cluster.local:6443", cpNamespace)
	}

	for k := range localhostKubeconfig.Clusters {
		localhostKubeconfig.Clusters[k].Server = kubeUrl
	}
	localhostKubeconfigYaml, err := clientcmd.Write(*localhostKubeconfig)
	if err != nil {
		return "", fmt.Errorf("failed to serialize localhost kubeconfig: %w", err)
	}
	if _, err := kubeconfigFile.Write(localhostKubeconfigYaml); err != nil {
		return "", fmt.Errorf("failed to write kubeconfig data: %w", err)
	}
	return kubeconfigFile.Name(), nil
}

func DumpCluster(ctx context.Context, opts *DumpOptions) error {
	if opts.Azure != nil {
		if err := opts.dumpAzureMachineDiagnostics(ctx, collectAzureMachineDiagnostics); err != nil {
			opts.Log.Error(err, "Failed to dump Azure machine diagnostics")
		}
	}

	ocCommand, err := exec.LookPath("oc")
	if err != nil || len(ocCommand) == 0 {
		return fmt.Errorf("cannot find oc command")
	}
	c, err := opts.managementClient()
	if err != nil {
		return err
	}
	cfg, err := opts.managementConfig()
	if err != nil {
		return err
	}

	if len(opts.ImpersonateAs) > 0 {
		cfg.Impersonate = restclient.ImpersonationConfig{
			UserName: opts.ImpersonateAs,
		}
	}
	allNodePools := &hyperv1.NodePoolList{}
	if err = c.List(ctx, allNodePools, client.InNamespace(opts.Namespace)); err != nil {
		opts.Log.Error(err, "Cannot list nodepools")
	}
	nodePools := []*hyperv1.NodePool{}
	for i := range allNodePools.Items {
		if allNodePools.Items[i].Spec.ClusterName == opts.Name {
			nodePools = append(nodePools, &allNodePools.Items[i])
		}
	}
	cmd := OCAdmInspect{
		oc:             ocCommand,
		artifactDir:    opts.ArtifactDir,
		agentNamespace: opts.AgentNamespace,
		log:            opts.Log,
	}

	if len(opts.ImpersonateAs) > 0 {
		cmd.impersonate = opts.ImpersonateAs
	}

	objectNames := make([]string, 0, len(nodePools)+1)
	objectNames = append(objectNames, typedName(&hyperv1.HostedCluster{}, opts.Name))
	for _, nodePool := range nodePools {
		objectNames = append(objectNames, typedName(&hyperv1.NodePool{}, nodePool.Name))
	}
	cmd.WithNamespace(opts.Namespace).Run(ctx, objectNames...)

	cmd.Run(ctx, objectType(&corev1.Node{}))

	controlPlaneNamespace := manifests.HostedControlPlaneNamespace(opts.Namespace, opts.Name)

	kubevirtExternalInfraClusters, localKubevirtInUse := shouldDumpKubevirt(nodePools)

	// The management cluster may not be an OpenShift cluster.
	// Only dump registered OpenShift GVKs to avoid errors.
	kubeClient := kubeclient.NewForConfigOrDie(cfg)
	kubeDiscoveryClient := kubeClient.Discovery()

	// ClusterSizingConfiguration is cluster-scoped, so it is dumped on its own
	// rather than as part of the per-namespace resource list below.
	clusterSizingConfiguration := &scheduling.ClusterSizingConfiguration{}
	clusterSizingConfigurationRegistered, err := isObjectRegistered(c, kubeDiscoveryClient, clusterSizingConfiguration)
	if err != nil {
		return err
	}
	if clusterSizingConfigurationRegistered {
		cmd.Run(ctx, objectType(clusterSizingConfiguration))
	}

	resources, err := buildDumpResourceList(ctx, c, kubeDiscoveryClient, opts, localKubevirtInUse)
	if err != nil {
		return err
	}

	resourceTypeNames := resourceTypes(resources)
	resourceList := strings.Join(resourceTypeNames, ",")
	if opts.AgentNamespace != "" {
		// Additional Agent platform resources
		resourceList += ",clusterdeployment.hive.openshift.io,agentclusterinstall.extensions.hive.openshift.io"
	}

	namespaces := []string{controlPlaneNamespace, opts.Namespace, hypershiftNamespace}
	if localKubevirtInUse {
		namespaces = append(namespaces, kubevirtNamespace)
	}
	if sharedingress.UseSharedIngress() {
		namespaces = append(namespaces, sharedingress.RouterNamespace)
	}

	for _, ns := range namespaces {
		cmd.WithNamespace(ns).Run(ctx, resourceList)
	}

	outputLogs(ctx, opts.Log, kubeClient, opts.ArtifactDir, controlPlaneNamespace, opts)
	outputLogs(ctx, opts.Log, kubeClient, opts.ArtifactDir, hypershiftNamespace, opts)
	if sharedingress.UseSharedIngress() {
		outputLogs(ctx, opts.Log, kubeClient, opts.ArtifactDir, sharedingress.RouterNamespace, opts)
	}

	// Capture focused restart diagnostics (pod YAML, previous-container logs,
	// and a summary) for any container that has restarted in the control plane
	// namespace. This supplements the full dump with easy-to-find artifacts for
	// investigating restart-related test failures. See OCPBUGS-149384.
	dumpRestartDiagnostics(ctx, opts.Log, kubeClient, opts.ArtifactDir, controlPlaneNamespace)

	if opts.AgentNamespace != "" {
		cmd.WithNamespace(opts.AgentNamespace).Run(ctx, "agent.agent-install.openshift.io,infraenv.agent-install.openshift.io")
	}

	gatherNetworkLogs(ocCommand, controlPlaneNamespace, opts.ArtifactDir, ctx, c, opts.Log)

	if opts.IsDumpingGuestCluster {
		if err = dumpGuestCluster(ctx, opts); err != nil {
			if _, ok := opts.DumpGuestClusterPolicies[FailOnError]; ok {
				return fmt.Errorf("failed to dump guest cluster: %w", err)
			}
			opts.Log.Error(err, "Failed to dump guest cluster")
		}
	}

	for _, infra := range kubevirtExternalInfraClusters {
		destDit := path.Join(opts.ArtifactDir, "external-infra-clusters", "nodepool-"+infra.uid)
		opts.Log.Info("dumping external infra cluster into " + destDit)

		if err = dumpKubevirtExternalCluster(ctx, c, infra.creds, infra.nodePoolNS, destDit, opts); err != nil {
			opts.Log.Error(err, "Failed to dump infra cluster")
		}
	}

	if opts.ArchiveDump {
		if err = CreateArchive(ctx, opts); err != nil {
			return err
		}
	}

	return nil
}

// DumpGuestCluster dumps resources from a hosted cluster using its apiserver
// indicated by the provided kubeconfig. This function assumes that pods aren't
// able to be scheduled and so can only gather information directly accessible
// through the api server.
func DumpGuestCluster(ctx context.Context, log logr.Logger, kubeconfig string, destDir string) error {
	ocCommand, err := exec.LookPath("oc")
	if err != nil || len(ocCommand) == 0 {
		return fmt.Errorf("cannot find oc command")
	}
	cmd := OCAdmInspect{
		oc:          ocCommand,
		artifactDir: destDir,
		kubeconfig:  kubeconfig,
		log:         log,
	}

	resources := append(coreResources,
		&apiextensionsv1.CustomResourceDefinition{},
		&appsv1.ControllerRevision{},
		&configv1.ClusterOperator{},
		&corev1.Namespace{},
		&corev1.Node{},
		&corev1.PersistentVolume{},
		&rbacv1.ClusterRole{},
		&rbacv1.ClusterRoleBinding{},
		&rbacv1.Role{},
		&rbacv1.RoleBinding{},
		&securityv1.SecurityContextConstraints{},
		&storagev1.CSIDriver{},
		&storagev1.CSINode{},
		&storagev1.StorageClass{},
		&storagev1.VolumeAttachment{},
		// TODO: Filter out when HostedCluster support capabilities && CSISnapshot capability is disabled in the guest cluster.
		// https://github.com/openshift/api/blob/2bde012f248a5172dcde2f7104caf0726cf6d93a/config/v1/types_cluster_version.go#L266-L270
		&snapshotv1.VolumeSnapshotClass{},
		&snapshotv1.VolumeSnapshotContent{},
		&admissionregistrationv1.ValidatingAdmissionPolicy{},
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{},
	)

	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return fmt.Errorf("failed to build rest config from kubeconfig: %w", err)
	}
	kubeClient := kubeclient.NewForConfigOrDie(cfg)
	kubeDiscoveryClient := kubeClient.Discovery()

	// TODO(maxcao13): move this to the management cluster dump once we do Karpenter API namespacing work.
	// https://issues.redhat.com/browse/AUTOSCALE-268
	// Dump Karpenter resources if they exist in the guest cluster.
	for _, resource := range karpenterResources {
		gvks, _, err := hyperapi.Scheme.ObjectKinds(resource)
		if err != nil || len(gvks) == 0 {
			return fmt.Errorf("failed to resolve GVK for %T: %w", resource, err)
		}
		gvk := gvks[0]
		resourceRegistered, err := isResourceRegistered(kubeDiscoveryClient, gvk)
		if err != nil {
			return err
		}
		if resourceRegistered {
			resources = append(resources, resource)
		}
	}

	resourceList := strings.Join(resourceTypes(resources), ",")
	cmd.Run(ctx, resourceList)
	dumpWorkerNodeLogsCmd := OCAdmNodeLogs{
		oc:          ocCommand,
		artifactDir: destDir,
		kubeconfig:  kubeconfig,
		role:        "worker",
		log:         log,
	}
	dumpWorkerNodeLogsCmd.Run(ctx)
	return nil
}

type OCAdmInspect struct {
	oc             string
	artifactDir    string
	namespace      string
	kubeconfig     string
	agentNamespace string
	impersonate    string
	log            logr.Logger
}

func (i *OCAdmInspect) WithNamespace(namespace string) *OCAdmInspect {
	withNS := *i
	withNS.namespace = namespace
	return &withNS
}

func (i *OCAdmInspect) Run(ctx context.Context, cmdArgs ...string) {
	allArgs := []string{"adm", "inspect", "--dest-dir", i.artifactDir}
	if len(i.namespace) > 0 {
		allArgs = append(allArgs, "-n", i.namespace)
	}
	if len(i.kubeconfig) > 0 {
		allArgs = append(allArgs, "--kubeconfig", i.kubeconfig)
	}
	if len(i.impersonate) > 0 {
		allArgs = append(allArgs, "--as", i.impersonate)
	}
	allArgs = append(allArgs, cmdArgs...)
	cmd := exec.CommandContext(ctx, i.oc, allArgs...)
	if outb, err := cmd.CombinedOutput(); err != nil {
		i.log.Info(fmt.Sprintf("failed running command oc %s: %v, %s", strings.Join(allArgs, " "), err, string(outb)))
	}
}

type OCAdmNodeLogs struct {
	oc          string
	artifactDir string
	kubeconfig  string
	log         logr.Logger
	role        string
}

func (i *OCAdmNodeLogs) Run(ctx context.Context, cmdArgs ...string) {
	allArgs := []string{"adm", "node-logs"}
	if len(i.kubeconfig) > 0 {
		allArgs = append(allArgs, "--kubeconfig", i.kubeconfig)
	}
	nodeLogsFileName := "nodes.log"
	if len(i.role) > 0 {
		allArgs = append(allArgs, "--role", i.role)
		nodeLogsFileName = fmt.Sprintf("%s.%s", i.role, nodeLogsFileName)
	}
	allArgs = append(allArgs, cmdArgs...)
	nodeLogsFile, err := os.Create(filepath.Join(i.artifactDir, nodeLogsFileName))
	if err != nil {
		i.log.Info(fmt.Sprintf("failed creating file to dump node-logs: %v", err))
		return
	}
	defer func(nodeLogsFile *os.File) {
		err := nodeLogsFile.Close()
		if err != nil {
			i.log.Info(fmt.Sprintf("failed closing file to dump node-logs: %v", err))
		}
	}(nodeLogsFile)
	cmd := exec.CommandContext(ctx, i.oc, allArgs...)
	var errb bytes.Buffer
	cmd.Stdout = nodeLogsFile
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		i.log.Info(fmt.Sprintf("failed running command oc %s: %v, %s", strings.Join(allArgs, " "), err, errb.String()))
	}
}

func objectType(obj client.Object) string {
	var kind, group string
	gvks, _, err := hyperapi.Scheme.ObjectKinds(obj)
	if err != nil || len(gvks) == 0 {
		kind = "unknown"
		group = "unknown"
	} else {
		kind = strings.ToLower(gvks[0].Kind)
		group = gvks[0].Group
	}
	if len(group) > 0 {
		return fmt.Sprintf("%s.%s", kind, group)
	} else {
		return kind
	}
}

func resourceTypes(objs []client.Object) []string {
	result := make([]string, 0, len(objs))
	for _, obj := range objs {
		result = append(result, objectType(obj))
	}
	return result
}

func typedName(obj client.Object, name string) string {
	return fmt.Sprintf("%s/%s", objectType(obj), name)
}

type LogChecker func(filename string, content []byte)

func outputLogs(ctx context.Context, l logr.Logger, c kubeclient.Interface, artifactDir string, namespace string, opts *DumpOptions) {
	podList, err := c.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		opts.Log.Error(err, fmt.Sprintf("Cannot list pods in %s namespace", namespace))
		return
	}
	if len(podList.Items) == 0 {
		opts.Log.Info(fmt.Sprintf("No pods in %s namespace", namespace))
		return
	}

	dir := filepath.Join(artifactDir, "namespaces", namespace, "core", "pods", "logs")
	if err := os.MkdirAll(dir, 0755); err != nil {
		l.Error(err, "Cannot create directory", "directory", dir)
		return
	}

	opts.Log.Info("dumping container logs", "namespace", namespace)
	for _, pod := range podList.Items {
		for _, container := range pod.Spec.InitContainers {
			outputLog(ctx, l, filepath.Join(dir, fmt.Sprintf("%s-%s.log", pod.Name, container.Name)),
				c.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: container.Name}), false, opts.LogCheckers...)
			outputLog(ctx, l, filepath.Join(dir, fmt.Sprintf("%s-%s-previous.log", pod.Name, container.Name)),
				c.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: container.Name, Previous: true}), true, opts.LogCheckers...)
		}
		for _, container := range pod.Spec.Containers {
			outputLog(ctx, l, filepath.Join(dir, fmt.Sprintf("%s-%s.log", pod.Name, container.Name)),
				c.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: container.Name}), false, opts.LogCheckers...)
			outputLog(ctx, l, filepath.Join(dir, fmt.Sprintf("%s-%s-previous.log", pod.Name, container.Name)),
				c.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: container.Name, Previous: true}), true, opts.LogCheckers...)
		}
	}
}

func outputLog(ctx context.Context, l logr.Logger, fileName string, req *restclient.Request, skipLogErr bool, checker ...LogChecker) {
	b, err := req.DoRaw(ctx)
	if err != nil {
		if !skipLogErr {
			l.Info("Failed to get pod log", "req", req.URL().String(), "error", err.Error())
		}
		return
	}
	for _, c := range checker {
		c(fileName, b)
	}
	if err := os.WriteFile(fileName, b, 0644); err != nil {
		l.Error(err, "Failed to write file", "file", fileName)
	}
}

// restartedContainerSummary holds diagnostic data for a single container that
// restarted. It is serialized into the restart-summary.yaml artifact so
// investigators can quickly identify which containers restarted and why,
// without searching through individual pod YAML files.
type restartedContainerSummary struct {
	PodName       string `json:"podName"`
	ContainerName string `json:"containerName"`
	RestartCount  int32  `json:"restartCount"`
	// LastTerminationExitCode is the exit code from the most recent
	// terminated container instance, or nil if no termination state exists.
	LastTerminationExitCode *int32  `json:"lastTerminationExitCode,omitempty"`
	LastTerminationReason   string  `json:"lastTerminationReason,omitempty"`
	LastTerminationSignal   *int32  `json:"lastTerminationSignal,omitempty"`
	LastTerminationStarted  string  `json:"lastTerminationStartedAt,omitempty"`
	LastTerminationFinished string  `json:"lastTerminationFinishedAt,omitempty"`
}

// dumpRestartDiagnostics captures focused diagnostic artifacts for containers
// that have restarted (restartCount > 0) in the given namespace. For each such
// pod it writes the full pod YAML and the previous-container logs into a
// dedicated restart-diagnostics directory, plus a summary file listing every
// restarted container with its lastState.terminated details.
//
// This is called in addition to the existing outputLogs (which captures current
// and previous logs for ALL containers) to provide a focused, easy-to-find
// artifact for CI failure investigation. See OCPBUGS-149384.
func dumpRestartDiagnostics(ctx context.Context, l logr.Logger, c kubeclient.Interface, artifactDir, namespace string) {
	podList, err := c.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		l.Info("WARNING: cannot list pods for restart diagnostics", "namespace", namespace, "error", err.Error())
		return
	}

	var summaries []restartedContainerSummary
	var restartedPods []corev1.Pod

	for i := range podList.Items {
		pod := &podList.Items[i]
		hasRestart := false
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.RestartCount > 0 {
				hasRestart = true
				summary := restartedContainerSummary{
					PodName:       pod.Name,
					ContainerName: cs.Name,
					RestartCount:  cs.RestartCount,
				}
				if cs.LastTerminationState.Terminated != nil {
					t := cs.LastTerminationState.Terminated
					summary.LastTerminationExitCode = &t.ExitCode
					summary.LastTerminationReason = t.Reason
					summary.LastTerminationSignal = &t.Signal
					if !t.StartedAt.IsZero() {
						summary.LastTerminationStarted = t.StartedAt.UTC().Format(time.RFC3339)
					}
					if !t.FinishedAt.IsZero() {
						summary.LastTerminationFinished = t.FinishedAt.UTC().Format(time.RFC3339)
					}
				}
				summaries = append(summaries, summary)
			}
		}
		if hasRestart {
			restartedPods = append(restartedPods, *pod)
		}
	}

	if len(summaries) == 0 {
		l.Info("No containers with restarts found", "namespace", namespace)
		return
	}

	dir := filepath.Join(artifactDir, "restart-diagnostics")
	if err := os.MkdirAll(dir, 0755); err != nil {
		l.Info("WARNING: cannot create restart-diagnostics directory", "directory", dir, "error", err.Error())
		return
	}

	l.Info("Capturing restart diagnostics", "namespace", namespace, "restartedContainers", len(summaries), "restartedPods", len(restartedPods))

	// Write full pod YAML for each restarted pod.
	for i := range restartedPods {
		pod := &restartedPods[i]
		podYAML, err := sigsyaml.Marshal(pod)
		if err != nil {
			l.Info("WARNING: failed to marshal restarted pod to YAML", "pod", pod.Name, "error", err.Error())
			continue
		}
		podFile := filepath.Join(dir, fmt.Sprintf("%s.yaml", pod.Name))
		if err := os.WriteFile(podFile, podYAML, 0644); err != nil {
			l.Info("WARNING: failed to write restarted pod YAML", "file", podFile, "error", err.Error())
		}

		// Capture previous-container logs for each restarted container.
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.RestartCount <= 0 {
				continue
			}
			logReq := c.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
				Container: cs.Name,
				Previous:  true,
			})
			logBytes, err := logReq.DoRaw(ctx)
			if err != nil {
				l.Info("WARNING: failed to retrieve previous-container log for restarted container",
					"pod", pod.Name, "container", cs.Name, "error", err.Error())
				continue
			}
			logFile := filepath.Join(dir, fmt.Sprintf("%s-%s-previous.log", pod.Name, cs.Name))
			if err := os.WriteFile(logFile, logBytes, 0644); err != nil {
				l.Info("WARNING: failed to write previous-container log", "file", logFile, "error", err.Error())
			}
		}
	}

	// Write the summary file.
	summaryYAML, err := sigsyaml.Marshal(summaries)
	if err != nil {
		l.Info("WARNING: failed to marshal restart summary", "error", err.Error())
		return
	}
	summaryFile := filepath.Join(dir, "restart-summary.yaml")
	if err := os.WriteFile(summaryFile, summaryYAML, 0644); err != nil {
		l.Info("WARNING: failed to write restart summary", "file", summaryFile, "error", err.Error())
	}
	l.Info("Restart diagnostics captured", "summaryFile", summaryFile)
}

func gatherNetworkLogs(ocCommand, controlPlaneNamespace, artifactDir string, ctx context.Context, c client.Client, l logr.Logger) {
	// copy ovn dbs and save db cluster status for all ovnkube-master pods
	dir := filepath.Join(artifactDir, "network_logs")
	if err := os.MkdirAll(dir, 0755); err != nil {
		l.Error(err, "Cannot create directory", "directory", dir)
		return
	}
	podList := &corev1.PodList{}
	if err := c.List(ctx, podList, &client.ListOptions{
		Namespace:     controlPlaneNamespace,
		LabelSelector: labels.SelectorFromValidatedSet(labels.Set{"app": "ovnkube-master"}),
	}); err != nil {
		l.Error(err, "Cannot list ovnkube pods in controlplane namespace", "namespace", controlPlaneNamespace)
	}
	for _, pod := range podList.Items {
		for _, dbType := range []string{"n", "s"} {
			allArgs := []string{"cp", fmt.Sprintf("%s/%s:/etc/ovn/ovn%sb_db.db", controlPlaneNamespace, pod.Name, dbType),
				"-c", fmt.Sprintf("%sbdb", dbType), filepath.Join(dir, fmt.Sprintf("%s_ovn%sb_db.db", pod.Name, dbType))}
			cmd := exec.CommandContext(ctx, ocCommand, allArgs...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				l.Info("Copy ovn dbs command returned an error", "args", allArgs, "error", err.Error(), "output", string(out))
			}
			var dbName string
			if dbType == "n" {
				dbName = "OVN_Northbound"
			} else {
				dbName = "OVN_Southbound"
			}
			allArgs = []string{"exec", "-n", controlPlaneNamespace, pod.Name, "-c", fmt.Sprintf("%sbdb", dbType),
				"--", "bash", "-c", fmt.Sprintf("ovn-appctl -t /var/run/ovn/ovn%sb_db.ctl cluster/status %s", dbType, dbName)}
			cmd = exec.CommandContext(ctx, ocCommand, allArgs...)
			out, err = cmd.CombinedOutput()
			if err != nil {
				l.Info("Get ovn db status command returned an error", "args", allArgs, "error", err.Error(), "output", string(out))
			}
			fileName := filepath.Join(dir, fmt.Sprintf("%s_%s_status", pod.Name, dbName))
			if err := os.WriteFile(fileName, out, 0644); err != nil {
				l.Error(err, "Failed to write file", "file", fileName)
			}
		}
	}
}

func CreateArchive(ctx context.Context, opts *DumpOptions) error {
	files, err := os.ReadDir(opts.ArtifactDir)
	if err != nil {
		return fmt.Errorf("failed to list artifactDir %s: %w", opts.ArtifactDir, err)
	}
	args := []string{"-cvzf", "hypershift-dump.tar.gz"}
	for _, file := range files {
		args = append(args, file.Name())
	}

	tarCMD := exec.CommandContext(ctx, "tar", args...)
	tarCMD.Dir = opts.ArtifactDir

	opts.Log.Info("Archiving dump", "command", "tar", "args", args)
	startArchivingDump := time.Now()
	if out, err := tarCMD.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to run tar with %v args: got err %w and out \n%s", args, err, string(out))
	}
	opts.Log.Info("Successfully archived dump", "duration", time.Since(startArchivingDump).String())

	return nil
}

var (
	kvExtResources     = append(coreResources, kubevirtResources...)
	kvExtResourcesList = strings.Join(resourceTypes(kvExtResources), ",")
)

func dumpKubevirtExternalCluster(ctx context.Context, mngmtCl client.Client, creds *hyperv1.KubevirtPlatformCredentials, npNS string, destDir string, opts *DumpOptions) error {
	kubeconfig, err := kvinfra.GetKubeConfig(ctx, mngmtCl, npNS, creds.InfraKubeConfigSecret.Name, creds.InfraKubeConfigSecret.Key)
	if err != nil {
		return fmt.Errorf("failed to get KubeVirt external infra-cluster:  %w", err)
	}

	kubeconfigFile, err := writeKubeconfigToFile(kubeconfig)
	if err != nil {
		return err
	}

	defer func() {
		_ = os.Remove(kubeconfigFile)
	}()

	ocCommand, err := exec.LookPath("oc")
	if err != nil || len(ocCommand) == 0 {
		return fmt.Errorf("cannot find oc command")
	}
	cmd := OCAdmInspect{
		oc:          ocCommand,
		artifactDir: destDir,
		kubeconfig:  kubeconfigFile,
		log:         opts.Log,
	}

	cfg, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return fmt.Errorf("can't get infra cluster rest config; %w", err)
	}

	kubeClient := kubeclient.NewForConfigOrDie(cfg)

	opts.Log.Info("dumping external infra cluster", "host", cfg.Host)
	namespaces := []string{creds.InfraNamespace, kubevirtNamespace}
	for _, ns := range namespaces {
		cmd.WithNamespace(ns).Run(ctx, kvExtResourcesList)
		outputLogs(ctx, opts.Log, kubeClient, destDir, ns, opts)
	}

	return nil
}

func writeKubeconfigToFile(data []byte) (string, error) {
	kubeconfigFile, err := os.CreateTemp(os.TempDir(), "kubeconfig-")
	if err != nil {
		return "", fmt.Errorf("failed to get create kubeconfig file for KubeVirt external infra-cluster:  %w", err)
	}
	_, err = kubeconfigFile.Write(data)
	if err != nil {
		return "", fmt.Errorf("failed to get create kubeconfig file for KubeVirt external infra-cluster:  %w", err)
	}
	err = kubeconfigFile.Close()
	if err != nil {
		return "", fmt.Errorf("failed to get create kubeconfig file for KubeVirt external infra-cluster:  %w", err)
	}

	return kubeconfigFile.Name(), err
}

type kubevirtExtCluster struct {
	uid        string
	nodePoolNS string
	creds      *hyperv1.KubevirtPlatformCredentials
}

func shouldDumpKubevirt(nodePools []*hyperv1.NodePool) ([]kubevirtExtCluster, bool) {
	var (
		localKubevirtInUse       = false
		kubevirtInExternalInfras []kubevirtExtCluster
	)

	for _, np := range nodePools {
		if np.Spec.Platform.Type == hyperv1.KubevirtPlatform {
			if np.Status.Platform != nil &&
				np.Status.Platform.KubeVirt != nil &&
				np.Status.Platform.KubeVirt.Credentials != nil &&
				np.Status.Platform.KubeVirt.Credentials.InfraKubeConfigSecret != nil {

				extInfra := kubevirtExtCluster{
					uid:        string(np.UID),
					nodePoolNS: np.Namespace,
					creds:      np.Status.Platform.KubeVirt.Credentials,
				}

				kubevirtInExternalInfras = append(kubevirtInExternalInfras, extInfra)
			} else {
				localKubevirtInUse = true
			}
		}
	}

	return kubevirtInExternalInfras, localKubevirtInUse
}

func isResourceRegistered(discoveryClient discovery.DiscoveryInterface, gvk schema.GroupVersionKind) (bool, error) {
	apiResourceLists, err := discoveryClient.ServerResourcesForGroupVersion(gvk.GroupVersion().String())
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	for _, apiResource := range apiResourceLists.APIResources {
		if apiResource.Kind == gvk.Kind {
			return true, nil
		}
	}
	return false, nil
}

// platformTypeForDump returns the HostedCluster's platform type so only that
// platform's infrastructure resources are dumped. If the HostedCluster cannot
// be read (e.g. mid-deletion or a transient API error), it returns an empty
// platform type, which yields every platform's resources; API discovery then
// filters them to the CRDs actually registered on the cluster. This keeps the
// dump working even when the HostedCluster itself is inaccessible.
func platformTypeForDump(ctx context.Context, c client.Client, opts *DumpOptions) hyperv1.PlatformType {
	hostedCluster := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: opts.Namespace, Name: opts.Name}}
	if err := c.Get(ctx, client.ObjectKeyFromObject(hostedCluster), hostedCluster); err != nil {
		opts.Log.Error(err, "Cannot get hosted cluster; dumping resources for all platforms", "namespace", opts.Namespace, "name", opts.Name)
		return ""
	}
	return hostedCluster.Spec.Platform.Type
}

// isObjectRegistered reports whether the object's GVK is registered on the
// management cluster.
func isObjectRegistered(c client.Client, discoveryClient discovery.DiscoveryInterface, obj client.Object) (bool, error) {
	gvk, err := c.GroupVersionKindFor(obj)
	if err != nil {
		return false, err
	}
	return isResourceRegistered(discoveryClient, gvk)
}

// filterRegisteredResources returns the subset of candidates whose GVKs are
// registered on the management cluster, so oc adm inspect is only asked for
// resource types that exist.
func filterRegisteredResources(c client.Client, discoveryClient discovery.DiscoveryInterface, candidates []client.Object) ([]client.Object, error) {
	registered := make([]client.Object, 0, len(candidates))
	for _, resource := range candidates {
		resourceRegistered, err := isObjectRegistered(c, discoveryClient, resource)
		if err != nil {
			return nil, err
		}
		if resourceRegistered {
			registered = append(registered, resource)
		}
	}
	return registered, nil
}

// buildDumpResourceList builds the complete list of resource types oc adm inspect
// should collect for the per-namespace dump. The core, CAPI-core and
// control-plane resources are always included; the platform-specific and
// feature-gated/optional resources are added only when they are actually
// registered on the management cluster. The platform is read from the
// HostedCluster (see platformTypeForDump), so only that platform's
// infrastructure resources are requested; discovery filtering then drops
// anything the management cluster does not know about. KubeVirt resources are
// added only when a NodePool uses the local KubeVirt provider. This keeps oc adm
// inspect from failing atomically when a wrong-platform or feature-gated CRD is
// absent.
func buildDumpResourceList(ctx context.Context, c client.Client, discoveryClient discovery.DiscoveryInterface, opts *DumpOptions, localKubevirtInUse bool) ([]client.Object, error) {
	platformType := platformTypeForDump(ctx, c, opts)

	resources := append([]client.Object{}, coreResources...)
	resources = append(resources, capiCoreResources...)
	resources = append(resources,
		&hyperv1.HostedControlPlane{},
		&policyv1.PodDisruptionBudget{},
		&networkingv1.NetworkPolicy{},
	)

	// These resources are not required to exist since they live behind a feature
	// gate. We only dump them when registered on the management cluster.
	featureGatedResources := []client.Object{
		&hyperv1.ControlPlaneComponent{},
		&secretsstorev1.SecretProviderClass{},
	}
	controlPlaneAutoscalingResources := []client.Object{
		&vpaautoscalingv1.VerticalPodAutoscaler{},
	}

	candidates := append([]client.Object{}, platformSpecificResources(platformType)...)
	candidates = append(candidates, featureGatedResources...)
	candidates = append(candidates, ocpResources...)
	candidates = append(candidates, monitoringResources...)
	candidates = append(candidates, controlPlaneAutoscalingResources...)
	registered, err := filterRegisteredResources(c, discoveryClient, candidates)
	if err != nil {
		return nil, err
	}
	resources = append(resources, registered...)

	if localKubevirtInUse {
		resources = append(resources, kubevirtResources...)
	}
	return resources, nil
}

// platformSpecificResources returns only the infrastructure resources that can
// belong to the HostedCluster's platform. Each resource is checked against API
// discovery before it is added to the dump, since some platform CRDs are
// optional on the management cluster.
func platformSpecificResources(platformType hyperv1.PlatformType) []client.Object {
	resourcesByPlatform := []struct {
		platform  hyperv1.PlatformType
		resources []client.Object
	}{
		{hyperv1.AWSPlatform, []client.Object{
			&capiaws.AWSMachine{},
			&capiaws.AWSMachineTemplate{},
			&capiaws.AWSCluster{},
			&hyperv1.AWSEndpointService{},
		}},
		{hyperv1.AzurePlatform, []client.Object{
			&capiazure.AzureCluster{},
			&capiazure.AzureClusterIdentity{},
			&capiazure.AzureMachine{},
			&capiazure.AzureMachineTemplate{},
		}},
		{hyperv1.GCPPlatform, []client.Object{
			&capigcp.GCPCluster{},
			&capigcp.GCPMachine{},
			&capigcp.GCPMachineTemplate{},
		}},
		{hyperv1.IBMCloudPlatform, []client.Object{
			&capiibm.IBMVPCCluster{},
			&capiibm.IBMVPCMachine{},
			&capiibm.IBMVPCMachineTemplate{},
		}},
		{hyperv1.PowerVSPlatform, []client.Object{
			&capiibm.IBMPowerVSCluster{},
			&capiibm.IBMPowerVSImage{},
			&capiibm.IBMPowerVSMachine{},
			&capiibm.IBMPowerVSMachineTemplate{},
		}},
		{hyperv1.OpenStackPlatform, []client.Object{
			&capiopenstackv1alpha1.OpenStackServer{},
			&capiopenstackv1beta2.OpenStackCluster{},
			&capiopenstackv1beta2.OpenStackMachine{},
			&capiopenstackv1beta2.OpenStackMachineTemplate{},
			&orcv1alpha1.Image{},
		}},
		{hyperv1.AgentPlatform, []client.Object{
			&agentv1.AgentMachine{},
			&agentv1.AgentMachineTemplate{},
			&agentv1.AgentCluster{},
		}},
		{hyperv1.KubevirtPlatform, []client.Object{
			&capikubevirt.KubevirtMachine{},
			&capikubevirt.KubevirtMachineTemplate{},
			&capikubevirt.KubevirtCluster{},
		}},
	}

	if platformType == hyperv1.NonePlatform {
		// The None platform has no infrastructure provider resources.
		return nil
	}

	for _, platform := range resourcesByPlatform {
		if platform.platform == platformType {
			return platform.resources
		}
	}

	// The platform is unknown (e.g. the HostedCluster could not be read).
	// Return every platform's resources; the caller gates each one against API
	// discovery, so only CRDs registered on the cluster are dumped.
	var all []client.Object
	for _, platform := range resourcesByPlatform {
		all = append(all, platform.resources...)
	}
	return all
}
