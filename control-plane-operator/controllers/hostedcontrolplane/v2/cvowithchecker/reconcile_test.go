package cvowithchecker

import (
	"context"
	"errors"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/common"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/crdcompatibility"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cvo"
	api "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"
	"github.com/openshift/hypershift/support/util/fakeimagemetadataprovider"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/stretchr/testify/require"
)

func TestCoordinator_Reconcile(t *testing.T) {
	t.Run("When the guest release predates 5.1, it should reconcile CVO without contacting the guest", func(t *testing.T) {
		cp := newHandoffTestContext(t)
		cp.UserReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion("5.0.0"))
		handoff := NewComponent(false, cp.Client).(*coordinator)
		handoff.newGuestClient = func(component.ControlPlaneContext) (client.Client, error) {
			return nil, errors.New("unexpected guest connection")
		}
		require.NoError(t, handoff.Reconcile(cp))
		deployment, err := readDeployment(cp, cp.Client, cvo.ComponentName)
		require.NoError(t, err)
		require.NotNil(t, deployment)
		require.False(t, checkerPayloadFilter.Matches(&deployment.Spec.Template.Spec))
		checker, err := readDeployment(cp, cp.Client, crdcompatibility.ComponentName)
		require.NoError(t, err)
		require.Nil(t, checker)
	})

	t.Run("When a fresh cluster activates hosted mode, it should start the checker without a ready CVO", func(t *testing.T) {
		cp := newHandoffTestContext(t)
		createHandoffServingSecret(t, cp)
		guest := fake.NewClientBuilder().Build()
		handoff := &coordinator{apiReader: cp.Client, newGuestClient: func(component.ControlPlaneContext) (client.Client, error) {
			return guest, nil
		}}
		require.NoError(t, handoff.Reconcile(cp))
		deployment, err := readDeployment(cp, cp.Client, cvo.ComponentName)
		require.NoError(t, err)
		require.NotNil(t, deployment)
		require.True(t, checkerPayloadFilter.Matches(&deployment.Spec.Template.Spec))
		require.NotEqual(t, appsv1.RecreateDeploymentStrategyType, deployment.Spec.Strategy.Type)

		checker, err := readDeployment(cp, cp.Client, crdcompatibility.ComponentName)
		require.NoError(t, err)
		require.NotNil(t, checker)
		require.Equal(t, compatibleImage, checkerImage(checker))
		require.Positive(t, ptr.Deref(checker.Spec.Replicas, 0))
		require.True(t, apierrors.IsNotFound(guest.Get(cp, client.ObjectKey{Name: legacyPolicyName}, &admissionv1.ValidatingAdmissionPolicy{})))
	})

	t.Run("When the hosted image is missing on a supported release, it should not start unfiltered CVO", func(t *testing.T) {
		cp := newHandoffTestContext(t)
		cp.ReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion("5.1.0"), testutil.WithImages(map[string]string{}))
		handoff := NewComponent(false, cp.Client)
		require.ErrorContains(t, handoff.Reconcile(cp), "missing the hosted checker image")
		deployment, err := readDeployment(cp, cp.Client, cvo.ComponentName)
		require.NoError(t, err)
		require.Nil(t, deployment)
	})

	t.Run("When discovery cannot reach the guest API, it should not assume the guest has no legacy writers", func(t *testing.T) {
		cp := newHandoffTestContext(t)
		readErr := errors.New("guest API unavailable")
		guest := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return readErr
			},
		}).Build()
		r := &coordinator{apiReader: cp.Client, newGuestClient: func(component.ControlPlaneContext) (client.Client, error) {
			return guest, nil
		}}
		require.ErrorIs(t, r.Reconcile(cp), readErr)
		for _, name := range []string{cvo.ComponentName, crdcompatibility.ComponentName} {
			deployment, err := readDeployment(cp, cp.Client, name)
			require.NoError(t, err)
			require.Nil(t, deployment)
		}
	})

	t.Run("When replacement bootstrap is blocked, it should prepare and fence before stopping legacy workloads", func(t *testing.T) {
		cp := newHandoffTestContext(t)
		cvoKey := client.ObjectKey{Namespace: cp.HCP.Namespace, Name: cvo.ComponentName}
		checkerKey := client.ObjectKey{Namespace: cp.HCP.Namespace, Name: crdcompatibility.ComponentName}
		labels := map[string]string{"app": cvo.ComponentName, "k8s-app": cvo.ComponentName}
		old := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: cvoKey.Namespace, Name: cvoKey.Name, UID: "cvo"},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}},
			},
		}
		require.NoError(t, cp.Client.Create(cp, old))
		operator := client.ObjectKey{Namespace: crdcompatibility.GuestNamespace, Name: legacyOperator}
		operand := client.ObjectKey{Namespace: crdcompatibility.GuestNamespace, Name: legacyOperand}
		guest := fake.NewClientBuilder().WithObjects(
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: operator.Namespace, Name: operator.Name, UID: "operator"}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: operand.Namespace, Name: operand.Name, UID: "operand"}},
		).Build()
		reconcile := func() error {
			// A new wrapper on each pass verifies that progress depends on API
			// state, not on a flag in the running CPO process.
			h := &coordinator{apiReader: cp.Client, newGuestClient: func(component.ControlPlaneContext) (client.Client, error) {
				return guest, nil
			}}
			return h.Reconcile(cp)
		}
		assertLegacyPresent := func() {
			require.NoError(t, guest.Get(cp, operator, &appsv1.Deployment{}))
			require.NoError(t, guest.Get(cp, operand, &appsv1.Deployment{}))
		}
		assertCheckerNotStarted := func() {
			require.True(t, apierrors.IsNotFound(cp.Client.Get(cp, checkerKey, &appsv1.Deployment{})))
		}

		// With external PKI, missing serving material must not trigger a rollout
		// or stop the legacy checker. The guest identity is prepared independently.
		require.ErrorContains(t, reconcile(), servingSecret)
		assertLegacyPresent()
		assertCheckerNotStarted()
		require.NoError(t, cp.Client.Get(cp, cvoKey, old))
		require.False(t, checkerPayloadFilter.Matches(&old.Spec.Template.Spec))
		createHandoffServingSecret(t, cp)

		require.NoError(t, reconcile())
		assertLegacyPresent()
		assertCheckerNotStarted()
		require.NoError(t, cp.Client.Get(cp, checkerKey, &corev1.Service{}))
		require.NoError(t, guest.Get(cp, client.ObjectKey{Namespace: crdcompatibility.GuestNamespace, Name: crdcompatibility.HostedAccount}, &corev1.ServiceAccount{}))
		filtered := &appsv1.Deployment{}
		require.NoError(t, cp.Client.Get(cp, cvoKey, filtered))
		require.Equal(t, appsv1.RecreateDeploymentStrategyType, filtered.Spec.Strategy.Type)
		require.True(t, checkerPayloadFilter.Matches(&filtered.Spec.Template.Spec))

		// Simulate the deployment controller creating a filtered replacement.
		// It stays Pending for the whole test, as it would in blocked bootstrap.
		rs := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: cvoKey.Namespace, Name: "filtered", UID: "filtered", Labels: labels,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(filtered, appsv1.SchemeGroupVersion.WithKind("Deployment"))}},
			Spec: appsv1.ReplicaSetSpec{Replicas: ptr.To[int32](1), Template: filtered.Spec.Template},
		}
		require.NoError(t, cp.Client.Create(cp, rs))
		require.NoError(t, cp.Client.Create(cp, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: cvoKey.Namespace, Name: "filtered", Labels: labels,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}},
			Spec:   filtered.Spec.Template.Spec,
			Status: corev1.PodStatus{Phase: corev1.PodPending},
		}))
		oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: cvoKey.Namespace, Name: "unfiltered", Labels: labels}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		require.NoError(t, cp.Client.Create(cp, oldPod))
		require.NoError(t, reconcile())
		assertLegacyPresent()
		assertCheckerNotStarted()
		policyKey := client.ObjectKey{Name: legacyPolicyName}
		require.True(t, apierrors.IsNotFound(guest.Get(cp, policyKey, &admissionv1.ValidatingAdmissionPolicy{})))

		require.NoError(t, cp.Client.Delete(cp, oldPod))
		require.NoError(t, reconcile())
		assertLegacyPresent()
		assertCheckerNotStarted()
		require.NoError(t, guest.Get(cp, policyKey, &admissionv1.ValidatingAdmissionPolicyBinding{}))

		checker := &appsv1.Deployment{}
		assertStaged := func() {
			require.NoError(t, cp.Client.Get(cp, checkerKey, checker))
			require.Equal(t, ptr.To[int32](0), checker.Spec.Replicas)
			require.Equal(t, compatibleImage, checkerImage(checker))
		}
		require.NoError(t, reconcile())
		assertLegacyPresent()
		assertStaged()

		require.NoError(t, reconcile())
		require.True(t, apierrors.IsNotFound(guest.Get(cp, operator, &appsv1.Deployment{})))
		require.NoError(t, guest.Get(cp, operand, &appsv1.Deployment{}))
		assertStaged()
		require.NoError(t, reconcile())
		require.True(t, apierrors.IsNotFound(guest.Get(cp, operand, &appsv1.Deployment{})))
		assertStaged()

		// The next CPO no longer selects the image. An orphaned ReplicaSet
		// and its Pod must still stop before the staged checker starts.
		cp.ReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion("5.1.0"), testutil.WithImages(map[string]string{}))
		orphan := &appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: crdcompatibility.GuestNamespace, Name: "legacy-checker", Labels: map[string]string{"k8s-app": legacyOperand}, Generation: 2},
			Spec:       appsv1.ReplicaSetSpec{Replicas: ptr.To[int32](1)},
			Status:     appsv1.ReplicaSetStatus{ObservedGeneration: 1},
		}
		require.NoError(t, guest.Create(cp, orphan))
		legacyPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: crdcompatibility.GuestNamespace, Name: "legacy-checker", Labels: map[string]string{"k8s-app": legacyOperand}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		require.NoError(t, guest.Create(cp, legacyPod))
		require.NoError(t, reconcile())
		assertStaged()
		require.NoError(t, guest.Get(cp, client.ObjectKeyFromObject(orphan), orphan))
		require.Equal(t, ptr.To[int32](0), orphan.Spec.Replicas)
		require.NoError(t, reconcile())
		assertStaged()

		orphan.Status.ObservedGeneration = orphan.Generation
		require.NoError(t, guest.Status().Update(cp, orphan))
		require.NoError(t, reconcile())
		assertStaged()
		require.NoError(t, guest.Delete(cp, legacyPod))
		require.NoError(t, reconcile())
		require.NoError(t, cp.Client.Get(cp, checkerKey, checker))
		require.Positive(t, ptr.Deref(checker.Spec.Replicas, 0))
		require.Equal(t, compatibleImage, checkerImage(checker))
	})

	t.Run("When guest RBAC reconciliation fails after takeover, it should still update filtered CVO", func(t *testing.T) {
		cp := newHandoffTestContext(t)
		require.NoError(t, cvo.NewComponent(false, cvo.WorkloadOptions{PayloadFilter: checkerPayloadFilter}).Reconcile(cp))
		hosted := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: cp.HCP.Namespace, Name: crdcompatibility.ComponentName},
			Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)},
		}
		require.NoError(t, cp.Client.Create(cp, hosted))
		guestAPIErr := errors.New("guest API unavailable")
		guest := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return guestAPIErr
			},
		}).Build()
		handoff := &coordinator{apiReader: cp.Client, newGuestClient: func(component.ControlPlaneContext) (client.Client, error) {
			return guest, nil
		}}

		cp.HCP.Spec.UpdateService = "https://updates.example.com"
		require.ErrorIs(t, handoff.Reconcile(cp), guestAPIErr)
		cvoDeployment := &appsv1.Deployment{}
		require.NoError(t, cp.Client.Get(cp, client.ObjectKey{Namespace: cp.HCP.Namespace, Name: cvo.ComponentName}, cvoDeployment))
		require.True(t, checkerPayloadFilter.Matches(&cvoDeployment.Spec.Template.Spec))
		container := podspec.FindContainer(cvo.ComponentName, cvoDeployment.Spec.Template.Spec.Containers)
		require.NotNil(t, container)
		require.Contains(t, container.Args, string(cp.HCP.Spec.UpdateService))
		require.NoError(t, cp.Client.Get(cp, client.ObjectKeyFromObject(hosted), hosted))
		require.Equal(t, ptr.To[int32](2), hosted.Spec.Replicas)
	})

	for _, tt := range []struct {
		name, guestVersion string
		wantBlocked        bool
	}{
		{name: "When the checker image is missing but the payload is supported, it should keep updating filtered CVO", guestVersion: "5.1.0"},
		{name: "When the guest release is below the supported minimum, it should keep the old filtered CVO and checker", guestVersion: "5.0.0", wantBlocked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cp := newHandoffTestContext(t)
			createHandoffServingSecret(t, cp)
			cp.ReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion("5.1.0"), testutil.WithImages(map[string]string{}))
			cp.UserReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion(tt.guestVersion), testutil.WithImages(map[string]string{imageName: compatibleImage}))
			cvoDeployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Namespace: cp.HCP.Namespace, Name: cvo.ComponentName},
				Spec: appsv1.DeploymentSpec{
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": cvo.ComponentName, "k8s-app": cvo.ComponentName}},
					Template: corev1.PodTemplateSpec{Spec: filteredPayloadPodSpec()},
				},
			}
			require.NoError(t, cp.Client.Create(cp, cvoDeployment))
			hosted := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Namespace: cp.HCP.Namespace, Name: crdcompatibility.ComponentName},
				Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: crdcompatibility.ComponentName, Image: compatibleImage}},
				}}},
			}
			require.NoError(t, cp.Client.Create(cp, hosted))
			guest := fake.NewClientBuilder().Build()
			reader := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, _ client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					return cp.Client.Get(ctx, key, obj, opts...)
				},
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					t.Error("normal hosted reconciliation should not list CVO revisions")
					return errors.New("unexpected live list")
				},
			}).Build()
			handoff := &coordinator{apiReader: reader, newGuestClient: func(component.ControlPlaneContext) (client.Client, error) {
				return guest, nil
			}}

			err := handoff.Reconcile(cp)
			updated := &appsv1.Deployment{}
			require.NoError(t, cp.Client.Get(cp, client.ObjectKeyFromObject(cvoDeployment), updated))
			if tt.wantBlocked {
				require.ErrorContains(t, err, "payload filter does not support guest release "+tt.guestVersion)
				require.Equal(t, cvoDeployment.Spec, updated.Spec)
			} else {
				require.NoError(t, err)
				prepare := podspec.FindContainer("prepare-payload", updated.Spec.Template.Spec.InitContainers)
				require.NotNil(t, prepare)
				require.Contains(t, prepare.Args[1], string(checkerPayloadFilter))
			}
			require.True(t, checkerPayloadFilter.Matches(&updated.Spec.Template.Spec))
			require.NoError(t, cp.Client.Get(cp, client.ObjectKeyFromObject(hosted), hosted))
			require.Equal(t, compatibleImage, checkerImage(hosted))
			require.Positive(t, ptr.Deref(hosted.Spec.Replicas, 0))
			require.NoError(t, cp.Client.Get(cp, client.ObjectKeyFromObject(hosted), &corev1.Service{}))
		})
	}
}

func createHandoffServingSecret(t *testing.T, cp component.ControlPlaneContext) {
	t.Helper()
	require.NoError(t, cp.Client.Create(cp, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: cp.HCP.Namespace, Name: servingSecret},
		Data:       map[string][]byte{corev1.TLSCertKey: []byte("certificate"), corev1.TLSPrivateKeyKey: []byte("key")},
	}))
}

func newHandoffTestContext(t *testing.T) component.ControlPlaneContext {
	t.Helper()
	const version = "5.1.0"
	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{Namespace: "hcp", Name: "guest", UID: "hcp", Annotations: map[string]string{hyperv1.DisablePKIReconciliationAnnotation: "true"}},
		Spec:       hyperv1.HostedControlPlaneSpec{ReleaseImage: "quay.io/example/release:5.1"},
	}
	readyComponent := func(name string) *hyperv1.ControlPlaneComponent {
		return &hyperv1.ControlPlaneComponent{
			ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: name},
			Status: hyperv1.ControlPlaneComponentStatus{Version: version, Conditions: []metav1.Condition{
				{Type: string(hyperv1.ControlPlaneComponentAvailable), Status: metav1.ConditionTrue},
				{Type: string(hyperv1.ControlPlaneComponentRolloutComplete), Status: metav1.ConditionTrue},
			}},
		}
	}
	management := fake.NewClientBuilder().WithScheme(api.Scheme).WithStatusSubresource(&hyperv1.ControlPlaneComponent{}).WithObjects(
		readyComponent("kube-apiserver"), readyComponent("openshift-apiserver"), common.PullSecret(hcp.Namespace),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: trustConfigMap}, Data: map[string]string{bundleKey: "trust"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: guestKubeconfigSecret}, Data: map[string][]byte{config.KubeconfigKey: []byte("external kubeconfig")}},
	).Build()
	images := testutil.FakeImageProvider(testutil.WithVersion(version), testutil.WithImages(map[string]string{imageName: compatibleImage}))
	guestImages := testutil.FakeImageProvider(testutil.WithVersion(version), testutil.WithImages(map[string]string{}))
	return component.ControlPlaneContext{
		Context: t.Context(), Client: management, HCP: hcp, ApplyProvider: upsert.NewApplyProvider(false),
		ReleaseImageProvider: images, UserReleaseImageProvider: guestImages,
		ImageMetadataProvider: &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
			Digest: "sha256:1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
		},
	}
}

const (
	compatibleImage       = "registry.example/checker@sha256:hosted"
	servingSecret         = crdcompatibility.ComponentName + "-serving-cert"
	trustConfigMap        = crdcompatibility.ComponentName + "-trust"
	guestKubeconfigSecret = crdcompatibility.ComponentName + "-service-account-kubeconfig"
	bundleKey             = "ca-bundle.crt"
)
