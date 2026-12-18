package crdcompatibility

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/common"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/cvo"
	api "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"
	"github.com/openshift/hypershift/support/util/fakeimagemetadataprovider"

	configv1 "github.com/openshift/api/config/v1"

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

func TestCvoHandoff_Reconcile(t *testing.T) {
	t.Run("When replacement bootstrap is blocked, it should prepare and fence before stopping legacy workloads", func(t *testing.T) {
		cp := newHandoffTestContext(t)
		cvoKey := client.ObjectKey{Namespace: cp.HCP.Namespace, Name: cvo.ComponentName}
		checkerKey := client.ObjectKey{Namespace: cp.HCP.Namespace, Name: ComponentName}
		labels := map[string]string{"app": cvo.ComponentName, "k8s-app": cvo.ComponentName}
		old := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: cvoKey.Namespace, Name: cvoKey.Name, UID: "cvo"},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}},
			},
		}
		require.NoError(t, cp.Client.Create(cp, old))
		operator := client.ObjectKey{Namespace: guestNamespace, Name: legacyOperator}
		operand := client.ObjectKey{Namespace: guestNamespace, Name: legacyOperand}
		guest := fake.NewClientBuilder().WithObjects(
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: operator.Namespace, Name: operator.Name, UID: "operator"}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: operand.Namespace, Name: operand.Name, UID: "operand"}},
		).Build()
		reconcile := func() error {
			// A new wrapper on each pass verifies that progress depends on API
			// state, not on a flag in the running CPO process.
			h := &cvoHandoff{apiReader: cp.Client, newGuestClient: func(component.ControlPlaneContext) (client.Client, error) {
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
		require.False(t, hasCheckerPayloadFilter(&old.Spec.Template.Spec))
		createHandoffServingSecret(t, cp)

		require.NoError(t, reconcile())
		assertLegacyPresent()
		assertCheckerNotStarted()
		require.NoError(t, cp.Client.Get(cp, checkerKey, &corev1.Service{}))
		require.NoError(t, guest.Get(cp, client.ObjectKey{Namespace: guestNamespace, Name: hostedAccount}, &corev1.ServiceAccount{}))
		filtered := &appsv1.Deployment{}
		require.NoError(t, cp.Client.Get(cp, cvoKey, filtered))
		require.Equal(t, appsv1.RecreateDeploymentStrategyType, filtered.Spec.Strategy.Type)
		require.True(t, hasCheckerPayloadFilter(&filtered.Spec.Template.Spec))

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

		// The next CPO no longer selects the image. A remaining legacy Pod
		// must still block scale-up, even though both Deployments are gone.
		cp.ReleaseImageProvider = testutil.FakeImageProvider(testutil.WithVersion("5.1.0"), testutil.WithImages(map[string]string{}))
		legacyPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: guestNamespace, Name: "legacy-checker", Labels: map[string]string{"k8s-app": legacyOperand}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
		require.NoError(t, guest.Create(cp, legacyPod))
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
			ObjectMeta: metav1.ObjectMeta{Namespace: cp.HCP.Namespace, Name: ComponentName},
			Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](2)},
		}
		require.NoError(t, cp.Client.Create(cp, hosted))
		guestAPIErr := errors.New("guest API unavailable")
		guest := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return guestAPIErr
			},
		}).Build()
		handoff := &cvoHandoff{apiReader: cp.Client, newGuestClient: func(component.ControlPlaneContext) (client.Client, error) {
			return guest, nil
		}}

		cp.HCP.Spec.UpdateService = "https://updates.example.com"
		require.ErrorIs(t, handoff.Reconcile(cp), guestAPIErr)
		cvoDeployment := &appsv1.Deployment{}
		require.NoError(t, cp.Client.Get(cp, client.ObjectKey{Namespace: cp.HCP.Namespace, Name: cvo.ComponentName}, cvoDeployment))
		require.True(t, hasCheckerPayloadFilter(&cvoDeployment.Spec.Template.Spec))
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
				ObjectMeta: metav1.ObjectMeta{Namespace: cp.HCP.Namespace, Name: ComponentName},
				Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: ComponentName, Image: compatibleImage}},
				}}},
			}
			require.NoError(t, cp.Client.Create(cp, hosted))
			guest := fake.NewClientBuilder().Build()
			handoff := &cvoHandoff{apiReader: cp.Client, newGuestClient: func(component.ControlPlaneContext) (client.Client, error) {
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
				require.Contains(t, prepare.Args[1], checkerPayloadFilter)
			}
			require.True(t, hasCheckerPayloadFilter(&updated.Spec.Template.Spec))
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
	featureGates, err := json.Marshal(&configv1.FeatureGate{
		TypeMeta: metav1.TypeMeta{APIVersion: "config.openshift.io/v1", Kind: "FeatureGate"},
		Status: configv1.FeatureGateStatus{FeatureGates: []configv1.FeatureGateDetails{{
			Version: version, Enabled: []configv1.FeatureGateAttributes{{Name: featureGate}},
		}}},
	})
	require.NoError(t, err)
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
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: config.FeatureGateConfigMapName}, Data: map[string]string{config.FeatureGateConfigKey: string(featureGates)}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: trustConfigMap}, Data: map[string]string{bundleKey: "trust"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: guestKubeconfigSecret}, Data: map[string][]byte{config.KubeconfigKey: []byte("external kubeconfig")}},
	).Build()
	images := testutil.FakeImageProvider(testutil.WithVersion(version), testutil.WithImages(map[string]string{imageName: compatibleImage}))
	return component.ControlPlaneContext{
		Context: t.Context(), Client: management, HCP: hcp, ApplyProvider: upsert.NewApplyProvider(false),
		ReleaseImageProvider: images, UserReleaseImageProvider: images,
		ImageMetadataProvider: &fakeimagemetadataprovider.FakeRegistryClientImageMetadataProvider{
			Digest: "sha256:1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef",
		},
	}
}
