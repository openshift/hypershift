package autoscaler

import (
	"context"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	assets "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	cpofeaturegates "github.com/openshift/hypershift/control-plane-operator/featuregates"
	"github.com/openshift/hypershift/control-plane-operator/hostedclusterconfigoperator/api"
	controlplanecomponent "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/google/go-cmp/cmp"
)

func TestPredicate(t *testing.T) {
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hcp",
			Namespace: "hcp-namespace",
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			InfraID: "test-infra-id",
		},
	}

	testCases := []struct {
		name                 string
		capiKubeconfigSecret client.Object
		hcpAnnotations       map[string]string

		expected bool
	}{
		{
			name:                 "When CAPI kubeconfig secret exists, it should return true",
			capiKubeconfigSecret: manifests.KASServiceCAPIKubeconfigSecret(hcp.Namespace, hcp.Spec.InfraID),
			expected:             true,
		},
		{
			name:     "When CAPI kubeconfig secret does not exist, it should return false",
			expected: false,
		},
		{
			name: "When HCP has DisableMachineManagement annotation, it should return false",
			hcpAnnotations: map[string]string{
				hyperv1.DisableMachineManagement: "true",
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcp.Annotations = tc.hcpAnnotations

			clientBuilder := fake.NewClientBuilder().WithScheme(api.Scheme)
			if tc.capiKubeconfigSecret != nil {
				clientBuilder = clientBuilder.WithObjects(tc.capiKubeconfigSecret)
				hcp.Status.KubeConfig = &hyperv1.KubeconfigSecretRef{
					Name: tc.capiKubeconfigSecret.GetName(),
				}
			}
			client := clientBuilder.Build()

			cpContext := controlplanecomponent.WorkloadContext{
				Context: t.Context(),
				Client:  client,
				HCP:     hcp,
			}

			g := NewGomegaWithT(t)

			result, err := predicate(cpContext)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(result).To(Equal(tc.expected))
		})
	}
}

func TestAdaptDeployment(t *testing.T) {
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hcp",
			Namespace: "hcp-namespace",
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			InfraID: "test-infra-id",
		},
	}

	testCases := []struct {
		name                   string
		hcpAnnotations         map[string]string
		AutoscalerOptions      hyperv1.ClusterAutoscaling
		ExpectedArgs           []string
		expectedKubeClientArgs []string
		expectedReplicas       int32
	}{
		{
			name: "When HCP has DisableClusterAutoscalerAnnotation annotation, it should set replicas to 0",
			hcpAnnotations: map[string]string{
				hyperv1.DisableClusterAutoscalerAnnotation: "true",
			},
			expectedReplicas: 0,
		},
		{
			name: "When autoscaling options are set, it should include optional arguments",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				MaxNodesTotal:        ptr.To[int32](100),
				MaxPodGracePeriod:    ptr.To[int32](300),
				MaxNodeProvisionTime: "20m",
				PodPriorityThreshold: ptr.To[int32](-5),
				Scaling:              hyperv1.ScaleUpAndScaleDown,
				ScaleDown: &hyperv1.ScaleDownConfig{
					DelayAfterAddSeconds: ptr.To[int32](600),
				},
			},
			ExpectedArgs: []string{
				"--max-nodes-total=100",
				"--max-graceful-termination-sec=300",
				"--max-node-provision-time=20m",
				"--expendable-pods-priority-cutoff=-5",
				"--scale-down-delay-after-add=600s",
			},
			expectedReplicas: 1,
		},
		{
			name: "When scale down is disabled, it should include scale-down-enabled=false argument",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				Scaling:   hyperv1.ScaleUpOnly,
				ScaleDown: &hyperv1.ScaleDownConfig{},
			},
			ExpectedArgs: []string{
				"--scale-down-enabled=false",
			},
			expectedReplicas: 1,
		},
		{
			name: "When scale down is enabled with all options, it should include all scale down arguments",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				Scaling: hyperv1.ScaleUpAndScaleDown,
				ScaleDown: &hyperv1.ScaleDownConfig{
					DelayAfterAddSeconds:        ptr.To[int32](300),
					DelayAfterDeleteSeconds:     ptr.To[int32](120),
					DelayAfterFailureSeconds:    ptr.To[int32](180),
					UnneededDurationSeconds:     ptr.To[int32](600),
					UtilizationThresholdPercent: ptr.To[int32](50),
				},
			},
			ExpectedArgs: []string{
				"--scale-down-enabled=true",
				"--scale-down-delay-after-add=300s",
				"--scale-down-delay-after-delete=120s",
				"--scale-down-delay-after-failure=180s",
				"--scale-down-unneeded-time=600s",
				"--scale-down-utilization-threshold=0.50",
			},
			expectedReplicas: 1,
		},
		{
			name: "When expanders are configured, it should include expander arguments",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				Expanders: []hyperv1.ExpanderString{
					hyperv1.LeastWasteExpander,
					hyperv1.PriorityExpander,
					hyperv1.RandomExpander,
				},
			},
			ExpectedArgs: []string{
				"--expander=least-waste,priority,random",
			},
			expectedReplicas: 1,
		},
		{
			name: "When balancing ignored labels are configured, it should include balancing-ignore-label arguments",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				BalancingIgnoredLabels: []string{
					"custom.label/zone",
					"custom.label/instance-type",
				},
			},
			ExpectedArgs: []string{
				"--balancing-ignore-label=custom.label/zone",
				"--balancing-ignore-label=custom.label/instance-type",
			},
			expectedReplicas: 1,
		},
		{
			name: "When MaxFreeDifferenceRatioPercent is set, it should include max-free-difference-ratio argument",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				MaxFreeDifferenceRatioPercent: ptr.To[int32](20),
			},
			ExpectedArgs: []string{
				"--max-free-difference-ratio=0.20",
			},
			expectedReplicas: 1,
		},
		{
			name: "When kubeClientQPS and kubeClientBurst are set, it should override both defaults",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				KubeClientQPS:   ptr.To[int32](20),
				KubeClientBurst: 40,
			},
			expectedKubeClientArgs: []string{
				"--kube-client-qps=20",
				"--kube-client-burst=40",
			},
			expectedReplicas: 1,
		},
		{
			name: "When only kubeClientQPS is set, it should override QPS and retain the default burst",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				KubeClientQPS: ptr.To[int32](20),
			},
			expectedKubeClientArgs: []string{
				"--kube-client-qps=20",
				"--kube-client-burst=300",
			},
			expectedReplicas: 1,
		},
		{
			name: "When only kubeClientBurst is set, it should override burst and retain the default QPS",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				KubeClientBurst: 40,
			},
			expectedKubeClientArgs: []string{
				"--kube-client-qps=200",
				"--kube-client-burst=40",
			},
			expectedReplicas: 1,
		},
		{
			name:              "When kubeClientQPS and kubeClientBurst are omitted, it should use QPS 200 and burst 300",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{},
			expectedReplicas:  1,
		},
		{
			name: "When kubeClientQPS is -1, it should include kube-client-qps=-1 to disable rate limiting",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				KubeClientQPS: ptr.To[int32](-1),
			},
			expectedKubeClientArgs: []string{
				"--kube-client-qps=-1",
				"--kube-client-burst=300",
			},
			expectedReplicas: 1,
		},
		{
			name: "When kubeClientQPS is 0, it should include kube-client-qps=0 as a float",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				KubeClientQPS: ptr.To[int32](0),
			},
			expectedKubeClientArgs: []string{
				"--kube-client-qps=0",
				"--kube-client-burst=300",
			},
			expectedReplicas: 1,
		},
		{
			name: "When kubeClientQPS is 1000, it should include kube-client-qps=1000 as a float",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				KubeClientQPS: ptr.To[int32](1000),
			},
			expectedKubeClientArgs: []string{
				"--kube-client-qps=1000",
				"--kube-client-burst=300",
			},
			expectedReplicas: 1,
		},
		{
			name: "When kubeClientBurst is 1, it should include kube-client-burst=1",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				KubeClientBurst: 1,
			},
			expectedKubeClientArgs: []string{
				"--kube-client-qps=200",
				"--kube-client-burst=1",
			},
			expectedReplicas: 1,
		},
		{
			name: "When kubeClientBurst is 2000, it should include kube-client-burst=2000",
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				KubeClientBurst: 2000,
			},
			expectedKubeClientArgs: []string{
				"--kube-client-qps=200",
				"--kube-client-burst=2000",
			},
			expectedReplicas: 1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hcp.Annotations = tc.hcpAnnotations
			hcp.Spec.Autoscaling = tc.AutoscalerOptions

			cpContext := controlplanecomponent.WorkloadContext{
				Context: t.Context(),
				HCP:     hcp,
			}

			g := NewGomegaWithT(t)

			deployment, err := assets.LoadDeploymentManifest(ComponentName)
			g.Expect(err).ToNot(HaveOccurred())

			err = adaptDeployment(cpContext, deployment)
			g.Expect(err).ToNot(HaveOccurred())

			g.Expect(deployment.Spec.Replicas).To(HaveValue(Equal(tc.expectedReplicas)))

			observedArgs := deployment.Spec.Template.Spec.Containers[0].Args
			if len(tc.ExpectedArgs) > 0 {
				g.Expect(observedArgs).To(ContainElements(tc.ExpectedArgs))
			}
			var kubeClientArgs []string
			for _, arg := range observedArgs {
				if strings.HasPrefix(arg, KubeClientQPSArg.String()+"=") || strings.HasPrefix(arg, KubeClientBurstArg.String()+"=") {
					kubeClientArgs = append(kubeClientArgs, arg)
				}
			}
			expectedKubeClientArgs := tc.expectedKubeClientArgs
			if expectedKubeClientArgs == nil {
				expectedKubeClientArgs = []string{"--kube-client-qps=200", "--kube-client-burst=300"}
			}
			// Each rate-limit flag must appear exactly once after applying overrides.
			g.Expect(kubeClientArgs).To(Equal(expectedKubeClientArgs))
		})
	}

	t.Run("NodeBehaviorFlags", testAdaptDeploymentNodeBehaviorFlags)
	t.Run("ResourceLimits", testAdaptDeploymentResourceLimits)
	t.Run("ScaleUpAndCordon", testAdaptDeploymentScaleUpAndCordon)
	t.Run("LogLevel", testAdaptDeploymentLogLevel)
}

func TestAdaptDeploymentWithClusterAutoscalerImage(t *testing.T) {
	g := NewGomegaWithT(t)

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hcp",
			Namespace: "hcp-namespace",
			Annotations: map[string]string{
				hyperv1.ClusterAutoscalerImage: "quay.io/custom/cluster-autoscaler:v1.28.0",
			},
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			InfraID: "test-infra-id",
		},
	}

	deployment, err := assets.LoadDeploymentManifest(ComponentName)
	g.Expect(err).ToNot(HaveOccurred())

	err = adaptDeployment(controlplanecomponent.WorkloadContext{
		Context: t.Context(),
		HCP:     hcp,
	}, deployment)
	g.Expect(err).ToNot(HaveOccurred())

	g.Expect(deployment.Spec.Template.Spec.Containers[0].Image).To(Equal("quay.io/custom/cluster-autoscaler:v1.28.0"))
}

func TestNewComponent(t *testing.T) {
	testCases := []struct {
		name                   string
		autoscaling            hyperv1.ClusterAutoscaling
		existingKubeClientArgs []string
		expectedKubeClientArgs []string
	}{
		{
			name:                   "When an existing deployment omits kube client limits, it should add defaults and reconcile idempotently",
			expectedKubeClientArgs: []string{"--kube-client-qps=200", "--kube-client-burst=300"},
		},
		{
			name: "When an existing deployment has duplicate kube client limits, it should replace them with single overrides and reconcile idempotently",
			autoscaling: hyperv1.ClusterAutoscaling{
				KubeClientQPS:   ptr.To[int32](20),
				KubeClientBurst: 40,
			},
			existingKubeClientArgs: []string{
				"--kube-client-qps=50", "--kube-client-burst=100",
				"--kube-client-qps=20", "--kube-client-burst=40",
			},
			expectedKubeClientArgs: []string{"--kube-client-qps=20", "--kube-client-burst=40"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcp",
					Namespace: "hcp-namespace",
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					InfraID:      "test-infra-id",
					ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.22.0-x86_64",
					Autoscaling:  tc.autoscaling,
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
					},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					KubeConfig: &hyperv1.KubeconfigSecretRef{Name: "admin-kubeconfig"},
				},
			}
			imageProvider := testutil.FakeImageProvider(testutil.WithVersion("4.22.0"))
			kubeAPIServer := &hyperv1.ControlPlaneComponent{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "kube-apiserver",
					Namespace: hcp.Namespace,
				},
				Status: hyperv1.ControlPlaneComponentStatus{
					Version: imageProvider.Version(),
					Conditions: []metav1.Condition{
						{Type: string(hyperv1.ControlPlaneComponentAvailable), Status: metav1.ConditionTrue},
						{Type: string(hyperv1.ControlPlaneComponentRolloutComplete), Status: metav1.ConditionTrue},
					},
				},
			}
			deployment, err := assets.LoadDeploymentManifest(ComponentName)
			g.Expect(err).ToNot(HaveOccurred())
			deployment.Namespace = hcp.Namespace
			deployment.Spec.Template.Spec.Containers[0].Args = slices.DeleteFunc(deployment.Spec.Template.Spec.Containers[0].Args, func(arg string) bool {
				return strings.HasPrefix(arg, KubeClientQPSArg.String()+"=") || strings.HasPrefix(arg, KubeClientBurstArg.String()+"=")
			})
			deployment.Spec.Template.Spec.Containers[0].Args = append(deployment.Spec.Template.Spec.Containers[0].Args, tc.existingKubeClientArgs...)
			fakeClient := fake.NewClientBuilder().WithScheme(api.Scheme).WithObjects(
				deployment, kubeAPIServer, manifests.KASServiceCAPIKubeconfigSecret(hcp.Namespace, hcp.Spec.InfraID),
			).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					// Match the real client's preservation of a typed object's GVK on Get.
					gvk := obj.GetObjectKind().GroupVersionKind()
					defer obj.GetObjectKind().SetGroupVersionKind(gvk)
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
			cpContext := controlplanecomponent.ControlPlaneContext{
				Context:                  t.Context(),
				Client:                   fakeClient,
				HCP:                      hcp,
				ApplyProvider:            upsert.NewApplyProvider(true),
				ReleaseImageProvider:     imageProvider,
				UserReleaseImageProvider: imageProvider,
			}
			component := NewComponent()
			g.Expect(component.Reconcile(cpContext)).To(Succeed())

			key := client.ObjectKeyFromObject(deployment)
			updated := &appsv1.Deployment{}
			g.Expect(fakeClient.Get(t.Context(), key, updated)).To(Succeed())
			var kubeClientArgs []string
			for _, arg := range updated.Spec.Template.Spec.Containers[0].Args {
				if strings.HasPrefix(arg, KubeClientQPSArg.String()+"=") || strings.HasPrefix(arg, KubeClientBurstArg.String()+"=") {
					kubeClientArgs = append(kubeClientArgs, arg)
				}
			}
			g.Expect(kubeClientArgs).To(Equal(tc.expectedKubeClientArgs))

			g.Expect(component.Reconcile(cpContext)).To(Succeed())
			reconciled := &appsv1.Deployment{}
			g.Expect(fakeClient.Get(t.Context(), key, reconciled)).To(Succeed())
			g.Expect(cmp.Diff(updated, reconciled)).To(BeEmpty())
			g.Expect(cpContext.ApplyProvider.ValidateUpdateEvents(1)).To(Succeed())
		})
	}
}

func testAdaptDeploymentNodeBehaviorFlags(t *testing.T) {
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hcp",
			Namespace: "hcp-namespace",
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			InfraID: "test-infra-id",
		},
	}

	testCases := []struct {
		name              string
		featureSet        configv1.FeatureSet
		AutoscalerOptions hyperv1.ClusterAutoscaling
		ExpectedArgs      []string
		UnexpectedArgs    []string
	}{
		{
			name:       "When the gate is disabled, it should render historical defaults regardless of configured fields",
			featureSet: configv1.Default,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				ScaleDown: &hyperv1.ScaleDownConfig{
					NodesWithLocalStoragePolicy: hyperv1.NodesWithLocalStorageSkip,
					DaemonSetUtilization:        hyperv1.DaemonSetUtilizationExclude,
				},
				ScaleUp: hyperv1.ScaleUpConfig{
					SimilarNodePoolsBalancing: hyperv1.SimilarNodePoolsBalancingDoNotBalance,
				},
			},
			ExpectedArgs: []string{
				"--skip-nodes-with-local-storage=false",
				"--balance-similar-node-groups=true",
			},
			UnexpectedArgs: []string{
				"--skip-nodes-with-local-storage=true",
				"--balance-similar-node-groups=false",
				"--ignore-daemonsets-utilization=true",
				"--ignore-daemonsets-utilization=false",
			},
		},
		{
			name:       "When the gate is enabled and fields are omitted, it should render historical defaults",
			featureSet: configv1.TechPreviewNoUpgrade,
			ExpectedArgs: []string{
				"--skip-nodes-with-local-storage=false",
				"--balance-similar-node-groups=true",
			},
			UnexpectedArgs: []string{
				"--ignore-daemonsets-utilization=true",
				"--ignore-daemonsets-utilization=false",
			},
		},
		{
			name:       "When the gate is enabled and scaleDown is empty, it should render historical defaults",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				Scaling:   hyperv1.ScaleUpAndScaleDown,
				ScaleDown: &hyperv1.ScaleDownConfig{},
				ScaleUp:   hyperv1.ScaleUpConfig{NewPodScaleUpDelaySeconds: ptr.To(int32(30))},
			},
			ExpectedArgs: []string{
				"--skip-nodes-with-local-storage=false",
				"--balance-similar-node-groups=true",
			},
			UnexpectedArgs: []string{
				"--ignore-daemonsets-utilization=true",
				"--ignore-daemonsets-utilization=false",
			},
		},
		{
			name:       "When the gate is enabled with Skip, DoNotBalance and Exclude, it should render all three flags as true/false/true",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				Scaling: hyperv1.ScaleUpAndScaleDown,
				ScaleDown: &hyperv1.ScaleDownConfig{
					NodesWithLocalStoragePolicy: hyperv1.NodesWithLocalStorageSkip,
					DaemonSetUtilization:        hyperv1.DaemonSetUtilizationExclude,
				},
				ScaleUp: hyperv1.ScaleUpConfig{
					SimilarNodePoolsBalancing: hyperv1.SimilarNodePoolsBalancingDoNotBalance,
				},
			},
			ExpectedArgs: []string{
				"--skip-nodes-with-local-storage=true",
				"--balance-similar-node-groups=false",
				"--ignore-daemonsets-utilization=true",
			},
			UnexpectedArgs: []string{
				"--skip-nodes-with-local-storage=false",
				"--balance-similar-node-groups=true",
				"--ignore-daemonsets-utilization=false",
			},
		},
		{
			name:       "When the gate is enabled with Delete, Balance and Include, it should render all three flags as false/true/false",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				Scaling: hyperv1.ScaleUpAndScaleDown,
				ScaleDown: &hyperv1.ScaleDownConfig{
					NodesWithLocalStoragePolicy: hyperv1.NodesWithLocalStorageDelete,
					DaemonSetUtilization:        hyperv1.DaemonSetUtilizationInclude,
				},
				ScaleUp: hyperv1.ScaleUpConfig{
					SimilarNodePoolsBalancing: hyperv1.SimilarNodePoolsBalancingBalance,
				},
			},
			ExpectedArgs: []string{
				"--skip-nodes-with-local-storage=false",
				"--balance-similar-node-groups=true",
				"--ignore-daemonsets-utilization=false",
			},
		},
		{
			name:       "When the gate is enabled and scaling is ScaleUpOnly, it should honor balancing and not render scale-down fields",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				Scaling: hyperv1.ScaleUpOnly,
				ScaleUp: hyperv1.ScaleUpConfig{
					SimilarNodePoolsBalancing: hyperv1.SimilarNodePoolsBalancingDoNotBalance,
				},
			},
			ExpectedArgs: []string{
				"--balance-similar-node-groups=false",
				"--skip-nodes-with-local-storage=false",
				"--scale-down-enabled=false",
			},
			UnexpectedArgs: []string{
				"--ignore-daemonsets-utilization=true",
				"--ignore-daemonsets-utilization=false",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cpofeaturegates.ConfigureFeatureSet(string(tc.featureSet))
			t.Cleanup(func() { cpofeaturegates.ConfigureFeatureSet(string(configv1.Default)) })

			hcp.Spec.Autoscaling = tc.AutoscalerOptions

			cpContext := controlplanecomponent.WorkloadContext{
				Context: t.Context(),
				HCP:     hcp,
			}

			g := NewGomegaWithT(t)

			deployment, err := assets.LoadDeploymentManifest(ComponentName)
			g.Expect(err).ToNot(HaveOccurred())

			err = adaptDeployment(cpContext, deployment)
			g.Expect(err).ToNot(HaveOccurred())

			observedArgs := deployment.Spec.Template.Spec.Containers[0].Args
			g.Expect(observedArgs).To(ContainElements(tc.ExpectedArgs))
			for _, unexpected := range tc.UnexpectedArgs {
				g.Expect(observedArgs).NotTo(ContainElement(unexpected))
			}

			// These two flags must always be rendered exactly once, never duplicated.
			g.Expect(countArgsWithPrefix(observedArgs, "--skip-nodes-with-local-storage=")).To(Equal(1))
			g.Expect(countArgsWithPrefix(observedArgs, "--balance-similar-node-groups=")).To(Equal(1))
			g.Expect(countArgsWithPrefix(observedArgs, "--ignore-daemonsets-utilization=")).To(BeNumerically("<=", 1))
		})
	}
}

func countArgsWithPrefix(args []string, prefix string) int {
	count := 0
	for _, arg := range args {
		if strings.HasPrefix(arg, prefix) {
			count++
		}
	}
	return count
}

func testAdaptDeploymentResourceLimits(t *testing.T) {
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hcp",
			Namespace: "hcp-namespace",
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			InfraID: "test-infra-id",
		},
	}

	testCases := []struct {
		name              string
		featureSet        configv1.FeatureSet
		AutoscalerOptions hyperv1.ClusterAutoscaling
		ExpectedArgs      []string
		UnexpectedArgs    []string
	}{
		{
			name:       "When the gate is disabled, it should not render any resource limit flags even if configured",
			featureSet: configv1.Default,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				ResourceLimits: hyperv1.ResourceLimits{
					Cores:  hyperv1.ResourceRange{Min: ptr.To(int32(0)), Max: int32(128)},
					Memory: hyperv1.ResourceRange{Min: ptr.To(int32(0)), Max: int32(512)},
					GPUs: []hyperv1.GPULimit{
						{Type: "nvidia-tesla-t4", Min: ptr.To(int32(0)), Max: ptr.To(int32(8))},
					},
				},
			},
			UnexpectedArgs: []string{
				"--cores-total=0:128",
				"--memory-total=0:512",
				"--gpu-total=nvidia-tesla-t4:0:8",
			},
		},
		{
			name:       "When the gate is enabled and resourceLimits is omitted, it should not render any resource limit flags",
			featureSet: configv1.TechPreviewNoUpgrade,
			UnexpectedArgs: []string{
				"--cores-total=",
				"--memory-total=",
				"--gpu-total=",
			},
		},
		{
			name:       "When the gate is enabled with cores and memory set, it should render both flags including an explicit zero minimum",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				ResourceLimits: hyperv1.ResourceLimits{
					Cores:  hyperv1.ResourceRange{Min: ptr.To(int32(0)), Max: int32(128)},
					Memory: hyperv1.ResourceRange{Min: ptr.To(int32(16)), Max: int32(512)},
				},
			},
			ExpectedArgs: []string{
				"--cores-total=0:128",
				"--memory-total=16:512",
			},
			UnexpectedArgs: []string{
				"--gpu-total=",
			},
		},
		{
			name:       "When the gate is enabled with multiple GPU types, it should render one flag per type including a zero max",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				ResourceLimits: hyperv1.ResourceLimits{
					GPUs: []hyperv1.GPULimit{
						{Type: "nvidia-tesla-t4", Min: ptr.To(int32(0)), Max: ptr.To(int32(8))},
						{Type: "nvidia-a100", Min: ptr.To(int32(0)), Max: ptr.To(int32(0))},
					},
				},
			},
			ExpectedArgs: []string{
				"--gpu-total=nvidia-tesla-t4:0:8",
				"--gpu-total=nvidia-a100:0:0",
			},
			UnexpectedArgs: []string{
				"--cores-total=",
				"--memory-total=",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cpofeaturegates.ConfigureFeatureSet(string(tc.featureSet))
			t.Cleanup(func() { cpofeaturegates.ConfigureFeatureSet(string(configv1.Default)) })

			hcp.Spec.Autoscaling = tc.AutoscalerOptions

			cpContext := controlplanecomponent.WorkloadContext{
				Context: t.Context(),
				HCP:     hcp,
			}

			g := NewGomegaWithT(t)

			deployment, err := assets.LoadDeploymentManifest(ComponentName)
			g.Expect(err).ToNot(HaveOccurred())

			err = adaptDeployment(cpContext, deployment)
			g.Expect(err).ToNot(HaveOccurred())

			observedArgs := deployment.Spec.Template.Spec.Containers[0].Args
			g.Expect(observedArgs).To(ContainElements(tc.ExpectedArgs))
			for _, unexpected := range tc.UnexpectedArgs {
				for _, arg := range observedArgs {
					g.Expect(arg).NotTo(HavePrefix(unexpected))
				}
			}

			g.Expect(countArgsWithPrefix(observedArgs, "--cores-total=")).To(BeNumerically("<=", 1))
			g.Expect(countArgsWithPrefix(observedArgs, "--memory-total=")).To(BeNumerically("<=", 1))
		})
	}
}

func testAdaptDeploymentScaleUpAndCordon(t *testing.T) {
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hcp",
			Namespace: "hcp-namespace",
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			InfraID: "test-infra-id",
		},
	}

	testCases := []struct {
		name              string
		featureSet        configv1.FeatureSet
		AutoscalerOptions hyperv1.ClusterAutoscaling
		ExpectedArgs      []string
		UnexpectedArgs    []string
	}{
		{
			name:       "When the gate is disabled, cordon and new-pod-scale-up-delay flags are never rendered even if configured",
			featureSet: configv1.Default,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				Scaling: hyperv1.ScaleUpAndScaleDown,
				ScaleDown: &hyperv1.ScaleDownConfig{
					NodeTerminationPolicy: hyperv1.NodeTerminationPolicyCordon,
				},
				ScaleUp: hyperv1.ScaleUpConfig{
					NewPodScaleUpDelaySeconds: ptr.To(int32(30)),
				},
			},
			UnexpectedArgs: []string{
				"--cordon-node-before-terminating=",
				"--new-pod-scale-up-delay=",
			},
		},
		{
			name:       "When the gate is enabled and fields are omitted, no cordon or delay flag is rendered",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				Scaling:   hyperv1.ScaleUpAndScaleDown,
				ScaleDown: &hyperv1.ScaleDownConfig{},
			},
			UnexpectedArgs: []string{
				"--cordon-node-before-terminating=",
				"--new-pod-scale-up-delay=",
			},
		},
		{
			name:       "When the gate is enabled and scaleDown is nil entirely, no cordon flag is rendered",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				Scaling: hyperv1.ScaleUpAndScaleDown,
			},
			UnexpectedArgs: []string{
				"--cordon-node-before-terminating=",
				"--scale-down-enabled=",
				"--new-pod-scale-up-delay=",
			},
		},
		{
			name:       "When the gate is enabled with nodeTerminationPolicy Cordon, it renders true",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				Scaling: hyperv1.ScaleUpAndScaleDown,
				ScaleDown: &hyperv1.ScaleDownConfig{
					NodeTerminationPolicy: hyperv1.NodeTerminationPolicyCordon,
				},
			},
			ExpectedArgs: []string{
				"--cordon-node-before-terminating=true",
			},
			UnexpectedArgs: []string{
				"--cordon-node-before-terminating=false",
			},
		},
		{
			name:       "When the gate is enabled with nodeTerminationPolicy DoNotCordon, it renders false",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				Scaling: hyperv1.ScaleUpAndScaleDown,
				ScaleDown: &hyperv1.ScaleDownConfig{
					NodeTerminationPolicy: hyperv1.NodeTerminationPolicyDoNotCordon,
				},
			},
			ExpectedArgs: []string{
				"--cordon-node-before-terminating=false",
			},
			UnexpectedArgs: []string{
				"--cordon-node-before-terminating=true",
			},
		},
		{
			name:       "When the gate is enabled with newPodScaleUpDelaySeconds set to zero, it renders 0s",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				ScaleUp: hyperv1.ScaleUpConfig{
					NewPodScaleUpDelaySeconds: ptr.To(int32(0)),
				},
			},
			ExpectedArgs: []string{
				"--new-pod-scale-up-delay=0s",
			},
		},
		{
			name:       "When the gate is enabled with the maximum newPodScaleUpDelaySeconds, it renders 3600s",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				ScaleUp: hyperv1.ScaleUpConfig{
					NewPodScaleUpDelaySeconds: ptr.To(int32(3600)),
				},
			},
			ExpectedArgs: []string{
				"--new-pod-scale-up-delay=3600s",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cpofeaturegates.ConfigureFeatureSet(string(tc.featureSet))
			t.Cleanup(func() { cpofeaturegates.ConfigureFeatureSet(string(configv1.Default)) })

			hcp.Spec.Autoscaling = tc.AutoscalerOptions

			cpContext := controlplanecomponent.WorkloadContext{
				Context: t.Context(),
				HCP:     hcp,
			}

			g := NewGomegaWithT(t)

			deployment, err := assets.LoadDeploymentManifest(ComponentName)
			g.Expect(err).ToNot(HaveOccurred())

			err = adaptDeployment(cpContext, deployment)
			g.Expect(err).ToNot(HaveOccurred())

			observedArgs := deployment.Spec.Template.Spec.Containers[0].Args
			g.Expect(observedArgs).To(ContainElements(tc.ExpectedArgs))
			for _, unexpected := range tc.UnexpectedArgs {
				for _, arg := range observedArgs {
					g.Expect(arg).NotTo(HavePrefix(unexpected))
				}
			}

			g.Expect(countArgsWithPrefix(observedArgs, "--cordon-node-before-terminating=")).To(BeNumerically("<=", 1))
			g.Expect(countArgsWithPrefix(observedArgs, "--new-pod-scale-up-delay=")).To(BeNumerically("<=", 1))
		})
	}
}

func testAdaptDeploymentLogLevel(t *testing.T) {
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hcp",
			Namespace: "hcp-namespace",
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			InfraID: "test-infra-id",
		},
	}

	testCases := []struct {
		name              string
		featureSet        configv1.FeatureSet
		AutoscalerOptions hyperv1.ClusterAutoscaling
		ExpectedArg       string
	}{
		{
			name:        "When the gate is disabled and logLevel is omitted, it defaults to 4",
			featureSet:  configv1.Default,
			ExpectedArg: "--v=4",
		},
		{
			name:       "When the gate is disabled but logLevel is set, it is ignored and defaults to 4",
			featureSet: configv1.Default,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				LogLevel: hyperv1.TraceAll,
			},
			ExpectedArg: "--v=4",
		},
		{
			name:        "When the gate is enabled and logLevel is omitted, it defaults to 4",
			featureSet:  configv1.TechPreviewNoUpgrade,
			ExpectedArg: "--v=4",
		},
		{
			name:       "When the gate is enabled and logLevel is Normal, it renders 2",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				LogLevel: hyperv1.Normal,
			},
			ExpectedArg: "--v=2",
		},
		{
			name:       "When the gate is enabled and logLevel is Debug, it renders 4",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				LogLevel: hyperv1.Debug,
			},
			ExpectedArg: "--v=4",
		},
		{
			name:       "When the gate is enabled and logLevel is Trace, it renders 6",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				LogLevel: hyperv1.Trace,
			},
			ExpectedArg: "--v=6",
		},
		{
			name:       "When the gate is enabled and logLevel is TraceAll, it renders 8",
			featureSet: configv1.TechPreviewNoUpgrade,
			AutoscalerOptions: hyperv1.ClusterAutoscaling{
				LogLevel: hyperv1.TraceAll,
			},
			ExpectedArg: "--v=8",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cpofeaturegates.ConfigureFeatureSet(string(tc.featureSet))
			t.Cleanup(func() { cpofeaturegates.ConfigureFeatureSet(string(configv1.Default)) })

			hcp.Spec.Autoscaling = tc.AutoscalerOptions

			cpContext := controlplanecomponent.WorkloadContext{
				Context: t.Context(),
				HCP:     hcp,
			}

			g := NewGomegaWithT(t)

			deployment, err := assets.LoadDeploymentManifest(ComponentName)
			g.Expect(err).ToNot(HaveOccurred())

			err = adaptDeployment(cpContext, deployment)
			g.Expect(err).ToNot(HaveOccurred())

			observedArgs := deployment.Spec.Template.Spec.Containers[0].Args
			g.Expect(observedArgs).To(ContainElement(tc.ExpectedArg))
			g.Expect(countArgsWithPrefix(observedArgs, "--v=")).To(Equal(1))
		})
	}
}
