package consoleoperator

import (
	"os"
	"slices"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/featuregates"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The component predicate reads the process-wide ConsolePlacement feature
// gate, so enable it for the whole package like the operator does at
// startup when running the TechPreviewNoUpgrade feature set. Gate-off
// behavior is covered by TestEvaluateConsolePlacement.
func TestMain(m *testing.M) {
	featuregates.ConfigureFeatureSet(string(configv1.TechPreviewNoUpgrade))
	os.Exit(m.Run())
}

func TestIsConsoleComponentEnabled(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		hcp            *hyperv1.HostedControlPlane
		userVersion    string
		imageOverrides sets.Set[string]
		expected       bool
	}{
		{
			name: "When console placement is not requested, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"},
				},
			},
			userVersion: "5.1.0-ec.3",
			expected:    false,
		},
		{
			name: "When the platform is not GCP, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform},
					Console:  hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
				},
			},
			userVersion: "5.1.0-ec.3",
			expected:    false,
		},
		{
			name: "When the capability is disabled, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform:     hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Capabilities: &hyperv1.Capabilities{Disabled: []hyperv1.OptionalCapability{hyperv1.ConsoleCapability}},
					Console:      hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
				},
			},
			userVersion: "5.1.0-ec.3",
			expected:    false,
		},
		{
			name: "When the user release is below the version floor, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
				},
			},
			userVersion: "4.21.0",
			expected:    false,
		},
		{
			name: "When the user release is a 5.0.x payload, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
				},
			},
			userVersion: "5.0.3",
			expected:    false,
		},
		{
			name: "When the console image is overridden on a 5.0.x payload, it should return true",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
				},
			},
			userVersion:    "5.0.3",
			imageOverrides: sets.New("console"),
			expected:       true,
		},
		{
			name: "When only a different image is overridden on a 5.0.x payload, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane, Hostname: "console.example.com"},
				},
			},
			userVersion:    "5.0.3",
			imageOverrides: sets.New("cli-artifacts"),
			expected:       false,
		},
		{
			name: "When the API endpoint hostname cannot be mapped, it should return false without an error",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					// Console placement is requested without an explicit
					// hostname, so the console hostname must be derived from
					// the endpoint.
					Console: hyperv1.ConsoleConfig{ServingCertSecretName: "my-console-cert"},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "k8s-123.elb.amazonaws.com"},
				},
			},
			userVersion: "5.1.0-ec.3",
			expected:    false,
		},
		{
			name: "When the console hostname cannot be derived yet, it should return false",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane},
				},
			},
			userVersion: "5.1.0-ec.3",
			expected:    false,
		},
		{
			name: "When the console placement resolves, it should return true",
			hcp: &hyperv1.HostedControlPlane{
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
					Console:  hyperv1.ConsoleConfig{Placement: hyperv1.ConsolePlacementControlPlane},
				},
				Status: hyperv1.HostedControlPlaneStatus{
					ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com"},
				},
			},
			userVersion: "5.1.0-ec.3",
			expected:    true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := NewWithT(t)

			cpContext := component.WorkloadContext{
				Context:                  t.Context(),
				Client:                   fake.NewClientBuilder().WithScheme(api.Scheme).Build(),
				HCP:                      tc.hcp,
				UserReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion(tc.userVersion)),
				ImageOverrides:           tc.imageOverrides,
			}

			result, err := isConsoleComponentEnabled(cpContext)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(result).To(Equal(tc.expected))
		})
	}
}

//nolint:hypershiftlinter // testfuncstructure: one behavioral test for the three ComponentOptions methods, following the nto component pattern
func TestConsoleOperatorOptions(t *testing.T) {
	t.Parallel()

	g := NewWithT(t)

	operator := &consoleOperator{}

	// The operator's deployment-side client and the rewrite-config init
	// container use the pod's service account token against the management
	// cluster kube-apiserver, so the token must be automounted.
	g.Expect(operator.IsRequestServing()).To(BeFalse())
	g.Expect(operator.MultiZoneSpread()).To(BeFalse())
	g.Expect(operator.NeedsManagementKASAccess()).To(BeTrue())
}

// newServingCertTestContext builds a ControlPlaneContext whose console-operator
// component is enabled: the ConsolePlacement feature gate is on for the whole
// package (TestMain), the control plane runs on GCP, placement is requested
// and the console hostname resolves.
func newServingCertTestContext(t *testing.T, console hyperv1.ConsoleConfig, objects ...client.Object) component.ControlPlaneContext {
	t.Helper()

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters-example", UID: "hcp-uid"},
		Spec: hyperv1.HostedControlPlaneSpec{
			Platform:  hyperv1.PlatformSpec{Type: hyperv1.GCPPlatform},
			Console:   console,
			IssuerURL: "https://issuer.example.com",
		},
		Status: hyperv1.HostedControlPlaneStatus{
			ControlPlaneEndpoint: hyperv1.APIEndpoint{Host: "api.example.com", Port: 6443},
		},
	}

	// The component depends on the kube-apiserver and openshift-apiserver
	// components; satisfy both so the manifests reconcile.
	fakeDependency := func(name string) client.Object {
		return &hyperv1.ControlPlaneComponent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: hcp.Namespace},
			Status: hyperv1.ControlPlaneComponentStatus{
				Version: testutil.FakeImageProvider().Version(),
				Conditions: []metav1.Condition{
					{Type: string(hyperv1.ControlPlaneComponentAvailable), Status: metav1.ConditionTrue},
					{Type: string(hyperv1.ControlPlaneComponentRolloutComplete), Status: metav1.ConditionTrue},
				},
			},
		}
	}

	objects = append(objects, fakeDependency("kube-apiserver"), fakeDependency("openshift-apiserver"))

	return component.ControlPlaneContext{
		Context:                  t.Context(),
		Client:                   fake.NewClientBuilder().WithScheme(api.Scheme).WithStatusSubresource(&hyperv1.ControlPlaneComponent{}).WithObjects(objects...).Build(),
		ApplyProvider:            upsert.NewApplyProvider(false),
		HCP:                      hcp,
		ReleaseImageProvider:     testutil.FakeImageProvider(),
		UserReleaseImageProvider: testutil.FakeImageProvider(testutil.WithVersion("5.1.0-ec.3")),
		SkipCertificateSigning:   true,
	}
}

func TestAdaptRole(t *testing.T) {
	t.Parallel()

	servingCertSecretsRule := func(role *rbacv1.Role) *rbacv1.PolicyRule {
		for i, rule := range role.Rules {
			if len(rule.Resources) == 1 && rule.Resources[0] == "secrets" &&
				slices.Contains(rule.Verbs, "get") && slices.Contains(rule.Verbs, "delete") {
				return &role.Rules[i]
			}
		}
		t.Fatal("the Role has no serving-cert secrets rule")
		return nil
	}

	t.Run("When the certificate secrets resolve to the fallbacks, it should scope the serving-cert rule to them", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := newServingCertTestContext(t, hyperv1.ConsoleConfig{
			Placement: hyperv1.ConsolePlacementControlPlane,
			Hostname:  "console.example.com",
		})
		g.Expect(NewComponent().Reconcile(cpContext)).To(Succeed())

		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: ComponentName, Namespace: "clusters-example"}}
		g.Expect(cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(role), role)).To(Succeed())
		g.Expect(servingCertSecretsRule(role).ResourceNames).To(ConsistOf(ConsoleServingCertSecretName, DownloadsServingCertSecretName))
		g.Expect(servingCertSecretsRule(role).Verbs).To(ConsistOf("get", "update", "patch", "delete"))
	})

	t.Run("When the user provides certificate secrets, it should scope the serving-cert rule to those names", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		cpContext := newServingCertTestContext(t, hyperv1.ConsoleConfig{
			Placement:               hyperv1.ConsolePlacementControlPlane,
			Hostname:                "console.example.com",
			ServingCertSecretName:   "user-console-cert",
			DownloadsCertSecretName: "user-downloads-cert",
		})
		g.Expect(NewComponent().Reconcile(cpContext)).To(Succeed())

		role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: ComponentName, Namespace: "clusters-example"}}
		g.Expect(cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(role), role)).To(Succeed())
		g.Expect(servingCertSecretsRule(role).ResourceNames).To(ConsistOf("user-console-cert", "user-downloads-cert"))
	})
}

//nolint:hypershiftlinter // testfuncstructure: one behavioral lifecycle test over the whole component (NewComponent)
func TestConsoleServingCertSecretLifecycle(t *testing.T) {
	t.Run("When a user secret is named exactly like the fallback, it should not be deleted", func(t *testing.T) {
		g := NewWithT(t)

		// The user resolves their own serving certificate to a secret that
		// happens to carry the fallback's name. Give it the HCP owner
		// reference too (a user managing the secret in the HCP namespace
		// commonly does): without the ownership check the predicate-false
		// cleanup path would delete it on every reconcile.
		userSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      ConsoleServingCertSecretName,
				Namespace: "clusters-example",
				OwnerReferences: []metav1.OwnerReference{
					*config.OwnerRefFrom(&hyperv1.HostedControlPlane{
						ObjectMeta: metav1.ObjectMeta{Name: "example", UID: "hcp-uid"},
					}).Reference,
				},
			},
			Type: corev1.SecretTypeTLS,
			Data: map[string][]byte{corev1.TLSCertKey: []byte("user certificate")},
		}

		cpContext := newServingCertTestContext(t, hyperv1.ConsoleConfig{
			Placement:             hyperv1.ConsolePlacementControlPlane,
			Hostname:              "console.example.com",
			ServingCertSecretName: ConsoleServingCertSecretName,
		}, userSecret)

		console := NewComponent()
		g.Expect(console.Reconcile(cpContext)).To(Succeed())

		// The user's secret must survive the reconcile untouched.
		got := &corev1.Secret{}
		g.Expect(cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(userSecret), got)).To(Succeed())
		g.Expect(got.Data[corev1.TLSCertKey]).To(Equal([]byte("user certificate")))

		// The resolved name still propagates to the operator unchanged.
		deployment := &appsv1.Deployment{}
		g.Expect(cpContext.Client.Get(cpContext, client.ObjectKey{Name: ComponentName, Namespace: "clusters-example"}, deployment)).To(Succeed())
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--serving-cert-secret=" + ConsoleServingCertSecretName))
	})

	t.Run("When the fallback is superseded by a user secret with a different name, it should be cleaned up", func(t *testing.T) {
		g := NewWithT(t)

		// First reconcile with no user-provided secret: the component creates
		// and owns the fallback secret.
		cpContext := newServingCertTestContext(t, hyperv1.ConsoleConfig{
			Placement: hyperv1.ConsolePlacementControlPlane,
			Hostname:  "console.example.com",
		})

		console := NewComponent()
		g.Expect(console.Reconcile(cpContext)).To(Succeed())

		fallbackKey := client.ObjectKey{Name: ConsoleServingCertSecretName, Namespace: "clusters-example"}
		fallback := &corev1.Secret{}
		g.Expect(cpContext.Client.Get(cpContext, fallbackKey, fallback)).To(Succeed())
		// The apply machinery must have stamped the secret it owns.
		g.Expect(fallback.Annotations).To(HaveKey("hypershift.openshift.io/desired-state-hash"))

		// The user then brings their own certificate under a different name.
		cpContext.HCP.Spec.Console.ServingCertSecretName = "user-console-cert"
		g.Expect(console.Reconcile(cpContext)).To(Succeed())

		// The fallback is cleaned up, and only the user's secret remains.
		err := cpContext.Client.Get(cpContext, fallbackKey, fallback)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

		deployment := &appsv1.Deployment{}
		g.Expect(cpContext.Client.Get(cpContext, client.ObjectKey{Name: ComponentName, Namespace: "clusters-example"}, deployment)).To(Succeed())
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--serving-cert-secret=user-console-cert"))
	})
}

//nolint:hypershiftlinter // testfuncstructure: one behavioral lifecycle test over the whole component (NewComponent), mirroring TestConsoleServingCertSecretLifecycle
func TestDownloadsServingCertSecretLifecycle(t *testing.T) {
	t.Run("When both fallbacks resolve, they should be distinct secrets", func(t *testing.T) {
		g := NewWithT(t)

		cpContext := newServingCertTestContext(t, hyperv1.ConsoleConfig{
			Placement: hyperv1.ConsolePlacementControlPlane,
			Hostname:  "console.example.com",
		})

		console := NewComponent()
		g.Expect(console.Reconcile(cpContext)).To(Succeed())

		// Both component-managed secrets exist...
		consoleFallback := &corev1.Secret{}
		g.Expect(cpContext.Client.Get(cpContext, client.ObjectKey{Name: ConsoleServingCertSecretName, Namespace: "clusters-example"}, consoleFallback)).To(Succeed())
		downloadsFallback := &corev1.Secret{}
		g.Expect(cpContext.Client.Get(cpContext, client.ObjectKey{Name: DownloadsServingCertSecretName, Namespace: "clusters-example"}, downloadsFallback)).To(Succeed())

		// ...under distinct names: the two hostnames share the router LB IP,
		// so a single certificate valid for both origins would let browsers
		// coalesce the console and downloads HTTP/2 connections.
		g.Expect(consoleFallback.Name).ToNot(Equal(downloadsFallback.Name))

		// The operator receives both resolved names.
		deployment := &appsv1.Deployment{}
		g.Expect(cpContext.Client.Get(cpContext, client.ObjectKey{Name: ComponentName, Namespace: "clusters-example"}, deployment)).To(Succeed())
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--serving-cert-secret=" + ConsoleServingCertSecretName))
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--downloads-serving-cert-secret=" + DownloadsServingCertSecretName))
	})

	t.Run("When a user secret is named exactly like the downloads fallback, it should not be deleted", func(t *testing.T) {
		g := NewWithT(t)

		// The user resolves their own downloads certificate to a secret that
		// happens to carry the fallback's name, with the HCP owner reference
		// too: without the ownership check the predicate-false cleanup path
		// would delete it on every reconcile.
		userSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      DownloadsServingCertSecretName,
				Namespace: "clusters-example",
				OwnerReferences: []metav1.OwnerReference{
					*config.OwnerRefFrom(&hyperv1.HostedControlPlane{
						ObjectMeta: metav1.ObjectMeta{Name: "example", UID: "hcp-uid"},
					}).Reference,
				},
			},
			Type: corev1.SecretTypeTLS,
			Data: map[string][]byte{corev1.TLSCertKey: []byte("user certificate")},
		}

		cpContext := newServingCertTestContext(t, hyperv1.ConsoleConfig{
			Placement:               hyperv1.ConsolePlacementControlPlane,
			Hostname:                "console.example.com",
			DownloadsCertSecretName: DownloadsServingCertSecretName,
		}, userSecret)

		console := NewComponent()
		g.Expect(console.Reconcile(cpContext)).To(Succeed())

		// The user's secret must survive the reconcile untouched.
		got := &corev1.Secret{}
		g.Expect(cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(userSecret), got)).To(Succeed())
		g.Expect(got.Data[corev1.TLSCertKey]).To(Equal([]byte("user certificate")))

		// The resolved name still propagates to the operator unchanged.
		deployment := &appsv1.Deployment{}
		g.Expect(cpContext.Client.Get(cpContext, client.ObjectKey{Name: ComponentName, Namespace: "clusters-example"}, deployment)).To(Succeed())
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--downloads-serving-cert-secret=" + DownloadsServingCertSecretName))
	})

	t.Run("When the fallback is superseded by a user secret with a different name, it should be cleaned up", func(t *testing.T) {
		g := NewWithT(t)

		// First reconcile with no user-provided secret: the component creates
		// and owns the fallback secret.
		cpContext := newServingCertTestContext(t, hyperv1.ConsoleConfig{
			Placement: hyperv1.ConsolePlacementControlPlane,
			Hostname:  "console.example.com",
		})

		console := NewComponent()
		g.Expect(console.Reconcile(cpContext)).To(Succeed())

		fallbackKey := client.ObjectKey{Name: DownloadsServingCertSecretName, Namespace: "clusters-example"}
		fallback := &corev1.Secret{}
		g.Expect(cpContext.Client.Get(cpContext, fallbackKey, fallback)).To(Succeed())
		// The apply machinery must have stamped the secret it owns.
		g.Expect(fallback.Annotations).To(HaveKey("hypershift.openshift.io/desired-state-hash"))

		// The user then brings their own certificate under a different name.
		cpContext.HCP.Spec.Console.DownloadsCertSecretName = "user-downloads-cert"
		g.Expect(console.Reconcile(cpContext)).To(Succeed())

		// The fallback is cleaned up, and the operator receives the user's name.
		err := cpContext.Client.Get(cpContext, fallbackKey, fallback)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

		deployment := &appsv1.Deployment{}
		g.Expect(cpContext.Client.Get(cpContext, client.ObjectKey{Name: ComponentName, Namespace: "clusters-example"}, deployment)).To(Succeed())
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--downloads-serving-cert-secret=user-downloads-cert"))
	})
}
