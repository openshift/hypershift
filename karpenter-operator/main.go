package main

import (
	"context"
	"fmt"
	"os"
	"time"

	hypershiftclient "github.com/openshift/hypershift/client/clientset/clientset"
	"github.com/openshift/hypershift/karpenter-operator/controllers/karpenter"
	"github.com/openshift/hypershift/karpenter-operator/controllers/karpenterignition"
	"github.com/openshift/hypershift/karpenter-operator/controllers/nodeclass"
	hyperapi "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/imageregistry"
	karpenterutil "github.com/openshift/hypershift/support/karpenter"
	"github.com/openshift/hypershift/support/releaseinfo"

	awskarpenterapis "github.com/aws/karpenter-provider-aws/pkg/apis"
	awskarpenterv1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/spf13/cobra"
)

var (
	setupLog = ctrl.Log.WithName("setup")

	targetKubeconfig          string
	namespace                 string
	controlPlaneOperatorImage string
	hypershiftOperatorImage   string
	ignitionEndpoint          string
	registryOverrides         map[string]string
	standaloneAdapter         bool
)

func main() {
	rootCmd := &cobra.Command{
		Use:   "karpenter-operator",
		Short: "Karpenter Operator is a Kubernetes operator for managing Karpenter",
		Run: func(cmd *cobra.Command, args []string) {
			opts := zap.Options{
				Development: true,
			}
			// opts.BindFlags(flag.CommandLine)
			// flag.Parse()
			ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

			if err := run(ctrl.SetupSignalHandler()); err != nil {
				setupLog.Error(err, "unable to start manager")
				os.Exit(1)
			}
		},
	}

	rootCmd.PersistentFlags().StringVar(&targetKubeconfig, "target-kubeconfig", "", "Path to guest side kubeconfig file. Where the karpenter CRs (nodeClaim, nodePool, nodeClass) live")
	rootCmd.PersistentFlags().StringVar(&namespace, "namespace", "", "The namespace to infer input for reconciliation, e.g the userData secret")
	rootCmd.PersistentFlags().StringVar(&controlPlaneOperatorImage, "control-plane-operator-image", "", "The image to run the tokenMinter and the availability prober")
	rootCmd.PersistentFlags().StringVar(&hypershiftOperatorImage, "hypershift-operator-image", "", "The HyperShift operator image to use for token generation")
	rootCmd.PersistentFlags().StringVar(&ignitionEndpoint, "ignition-endpoint", "", "The ignition server endpoint for node bootstrap")
	rootCmd.PersistentFlags().StringToStringVar(&registryOverrides, "registry-overrides", map[string]string{}, "Registry overrides in format: sr1=dr1,sr2=dr2")
	rootCmd.PersistentFlags().BoolVar(&standaloneAdapter, "enable-standalone-karpenter-operator", false, "Run HyperShift Karpenter adapter controllers alongside standalone operator")

	_ = rootCmd.MarkPersistentFlagRequired("target-kubeconfig")
	_ = rootCmd.MarkPersistentFlagRequired("namespace")
	_ = rootCmd.MarkPersistentFlagRequired("control-plane-operator-image")
	_ = rootCmd.MarkPersistentFlagRequired("hypershift-operator-image")
	_ = rootCmd.MarkPersistentFlagRequired("ignition-endpoint")

	if err := rootCmd.Execute(); err != nil {
		setupLog.Error(err, "problem executing command")
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	managementKubeconfig, err := ctrl.GetConfig()
	if err != nil {
		return err
	}

	scheme := hyperapi.Scheme

	awsKarpanterGroupVersion := schema.GroupVersion{Group: awskarpenterapis.Group, Version: "v1"}
	metav1.AddToGroupVersion(scheme, awsKarpanterGroupVersion)
	scheme.AddKnownTypes(awsKarpanterGroupVersion, &awskarpenterv1.EC2NodeClass{})
	scheme.AddKnownTypes(awsKarpanterGroupVersion, &awskarpenterv1.EC2NodeClassList{})

	managementCluster, err := cluster.New(managementKubeconfig, func(opt *cluster.Options) {
		opt.Cache = cache.Options{
			DefaultNamespaces: map[string]cache.Config{namespace: {}},
			Scheme:            scheme,
		}
		opt.Scheme = scheme
	})
	if err != nil {
		return err
	}

	guestKubeconfig, err := kubeconfigFromFile(targetKubeconfig)
	if err != nil {
		return fmt.Errorf("failed to create guest kubeconfig: %w", err)
	}

	hcp, err := karpenterutil.GetHCP(ctx, managementCluster.GetAPIReader(), namespace)
	if err != nil {
		return fmt.Errorf("failed to get HCP: %w", err)
	}

	nodeClassGroupKind, err := resolveNodeClassGroupKind(hcp.Spec.Platform.Type)
	if err != nil {
		return fmt.Errorf("failed to resolve NodeClass group and kind: %w", err)
	}

	if standaloneAdapter {
		// In standalone mode the standalone karpenter-operator reconciles the Karpenter CRDs we need
		if err := waitForKarpenterCRDs(ctx, guestKubeconfig, hcp.Spec.Platform.Type); err != nil {
			return fmt.Errorf("failed waiting for standalone Karpenter CRDs: %w", err)
		}
	}

	managerOptions := newManagerOptions(scheme, managementKubeconfig, namespace, standaloneAdapter)
	if standaloneAdapter {
		// TODO(linkvt): Both the standalone operator and the adapter expose metrics on :8080, check if adapter metrics are needed
		managerOptions.Metrics = metricsserver.Options{BindAddress: "0"}
	}

	mgr, err := ctrl.NewManager(guestKubeconfig, managerOptions)
	if err != nil {
		return fmt.Errorf("failed to create manager: %w", err)
	}

	if err := mgr.Add(managementCluster); err != nil {
		return fmt.Errorf("failed to add managementCluster to controller runtime manager: %w", err)
	}

	if !standaloneAdapter {
		// The standalone karpenter-operator owns these responsibilities, the adapter only runs the ignition controller.
		hypershiftClient, err := hypershiftclient.NewForConfig(managementKubeconfig)
		if err != nil {
			return fmt.Errorf("failed to create hypershift client: %w", err)
		}

		r := karpenter.Reconciler{
			Namespace:                 namespace,
			ControlPlaneOperatorImage: controlPlaneOperatorImage,
			ReleaseProvider:           &releaseinfo.RegistryClientProvider{},
			HypershiftClient:          hypershiftClient,
		}
		if err := r.SetupWithManager(ctx, mgr, managementCluster); err != nil {
			return fmt.Errorf("failed to setup controller with manager: %w", err)
		}

		mac := karpenter.MachineApproverController{}
		if err := mac.SetupWithManager(mgr); err != nil {
			return fmt.Errorf("failed to setup controller with manager: %w", err)
		}

		encr := nodeclass.EC2NodeClassReconciler{
			Namespace: namespace,
		}
		if err := encr.SetupWithManager(ctx, mgr, managementCluster); err != nil {
			return fmt.Errorf("failed to setup controller with manager: %w", err)
		}
	}

	// Embedded mode installs NodeClass CRDs during controller setup; discover only after installation.
	nodeClassGVK, err := waitForNodeClassGVK(ctx, mgr.GetRESTMapper(), nodeClassGroupKind)
	if err != nil {
		return fmt.Errorf("failed to resolve NodeClass GVK: %w", err)
	}

	imageRegistryOverrides := map[string][]string{}
	openShiftImgOverrides, ok := os.LookupEnv("OPENSHIFT_IMG_OVERRIDES")
	if ok {
		imageRegistryOverrides = imageregistry.ConvertImageRegistryOverrideStringToMap(openShiftImgOverrides)
	}
	for registry, override := range registryOverrides {
		if _, exists := imageRegistryOverrides[registry]; !exists {
			imageRegistryOverrides[registry] = []string{}
		}
		imageRegistryOverrides[registry] = append(imageRegistryOverrides[registry], override)
	}

	releaseProvider := &releaseinfo.ProviderWithOpenShiftImageRegistryOverridesDecorator{
		Delegate: &releaseinfo.RegistryMirrorProviderDecorator{
			Delegate: &releaseinfo.StaticProviderDecorator{
				Delegate: &releaseinfo.CachedProvider{
					Inner: &releaseinfo.RegistryClientProvider{},
					Cache: map[string]*releaseinfo.ReleaseImage{},
				},
			},
			RegistryOverrides: nil,
		},
	}
	releaseProvider.SetOpenShiftImageRegistryOverrides(imageRegistryOverrides)

	imageMetaDataProvider := &imageregistry.RegistryClientImageMetadataProvider{}
	imageMetaDataProvider.SetOpenShiftImageRegistryOverrides(imageRegistryOverrides)

	kir := karpenterignition.KarpenterIgnitionReconciler{
		NodeClassGVK:              nodeClassGVK,
		ReleaseProvider:           releaseProvider,
		VersionResolver:           releaseinfo.NewCincinnatiVersionResolver(),
		ImageMetadataProvider:     imageMetaDataProvider,
		HypershiftOperatorImage:   hypershiftOperatorImage,
		ControlPlaneOperatorImage: controlPlaneOperatorImage,
		IgnitionEndpoint:          ignitionEndpoint,
		Namespace:                 namespace,
	}
	if err := kir.SetupWithManager(mgr, managementCluster); err != nil {
		return fmt.Errorf("failed to setup karpenter ignition controller with manager: %w", err)
	}

	// Standalone karpenter-operator metrics exist in the standalone operator, so don't register them in the adapter
	if !standaloneAdapter {
		if err := setupOperatorInfoMetric(managementCluster); err != nil {
			return fmt.Errorf("failed to setup operator info metric: %w", err)
		}
	}

	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("failed to start manager: %w", err)
	}

	return nil
}

func newManagerOptions(scheme *runtime.Scheme, managementKubeconfig *rest.Config, namespace string, standaloneAdapter bool) ctrl.Options {
	leaseDuration := time.Second * 60
	renewDeadline := time.Second * 40
	retryPeriod := time.Second * 15

	// Both operator implementations use the same management-cluster Lease.
	// The adapter runs alongside the standalone operator and must not compete for it.
	return ctrl.Options{
		Scheme:                        scheme,
		LeaderElection:                !standaloneAdapter,
		LeaderElectionResourceLock:    "leases",
		LeaderElectionConfig:          managementKubeconfig,
		LeaderElectionNamespace:       namespace,
		LeaderElectionID:              karpenterutil.KarpenterOperatorLeaderElectionID,
		LeaderElectionReleaseOnCancel: true,
		LeaseDuration:                 &leaseDuration,
		RenewDeadline:                 &renewDeadline,
		RetryPeriod:                   &retryPeriod,
		Client: client.Options{
			Cache: &client.CacheOptions{
				// Reuse the controller's informer for unstructured NodeClass reads.
				Unstructured: true,
			},
		},
	}
}

func kubeconfigFromFile(path string) (*rest.Config, error) {
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: path},
		&clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to construct kubeconfig from path %s: %w", path, err)
	}
	return cfg, nil
}
