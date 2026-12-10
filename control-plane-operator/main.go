package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	availabilityprober "github.com/openshift/hypershift/availability-prober"
	hyperclient "github.com/openshift/hypershift/client/clientset/clientset"
	"github.com/openshift/hypershift/control-plane-operator/controllers/awsprivatelink"
	"github.com/openshift/hypershift/control-plane-operator/controllers/azureprivatelinkservice"
	"github.com/openshift/hypershift/control-plane-operator/controllers/gcpprivateserviceconnect"
	"github.com/openshift/hypershift/control-plane-operator/controllers/healthcheck"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/kas"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	endpointresolver "github.com/openshift/hypershift/control-plane-operator/endpoint-resolver"
	"github.com/openshift/hypershift/control-plane-operator/featuregates"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator"
	metricsproxy "github.com/openshift/hypershift/control-plane-operator/metrics-proxy"
	pkiconfig "github.com/openshift/hypershift/control-plane-pki-operator/config"
	"github.com/openshift/hypershift/dnsresolver"
	etcdbackup "github.com/openshift/hypershift/etcd-backup"
	etcddefrag "github.com/openshift/hypershift/etcd-defrag"
	etcdupload "github.com/openshift/hypershift/etcd-upload"
	ignitionserver "github.com/openshift/hypershift/ignition-server/cmd"
	kasbootstrap "github.com/openshift/hypershift/kas-bootstrap"
	konnectivityhttpsproxy "github.com/openshift/hypershift/konnectivity-https-proxy"
	konnectivitysocks5proxy "github.com/openshift/hypershift/konnectivity-socks5-proxy"
	kubernetesdefaultproxy "github.com/openshift/hypershift/kubernetes-default-proxy"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	hyperapi "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/azureutil"
	"github.com/openshift/hypershift/support/capabilities"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/events"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/metrics"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/releaseinfo"
	"github.com/openshift/hypershift/support/rhobsmonitoring"
	"github.com/openshift/hypershift/support/supportedversion"
	"github.com/openshift/hypershift/support/thirdparty/library-go/pkg/image/reference"
	"github.com/openshift/hypershift/support/upsert"
	syncfgconfigmap "github.com/openshift/hypershift/sync-fg-configmap"
	syncglobalpullsecret "github.com/openshift/hypershift/sync-global-pullsecret"
	tokenminter "github.com/openshift/hypershift/token-minter"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v5"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/privatedns/armprivatedns"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	_ "k8s.io/client-go/plugin/pkg/client/auth/gcp"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/spf13/cobra"
	"go.uber.org/zap/zapcore"
)

var setupLog = ctrl.Log.WithName("setup")

func main() {
	// Ensure compatibility with Kubernetes API servers that do not fully support the
	// 'sendInitialEvents' watch parameter by disabling the WatchListClient feature by default.
	// This covers all subcommands (ignition-server, etcd-defrag, etc.) dispatched from this binary.
	if _, ok := os.LookupEnv("KUBE_FEATURE_WatchListClient"); !ok {
		os.Setenv("KUBE_FEATURE_WatchListClient", "false")
	}

	ctrl.SetLogger(zap.New(zap.JSONEncoder(func(o *zapcore.EncoderConfig) {
		o.EncodeTime = zapcore.RFC3339TimeEncoder
	})))
	basename := filepath.Base(os.Args[0])
	cmd := commandFor(basename)

	cmd.Version = supportedversion.GetRevision()

	if err := cmd.Execute(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}

func commandFor(name string) *cobra.Command {
	var cmd *cobra.Command
	switch name {
	case "kas-bootstrap":
		cmd = kasbootstrap.NewRunCommand()
	case "ignition-server":
		cmd = ignitionserver.NewStartCommand()
	case "konnectivity-socks5-proxy":
		cmd = konnectivitysocks5proxy.NewStartCommand()
	case "konnectivity-https-proxy":
		cmd = konnectivityhttpsproxy.NewStartCommand()
	case "availability-prober":
		cmd = availabilityprober.NewStartCommand()
	case "token-minter":
		cmd = tokenminter.NewStartCommand()
	case "etcd-defrag-controller":
		cmd = etcddefrag.NewStartCommand()
	case "etcd-upload":
		cmd = etcdupload.NewStartCommand()
	case "sync-fg-configmap":
		cmd = syncfgconfigmap.NewRunCommand()
	case "sync-global-pullsecret":
		cmd = syncglobalpullsecret.NewRunCommand()
	case "fetch-etcd-certs":
		cmd = etcdbackup.NewFetchCertsCommand()
	case "endpoint-resolver":
		cmd = endpointresolver.NewStartCommand()
	case "metrics-proxy":
		cmd = metricsproxy.NewStartCommand()
	default:
		// for the default case, there is no need
		// to convert flags, return immediately
		return defaultCommand()
	}
	convertArgsIfNecessary(cmd)
	return cmd
}

// convertArgsIfNecessary will convert go-style single dash flags
// to POSIX compliant flags that work with spf13/pflag
func convertArgsIfNecessary(cmd *cobra.Command) {
	commandArgs := []string{}
	for i := 1; i < len(os.Args); i++ {
		arg := os.Args[i]
		if !strings.HasPrefix(arg, "--") && strings.HasPrefix(arg, "-") {
			flagName := arg[1:]
			if strings.Contains(flagName, "=") {
				parts := strings.SplitN(flagName, "=", 2)
				flagName = parts[0]
			}
			if flag := cmd.Flags().Lookup(flagName); flag != nil {
				commandArgs = append(commandArgs, "-"+arg)
				continue
			}
		}
		commandArgs = append(commandArgs, arg)
	}
	cmd.SetArgs(commandArgs)
}

func defaultCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use: "control-plane-operator",
		Run: func(cmd *cobra.Command, args []string) {
			_ = cmd.Help()
			os.Exit(1)
		},
	}
	cmd.AddCommand(NewStartCommand())
	cmd.AddCommand(hostedclusterconfigoperator.NewCommand())
	cmd.AddCommand(konnectivitysocks5proxy.NewStartCommand())
	cmd.AddCommand(konnectivityhttpsproxy.NewStartCommand())
	cmd.AddCommand(availabilityprober.NewStartCommand())
	cmd.AddCommand(tokenminter.NewStartCommand())
	cmd.AddCommand(ignitionserver.NewStartCommand())
	cmd.AddCommand(etcddefrag.NewStartCommand())
	cmd.AddCommand(kubernetesdefaultproxy.NewStartCommand())
	cmd.AddCommand(dnsresolver.NewCommand())
	cmd.AddCommand(etcdbackup.NewStartCommand())
	cmd.AddCommand(etcdbackup.NewFetchCertsCommand())
	cmd.AddCommand(etcdupload.NewStartCommand())
	cmd.AddCommand(kasbootstrap.NewRunCommand())
	cmd.AddCommand(syncfgconfigmap.NewRunCommand())
	cmd.AddCommand(syncglobalpullsecret.NewRunCommand())
	cmd.AddCommand(endpointresolver.NewStartCommand())
	cmd.AddCommand(metricsproxy.NewStartCommand())
	return cmd
}

// For now, since the hosted cluster config operator is treated like any other
// release payload component but isn't actually part of a release payload,
// enable the user to specify an image directly as a flag, and otherwise
// try and detect the control plane operator's image to use instead.
func newOperatorImageLookup(mgr ctrl.Manager, namespace, deploymentName string) func(string) (string, error) {
	return func(userSpecifiedImage string) (string, error) {
		if len(userSpecifiedImage) > 0 {
			setupLog.Info("using image from arguments", "image", userSpecifiedImage)
			return userSpecifiedImage, nil
		}
		ctx := context.Background()
		if podName := os.Getenv("POD_NAME"); podName != "" {
			me := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: podName}}
			if err := mgr.GetAPIReader().Get(ctx, crclient.ObjectKeyFromObject(me), me); err != nil {
				return "", fmt.Errorf("failed to get operator pod %s: %w", crclient.ObjectKeyFromObject(me), err)
			}

			for _, container := range me.Spec.Containers {
				// If CPO container image is a sha256 reference, use it
				if container.Name == "control-plane-operator" {
					if strings.Contains(container.Image, "@sha256:") {
						return container.Image, nil
					}
				}
			}

			// Use the container status to make sure we get the sha256 reference
			for _, container := range me.Status.ContainerStatuses {
				if container.Name == "control-plane-operator" {
					image := strings.TrimPrefix(container.ImageID, "docker-pullable://")
					if ref, err := reference.Parse(image); err == nil && ref.Registry != "" {
						return image, nil
					}
				}
			}
		}
		deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: deploymentName}}
		if err := mgr.GetAPIReader().Get(ctx, crclient.ObjectKeyFromObject(deployment), deployment); err != nil {
			return "", fmt.Errorf("failed to get operator deployment: %w", err)
		}
		for _, container := range deployment.Spec.Template.Spec.Containers {
			if container.Name == "control-plane-operator" {
				setupLog.Info("using operator image from deployment")
				return container.Image, nil
			}
		}
		return "", fmt.Errorf("couldn't locate operator container on deployment")
	}
}

func buildComponentImages(hccoImage, socks5ProxyImage, availabilityProberImage, tokenMinterImage, cpoImage, imageOverridesStr string) map[string]string {
	componentImages := map[string]string{
		podspec.AvailabilityProberImageName: availabilityProberImage,
		"hosted-cluster-config-operator":    hccoImage,
		"socks5-proxy":                      socks5ProxyImage,
		"token-minter":                      tokenMinterImage,
		podspec.CPOImageName:                cpoImage,
		podspec.CPPKIOImageName:             cpoImage,
	}
	for _, pair := range strings.Split(imageOverridesStr, ",") {
		if pair == "" {
			continue
		}
		kv := strings.SplitN(pair, "=", 2)
		if len(kv) != 2 {
			setupLog.Info("WARNING: skipping malformed image override entry", "entry", pair)
			continue
		}
		componentImages[kv[0]] = kv[1]
	}
	return componentImages
}

func buildImageRegistryOverrides(registryOverrides map[string]string) map[string][]string {
	var imageRegistryOverrides map[string][]string

	openShiftImgOverrides, ok := os.LookupEnv("OPENSHIFT_IMG_OVERRIDES")
	if ok {
		imageRegistryOverrides = imageregistry.ConvertImageRegistryOverrideStringToMap(openShiftImgOverrides)
	}

	if len(registryOverrides) > 0 {
		if imageRegistryOverrides == nil {
			imageRegistryOverrides = map[string][]string{}
		}
		for registry, override := range registryOverrides {
			if _, exists := imageRegistryOverrides[registry]; !exists {
				imageRegistryOverrides[registry] = []string{}
			}
			imageRegistryOverrides[registry] = append(imageRegistryOverrides[registry], override)
		}
	}

	return imageRegistryOverrides
}

func buildReleaseProviders(componentImages map[string]string, registryOverrides map[string]string, imageRegistryOverrides map[string][]string) (
	*releaseinfo.ProviderWithOpenShiftImageRegistryOverridesDecorator,
	*releaseinfo.ProviderWithOpenShiftImageRegistryOverridesDecorator,
) {
	// The control plane and data plane release lookups each get their own cache.
	// CachedProvider is keyed by pull spec only, and the two lookups use different
	// credentials: the control plane release lookup adds the provider-supplied
	// control plane release pull secret. With a shared cache, a release image
	// cached by a control plane lookup would be returned to a data plane lookup of
	// the same pull spec without the registry ever checking the cluster pull secret.
	newCoreReleaseProvider := func() *releaseinfo.StaticProviderDecorator {
		return &releaseinfo.StaticProviderDecorator{
			Delegate: &releaseinfo.CachedProvider{
				Inner: &releaseinfo.RegistryClientProvider{},
				Cache: map[string]*releaseinfo.ReleaseImage{},
			},
			ComponentImages: componentImages,
		}
	}

	// It should be used to lookup spec.releaseImage.
	userReleaseProvider := &releaseinfo.ProviderWithOpenShiftImageRegistryOverridesDecorator{
		Delegate: &releaseinfo.RegistryMirrorProviderDecorator{
			Delegate:          newCoreReleaseProvider(),
			RegistryOverrides: nil, // UserReleaseProvider shouldn't include registry overrides as they should not get propagated to the data plane.
		},
	}
	userReleaseProvider.SetOpenShiftImageRegistryOverrides(imageRegistryOverrides)

	// It should be used to lookup spec.controlPlaneReleaseImage.
	cpReleaseProvider := &releaseinfo.ProviderWithOpenShiftImageRegistryOverridesDecorator{
		Delegate: &releaseinfo.RegistryMirrorProviderDecorator{
			Delegate:          newCoreReleaseProvider(),
			RegistryOverrides: registryOverrides,
		},
	}
	cpReleaseProvider.SetOpenShiftImageRegistryOverrides(imageRegistryOverrides)

	return cpReleaseProvider, userReleaseProvider
}

func NewStartCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Runs the HyperShift Control Plane Operator",
	}

	var (
		namespace                        string
		deploymentName                   string
		metricsAddr                      string
		healthProbeAddr                  string
		cpoImage                         string
		hostedClusterConfigOperatorImage string
		socks5ProxyImage                 string
		availabilityProberImage          string
		tokenMinterImage                 string
		inCluster                        bool
		enableCIDebugOutput              bool
		enableGMPMonitoring              bool
		registryOverrides                map[string]string
		userReleaseRegistryOverrides     map[string]string
		imageOverridesStr                string
		featureSet                       string
	)

	cmd.Flags().StringVar(&namespace, "namespace", os.Getenv("MY_NAMESPACE"), "The namespace this operator lives in (required)")
	cmd.Flags().StringVar(&deploymentName, "deployment-name", "control-plane-operator", "The name of the deployment of this operator. If possible, submit the podName through the POD_NAME env var instead to allow resolving to a sha256 reference.")
	cmd.Flags().StringVar(&metricsAddr, "metrics-addr", "0.0.0.0:8080", "The address the metric endpoint binds to.")
	cmd.Flags().StringVar(&healthProbeAddr, "health-probe-addr", "0.0.0.0:6060", "The address for the health probe endpoint.")
	cmd.Flags().StringVar(&hostedClusterConfigOperatorImage, "hosted-cluster-config-operator-image", "", "A specific operator image. (defaults to match this operator if running in a deployment)")
	cmd.Flags().StringVar(&socks5ProxyImage, "socks5-proxy-image", "", "Image to use for socks5-proxy. (defaults to match this operator if running in a deployment)")
	cmd.Flags().StringVar(&availabilityProberImage, "availability-prober-image", "", "Image to use for probing apiserver availability. (defaults to match this operator if running in a deployment)")
	cmd.Flags().StringVar(&tokenMinterImage, "token-minter-image", "", "Image to use for the token minter. (defaults to match this operator if running in a deployment)")
	cmd.Flags().BoolVar(&inCluster, "in-cluster", true, "If false, the operator will be assumed to be running outside a kube "+
		"cluster and will make some internal decisions to ease local development (e.g. using external endpoints where possible"+
		"to avoid assuming access to the service network)")
	cmd.Flags().BoolVar(&enableCIDebugOutput, "enable-ci-debug-output", false, "If extra CI debug output should be enabled")
	cmd.Flags().BoolVar(&enableGMPMonitoring, "enable-gmp-monitoring", false, "If true, emit Google Managed Prometheus (monitoring.googleapis.com) monitoring resources instead of monitoring.coreos.com resources")
	cmd.Flags().StringToStringVar(&registryOverrides, "registry-overrides", map[string]string{}, "registry-overrides contains the source registry string as a key and the destination registry string as value. Images before being applied are scanned for the source registry string and if found the string is replaced with the destination registry string. Format is: sr1=dr1,sr2=dr2")
	cmd.Flags().StringToStringVar(&userReleaseRegistryOverrides, "user-release-registry-overrides", map[string]string{}, "user-release-registry-overrides applies registry substitution to images resolved from the user (data-plane) release image, i.e. spec.releaseImage. When set, component images stamped into HCP pod specs from the user release (e.g. kube-rbac-proxy sidecars) are redirected to the specified registry. Does not inherit from --registry-overrides. Format is: sr1=dr1,sr2=dr2")
	cmd.Flags().StringVar(&imageOverridesStr, "image-overrides", "",
		"List of images that should be used for a hosted cluster control plane instead of images from OpenShift release specified in HostedCluster. "+
			"Format is: name1=image1,name2=image2. \"nameX\" is name of an image in OpenShift release (e.g. \"cluster-network-operator\"). "+
			"\"imageX\" is container image name (e.g. \"quay.io/foo/my-network-operator:latest\"). The container image name is still subject of registry name "+
			"replacement when --registry-overrides is used.")

	cmd.Run = func(cmd *cobra.Command, args []string) {
		setupLog.Info("Starting hypershift-controlplane-manager", "version", supportedversion.String())
		ctx := ctrl.SetupSignalHandler()

		restConfig := ctrl.GetConfigOrDie()
		restConfig.UserAgent = "hypershift-controlplane-manager"
		leaseDuration := time.Second * 60
		renewDeadline := time.Second * 40
		retryPeriod := time.Second * 15
		mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
			Scheme: hyperapi.Scheme,
			Metrics: metricsserver.Options{
				BindAddress: metricsAddr,
			},
			WebhookServer: webhook.NewServer(webhook.Options{
				Port: 9443,
			}),
			LeaderElection:                true,
			LeaderElectionID:              "control-plane-operator-leader-elect",
			LeaderElectionResourceLock:    "leases",
			LeaderElectionNamespace:       namespace,
			LeaderElectionReleaseOnCancel: true,
			LeaseDuration:                 &leaseDuration,
			RenewDeadline:                 &renewDeadline,
			RetryPeriod:                   &retryPeriod,
			HealthProbeBindAddress:        healthProbeAddr,
			Cache: cache.Options{
				DefaultFieldSelector: fields.OneTermEqualSelector("metadata.namespace", namespace),
			},
		})
		if err != nil {
			setupLog.Error(err, "unable to start manager")
			os.Exit(1)
		}
		if err = mgr.GetFieldIndexer().IndexField(ctx, &corev1.Event{}, events.EventInvolvedObjectUIDField, func(object crclient.Object) []string {
			event := object.(*corev1.Event)
			return []string{string(event.InvolvedObject.UID)}
		}); err != nil {
			setupLog.Error(err, "failed to setup event involvedObject.uid index")
			os.Exit(1)
		}

		kubeDiscoveryClient, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
		if err != nil {
			setupLog.Error(err, "unable to create discovery client")
			os.Exit(1)
		}

		mgmtClusterCaps, err := capabilities.DetectManagementClusterCapabilities(kubeDiscoveryClient)
		if err != nil {
			setupLog.Error(err, "unable to detect cluster capabilities")
			os.Exit(1)
		}
		setupLog.Info("Native sidecar containers support", "enabled", mgmtClusterCaps.Has(capabilities.CapabilityNativeSidecarContainers))

		hcpClient, err := hyperclient.NewForConfig(mgr.GetConfig())
		if err != nil {
			setupLog.Error(err, "unable to create hcp client")
			os.Exit(1)
		}
		hcpList, err := hcpClient.HypershiftV1beta1().HostedControlPlanes(namespace).List(ctx, metav1.ListOptions{})
		if err != nil || len(hcpList.Items) == 0 {
			setupLog.Error(err, "failed to get hostedcontrolplane for the cluster")
			os.Exit(1)
		}
		hcp := &hcpList.Items[0]

		// The HyperShift operator is generally able to specify with precision the images
		// that we need to use here. In order to be backwards-compatible, though, we need
		// to do so with environment variables. While it's possible that a more vigorous
		// refactor could remove the following self-referential image lookup code entirely,
		// for now we remove it in practice by using the environment variables, when set.
		for env, into := range map[string]*string{
			"CONTROL_PLANE_OPERATOR_IMAGE":         &cpoImage,
			"HOSTED_CLUSTER_CONFIG_OPERATOR_IMAGE": &hostedClusterConfigOperatorImage,
			"SOCKS5_PROXY_IMAGE":                   &socks5ProxyImage,
			"AVAILABILITY_PROBER_IMAGE":            &availabilityProberImage,
			"TOKEN_MINTER_IMAGE":                   &tokenMinterImage,
			"HYPERSHIFT_FEATURESET":                &featureSet,
		} {
			if value := os.Getenv(env); value != "" {
				*into = value
			}
		}

		// configure the featuregates based on featureset
		featuregates.ConfigureFeatureSet(featureSet)

		lookupOperatorImage := newOperatorImageLookup(mgr, namespace, deploymentName)

		if err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 30*time.Second, true, func(ctx context.Context) (bool, error) {
			hostedClusterConfigOperatorImage, err = lookupOperatorImage(hostedClusterConfigOperatorImage)
			if err != nil {
				return false, err
			}
			// Apparently this is occasionally set to an empty string
			if hostedClusterConfigOperatorImage == "" {
				setupLog.Info("hosted cluster config operator image is empty, retrying")
				return false, nil
			}
			return true, nil
		}); err != nil {
			setupLog.Error(err, fmt.Sprintf("failed to find operator image: %s", err), "controller", "hosted-control-plane")
			os.Exit(1)
		}
		setupLog.Info("using operator image", "image", hostedClusterConfigOperatorImage)

		socks5ProxyImage, err = lookupOperatorImage(socks5ProxyImage)
		if err != nil {
			setupLog.Error(err, fmt.Sprintf("failed to find socks5 proxy image: %s", err), "controller", "hosted-control-plane")
			os.Exit(1)
		}
		setupLog.Info("using socks5 proxy image", "image", socks5ProxyImage)

		availabilityProberImage, err = lookupOperatorImage(availabilityProberImage)
		if err != nil {
			setupLog.Error(err, fmt.Sprintf("failed to find availability prober image: %s", err), "controller", "hosted-control-plane")
			os.Exit(1)
		}
		setupLog.Info("using availability prober image", "image", availabilityProberImage)

		tokenMinterImage, err = lookupOperatorImage(tokenMinterImage)
		if err != nil {
			setupLog.Error(err, fmt.Sprintf("failed to find token minter image: %s", err), "controller", "hosted-control-plane")
			os.Exit(1)
		}
		setupLog.Info("using token minter image", "image", tokenMinterImage)

		cpoImage = os.Getenv("CONTROL_PLANE_OPERATOR_IMAGE")
		cpoImage, err = lookupOperatorImage(cpoImage)
		if err != nil {
			setupLog.Error(err, "failed to find controlplane-operator-image")
			os.Exit(1)
		}
		setupLog.Info("Using CPO image", "image", cpoImage)

		certRotationScale, err := pkiconfig.GetCertRotationScale()
		if err != nil {
			setupLog.Error(err, "failed to determine cert rotation scale")
			os.Exit(1)
		}

		componentImages := buildComponentImages(hostedClusterConfigOperatorImage, socks5ProxyImage, availabilityProberImage, tokenMinterImage, cpoImage, imageOverridesStr)
		imageRegistryOverrides := buildImageRegistryOverrides(registryOverrides)

		cpReleaseProvider, userReleaseProvider := buildReleaseProviders(componentImages, registryOverrides, imageRegistryOverrides)

		imageMetaDataProvider := &imageregistry.RegistryClientImageMetadataProvider{}
		imageMetaDataProvider.SetOpenShiftImageRegistryOverrides(imageRegistryOverrides)

		defaultIngressDomain := os.Getenv(config.DefaultIngressDomainEnvVar)

		metricsSet, err := metrics.MetricsSetFromEnv()
		if err != nil {
			setupLog.Error(err, "invalid metrics set")
			os.Exit(1)
		}
		setupLog.Info("Using metrics set", "set", metricsSet.String())

		if err := metrics.ValidateGMPMonitoring(enableGMPMonitoring, os.Getenv(rhobsmonitoring.EnvironmentVariable) == "1"); err != nil {
			setupLog.Error(err, "invalid monitoring configuration")
			os.Exit(1)
		}
		setupLog.Info("Using monitoring configuration", "gmpMonitoring", enableGMPMonitoring)

		enableCVOManagementClusterMetricsAccess := (os.Getenv(config.EnableCVOManagementClusterMetricsAccessEnvVar) == "1")

		if err := (&hostedcontrolplane.HostedControlPlaneReconciler{
			Client:                                  mgr.GetClient(),
			GVKAccessChecker:                        component.NewGVKAccessCache(mgr.GetAPIReader()),
			ManagementClusterCapabilities:           mgmtClusterCaps,
			ReleaseProvider:                         cpReleaseProvider,
			UserReleaseProvider:                     userReleaseProvider,
			UserReleaseRegistryOverrides:            userReleaseRegistryOverrides,
			EnableCIDebugOutput:                     enableCIDebugOutput,
			OperateOnReleaseImage:                   os.Getenv("OPERATE_ON_RELEASE_IMAGE"),
			DefaultIngressDomain:                    defaultIngressDomain,
			MetricsSet:                              metricsSet,
			EnableGMPMonitoring:                     enableGMPMonitoring,
			KASHealthMetrics:                        kas.NewKASHealthMetrics(crmetrics.Registry),
			CertRotationScale:                       certRotationScale,
			EnableCVOManagementClusterMetricsAccess: enableCVOManagementClusterMetricsAccess,
			ImageMetadataProvider:                   imageMetaDataProvider,
		}).SetupWithManager(mgr, upsert.New(enableCIDebugOutput).CreateOrUpdate, hcp); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "hosted-control-plane")
			os.Exit(1)
		}

		if err := (&healthcheck.HealthCheckUpdater{
			Client:             mgr.GetClient(),
			HostedControlPlane: crclient.ObjectKey{Namespace: hcp.Namespace, Name: hcp.Name},
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "health-check-updater")
			os.Exit(1)
		}

		setupPrivatePlatformControllers(ctx, mgr, hcp, namespace, enableCIDebugOutput, mgmtClusterCaps)

		if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
			setupLog.Error(err, "unable to set up health check")
			os.Exit(1)
		}
		if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
			setupLog.Error(err, "unable to set up ready check")
			os.Exit(1)
		}

		setupLog.Info("starting manager")
		if err := mgr.Start(ctx); err != nil {
			setupLog.Error(err, "problem running manager")
		}
	}

	return cmd
}

func setupPrivatePlatformControllers(ctx context.Context, mgr ctrl.Manager, hcp *hyperv1.HostedControlPlane, namespace string, enableCIDebugOutput bool, mgmtClusterCaps *capabilities.ManagementClusterCapabilities) {
	if !netutil.IsPrivateHCP(hcp) || !mgmtClusterCaps.Has(capabilities.CapabilityRoute) {
		return
	}

	switch hcp.Spec.Platform.Type {
	case hyperv1.AWSPlatform:
		setupAWSPrivateControllers(ctx, mgr, namespace, enableCIDebugOutput)
	case hyperv1.GCPPlatform:
		setupGCPPrivateControllers(ctx, mgr, namespace, enableCIDebugOutput)
	case hyperv1.AzurePlatform:
		setupAzurePrivateControllers(ctx, mgr, hcp, namespace, enableCIDebugOutput)
	}
}

func setupAWSPrivateControllers(ctx context.Context, mgr ctrl.Manager, namespace string, enableCIDebugOutput bool) {
	controllerName := "PrivateKubeAPIServerServiceObserver"
	if err := (&awsprivatelink.PrivateServiceObserver{
		Client:                 mgr.GetClient(),
		ControllerName:         controllerName,
		ServiceNamespace:       namespace,
		ServiceName:            manifests.KubeAPIServerPrivateServiceName,
		HCPNamespace:           namespace,
		CreateOrUpdateProvider: upsert.New(enableCIDebugOutput),
	}).SetupWithManager(ctx, mgr); err != nil {
		controllerName = awsprivatelink.ControllerName(manifests.KubeAPIServerPrivateServiceName)
		setupLog.Error(err, "unable to create controller", "controller", controllerName)
		os.Exit(1)
	}

	controllerName = "PrivateIngressServiceObserver"
	if err := (&awsprivatelink.PrivateServiceObserver{
		Client:                 mgr.GetClient(),
		ControllerName:         controllerName,
		ServiceNamespace:       namespace,
		ServiceName:            manifests.PrivateRouterService("").Name,
		HCPNamespace:           namespace,
		CreateOrUpdateProvider: upsert.New(enableCIDebugOutput),
	}).SetupWithManager(ctx, mgr); err != nil {
		controllerName = awsprivatelink.ControllerName(manifests.PrivateRouterService("").Name)
		setupLog.Error(err, "unable to create controller", "controller", controllerName)
		os.Exit(1)
	}

	if err := (&awsprivatelink.AWSEndpointServiceReconciler{
		CreateOrUpdateProvider: upsert.New(enableCIDebugOutput),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "aws-endpoint-service")
		os.Exit(1)
	}
}

func setupGCPPrivateControllers(ctx context.Context, mgr ctrl.Manager, namespace string, enableCIDebugOutput bool) {
	observerControllerName := "GCPPrivateServiceObserver"
	if err := (&gcpprivateserviceconnect.GCPPrivateServiceObserver{
		Client:                 mgr.GetClient(),
		ControllerName:         observerControllerName,
		ServiceNamespace:       namespace,
		ServiceName:            manifests.PrivateRouterService("").Name,
		HCPNamespace:           namespace,
		CreateOrUpdateProvider: upsert.New(enableCIDebugOutput),
	}).SetupWithManager(ctx, mgr); err != nil {
		observerControllerName = gcpprivateserviceconnect.ControllerName(manifests.PrivateRouterService("").Name)
		setupLog.Error(err, "unable to create controller", "controller", observerControllerName)
		os.Exit(1)
	}

	endpointControllerName := "GCPPrivateServiceConnectEndpoint"
	if err := (&gcpprivateserviceconnect.GCPPrivateServiceConnectReconciler{
		Client:                 mgr.GetClient(),
		CreateOrUpdateProvider: upsert.New(enableCIDebugOutput),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", endpointControllerName)
		os.Exit(1)
	}
}

func setupAzurePrivateControllers(ctx context.Context, mgr ctrl.Manager, hcp *hyperv1.HostedControlPlane, namespace string, enableCIDebugOutput bool) {
	if azureutil.IsAroHCP() {
		return
	}
	if hcp.Spec.Platform.Azure == nil || hcp.Spec.Platform.Azure.Private.Type == "" {
		setupLog.Error(fmt.Errorf("azure platform or private connectivity is not configured"), "skipping Azure Private Link observer setup")
		return
	}

	azureObserverName := "AzurePrivateLinkServiceObserver"
	if err := (&azureprivatelinkservice.AzurePrivateLinkServiceObserver{
		Client:                 mgr.GetClient(),
		ControllerName:         azureObserverName,
		ServiceNamespace:       namespace,
		ServiceName:            manifests.PrivateRouterService("").Name,
		HCPNamespace:           namespace,
		CreateOrUpdateProvider: upsert.New(enableCIDebugOutput),
	}).SetupWithManager(ctx, mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", azureObserverName)
		os.Exit(1)
	}

	if oauthStrategy := netutil.ServicePublishingStrategyByTypeForHCP(hcp, hyperv1.OAuthServer); oauthStrategy != nil && oauthStrategy.Type == hyperv1.LoadBalancer {
		azureOAuthObserverName := "AzurePrivateLinkServiceOAuthObserver"
		if err := (&azureprivatelinkservice.AzurePrivateLinkServiceObserver{
			Client:                 mgr.GetClient(),
			ControllerName:         azureOAuthObserverName,
			ServiceNamespace:       namespace,
			ServiceName:            cpomanifests.OauthServerService("").Name,
			HCPNamespace:           namespace,
			CreateOrUpdateProvider: upsert.New(enableCIDebugOutput),
		}).SetupWithManager(ctx, mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", azureOAuthObserverName)
			os.Exit(1)
		}
	}

	cloudConfig, err := azureutil.GetAzureCloudConfiguration(hcp.Spec.Platform.Azure.Cloud)
	if err != nil {
		setupLog.Error(err, "failed to get Azure cloud configuration")
		os.Exit(1)
	}
	azureCreds, err := azidentity.NewDefaultAzureCredential(
		&azidentity.DefaultAzureCredentialOptions{
			ClientOptions: azcore.ClientOptions{Cloud: cloudConfig},
		},
	)
	if err != nil {
		setupLog.Error(err, "failed to create Azure credentials")
		os.Exit(1)
	}
	azureSubscriptionID := hcp.Spec.Platform.Azure.SubscriptionID
	armClientOpts := azureutil.NewARMClientOptions(cloudConfig)
	peClient, err := armnetwork.NewPrivateEndpointsClient(azureSubscriptionID, azureCreds, armClientOpts)
	if err != nil {
		setupLog.Error(err, "failed to create Azure Private Endpoints client")
		os.Exit(1)
	}
	dnsZonesClient, err := armprivatedns.NewPrivateZonesClient(azureSubscriptionID, azureCreds, armClientOpts)
	if err != nil {
		setupLog.Error(err, "failed to create Azure Private DNS Zones client")
		os.Exit(1)
	}
	vnetLinksClient, err := armprivatedns.NewVirtualNetworkLinksClient(azureSubscriptionID, azureCreds, armClientOpts)
	if err != nil {
		setupLog.Error(err, "failed to create Azure Virtual Network Links client")
		os.Exit(1)
	}
	recordSetsClient, err := armprivatedns.NewRecordSetsClient(azureSubscriptionID, azureCreds, armClientOpts)
	if err != nil {
		setupLog.Error(err, "failed to create Azure Record Sets client")
		os.Exit(1)
	}

	azureReconcilerName := "AzurePrivateLinkServiceReconciler"
	if err = (&azureprivatelinkservice.AzurePrivateLinkServiceReconciler{
		Client:              mgr.GetClient(),
		PrivateEndpoints:    peClient,
		PrivateDNSZones:     dnsZonesClient,
		VirtualNetworkLinks: vnetLinksClient,
		RecordSets:          recordSetsClient,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", azureReconcilerName)
		os.Exit(1)
	}
}
