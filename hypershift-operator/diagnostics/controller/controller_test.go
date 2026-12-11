package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/diagnostics"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/pullsecret"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/utils/ptr"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func controllerScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	g := NewWithT(t)
	g.Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
	g.Expect(hyperv1.AddToScheme(scheme)).To(Succeed())
	return scheme
}

func enrolledHCP() *hyperv1.HostedControlPlane {
	return &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "clusters-test", Name: "test", UID: types.UID("hcp-uid"),
			Annotations: map[string]string{diagnostics.EnrollmentAnnotation: "true"},
		},
		Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: hyperv1.AWSPlatform}},
	}
}

func TestEnrolled(t *testing.T) {
	for _, tc := range []struct {
		name     string
		platform hyperv1.PlatformType
		annotate bool
		want     bool
	}{
		{name: "When the platform is AWS and the enrollment annotation is set, it should be enrolled", platform: hyperv1.AWSPlatform, annotate: true, want: true},
		{name: "When the platform is AWS but the annotation is absent, it should not be enrolled", platform: hyperv1.AWSPlatform},
		{name: "When the annotation is set but the platform is not AWS, it should not be enrolled", platform: hyperv1.AzurePlatform, annotate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hcp := &hyperv1.HostedControlPlane{Spec: hyperv1.HostedControlPlaneSpec{Platform: hyperv1.PlatformSpec{Type: tc.platform}}}
			if tc.annotate {
				hcp.Annotations = map[string]string{diagnostics.EnrollmentAnnotation: "true"}
			}
			NewWithT(t).Expect(enrolled(hcp)).To(Equal(tc.want))
		})
	}
}

func TestEnableReport(t *testing.T) {
	t.Run("When no report exists, it should create an enabled managed report owned by the hosted control plane", func(t *testing.T) {
		g := NewWithT(t)
		hcp := enrolledHCP()
		scheme := controllerScheme(t)
		fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp).Build()
		r := &reconciler{mc: fc, scheme: scheme, image: "observer:latest"}

		g.Expect(r.enableReport(t.Context(), hcp)).To(Succeed())

		report := &hyperv1.DataPlaneDiagnosticsReport{}
		g.Expect(fc.Get(t.Context(), client.ObjectKey{Namespace: hcp.Namespace, Name: hyperv1.DataPlaneDiagnosticsReportName}, report)).To(Succeed())
		g.Expect(report.Labels).To(HaveKeyWithValue(managedReportLabel, "true"))
		g.Expect(report.Spec.ObservationPolicy).To(Equal(hyperv1.DataPlaneDiagnosticsReportObservationPolicyEnabled))
		g.Expect(metav1.IsControlledBy(report, hcp)).To(BeTrue())
	})

	t.Run("When an unmanaged proof of concept report exists, it should refuse to adopt it", func(t *testing.T) {
		g := NewWithT(t)
		hcp := enrolledHCP()
		// A report owned by the hosted control plane but lacking the managed label is
		// a leftover from the proof of concept and must not be adopted silently.
		poc := &hyperv1.DataPlaneDiagnosticsReport{ObjectMeta: metav1.ObjectMeta{
			Namespace: hcp.Namespace, Name: hyperv1.DataPlaneDiagnosticsReportName,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: hyperv1.GroupVersion.String(), Kind: "HostedControlPlane",
				Name: hcp.Name, UID: hcp.UID, Controller: ptr.To(true),
			}},
		}}
		scheme := controllerScheme(t)
		fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, poc).Build()
		r := &reconciler{mc: fc, scheme: scheme, image: "observer:latest"}

		err := r.enableReport(t.Context(), hcp)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("retire the proof of concept report"))
	})
}

func TestReconcileAccess(t *testing.T) {
	g := NewWithT(t)
	hcp := enrolledHCP()
	scheme := controllerScheme(t)
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp).Build()
	r := &reconciler{mc: fc, scheme: scheme, image: "observer:latest"}

	g.Expect(r.reconcileAccess(t.Context(), hcp)).To(Succeed())

	sa := &corev1.ServiceAccount{}
	g.Expect(fc.Get(t.Context(), client.ObjectKey{Namespace: hcp.Namespace, Name: resourceName}, sa)).To(Succeed())
	g.Expect(metav1.IsControlledBy(sa, hcp)).To(BeTrue())

	role := &rbacv1.Role{}
	g.Expect(fc.Get(t.Context(), client.ObjectKey{Namespace: hcp.Namespace, Name: resourceName}, role)).To(Succeed())
	g.Expect(metav1.IsControlledBy(role, hcp)).To(BeTrue())
	// The management-side role must stay read-mostly: get/list only, plus status patch.
	g.Expect(role.Rules).To(ContainElements(
		rbacv1.PolicyRule{
			APIGroups:     []string{hyperv1.GroupVersion.Group},
			Resources:     []string{"dataplanediagnosticsreports"},
			ResourceNames: []string{"data-plane-diagnostics-report"},
			Verbs:         []string{"get"},
		},
		rbacv1.PolicyRule{
			APIGroups:     []string{hyperv1.GroupVersion.Group},
			Resources:     []string{"dataplanediagnosticsreports/status"},
			ResourceNames: []string{"data-plane-diagnostics-report"},
			Verbs:         []string{"patch"},
		},
	))
	for _, rule := range role.Rules {
		for _, verb := range rule.Verbs {
			g.Expect(verb).To(BeElementOf("get", "list", "patch"))
		}
	}

	binding := &rbacv1.RoleBinding{}
	g.Expect(fc.Get(t.Context(), client.ObjectKey{Namespace: hcp.Namespace, Name: resourceName}, binding)).To(Succeed())
	g.Expect(binding.RoleRef.Name).To(Equal(resourceName))
	g.Expect(binding.Subjects).To(ConsistOf(rbacv1.Subject{Kind: "ServiceAccount", Name: resourceName, Namespace: hcp.Namespace}))
}

func TestReconcileDeployment(t *testing.T) {
	g := NewWithT(t)
	hcp := enrolledHCP()
	hcp.Spec.PullSecret.Name = "customer-pull-secret"
	scheme := controllerScheme(t)
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp).Build()
	r := &reconciler{mc: fc, scheme: scheme, image: "observer:latest"}

	g.Expect(r.reconcileDeployment(t.Context(), hcp, "hash-123")).To(Succeed())

	deployment := &appsv1.Deployment{}
	g.Expect(fc.Get(t.Context(), client.ObjectKey{Namespace: hcp.Namespace, Name: resourceName}, deployment)).To(Succeed())
	g.Expect(metav1.IsControlledBy(deployment, hcp)).To(BeTrue())
	g.Expect(deployment.Spec.Replicas).To(Equal(ptr.To[int32](1)))
	g.Expect(deployment.Spec.Strategy.Type).To(Equal(appsv1.RecreateDeploymentStrategyType))
	g.Expect(deployment.Spec.Template.Annotations).To(HaveKeyWithValue(guestKubeconfigHash, "hash-123"))
	g.Expect(deployment.Spec.Template.Labels).To(HaveKeyWithValue(config.NeedManagementKASAccessLabel, "true"))
	g.Expect(deployment.Spec.Template.Spec.ImagePullSecrets).To(BeEmpty())

	g.Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(1))
	container := deployment.Spec.Template.Spec.Containers[0]
	g.Expect(container.Image).To(Equal("observer:latest"))
	g.Expect(container.Args).To(ContainElements(
		"cluster-diagnostics-observer",
		"--namespace="+hcp.Namespace,
		"--hosted-control-plane="+hcp.Name,
		"--hosted-control-plane-uid="+string(hcp.UID),
	))
	g.Expect(ptr.Deref(container.SecurityContext.ReadOnlyRootFilesystem, false)).To(BeTrue())
	g.Expect(ptr.Deref(container.SecurityContext.AllowPrivilegeEscalation, true)).To(BeFalse())
}

func TestReconciler_ReconcileImagePullSecret(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	hcp := enrolledHCP()
	hcp.Spec.PullSecret.Name = "customer-pull-secret"
	source := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "hypershift", Name: "observer-registry"},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: []byte(`{"auths":{"registry.example.com":{"auth":"dGVzdDpmaXJzdA=="}}}`),
			"unrelated":                []byte("test"),
		},
	}
	scheme := controllerScheme(t)
	mc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, source).Build()
	r := &reconciler{mc: mc, scheme: scheme, image: "registry.example.com/observer:latest", imagePullSecretSource: client.ObjectKeyFromObject(source)}

	g.Expect(r.reconcileDeployment(ctx, hcp, "hash")).To(Succeed())
	target := observerImagePullSecret(hcp)
	targetKey := client.ObjectKeyFromObject(target)
	g.Expect(mc.Get(ctx, targetKey, target)).To(Succeed())
	g.Expect(metav1.IsControlledBy(target, hcp)).To(BeTrue())
	g.Expect(target.Type).To(Equal(corev1.SecretTypeDockerConfigJson))
	g.Expect(target.Labels).To(HaveKeyWithValue(pullsecret.VeleroExcludeFromBackupLabel, "true"))
	g.Expect(target.Data).To(Equal(map[string][]byte{corev1.DockerConfigJsonKey: source.Data[corev1.DockerConfigJsonKey]}))

	deployment := &appsv1.Deployment{ObjectMeta: objectMeta(hcp)}
	g.Expect(mc.Get(ctx, client.ObjectKeyFromObject(deployment), deployment)).To(Succeed())
	g.Expect(deployment.Spec.Template.Spec.ImagePullSecrets).To(ConsistOf(corev1.LocalObjectReference{Name: target.Name}))

	source.Data[corev1.DockerConfigJsonKey] = []byte(`{"auths":{"registry.example.com":{"auth":"dGVzdDpzZWNvbmQ="}}}`)
	g.Expect(mc.Update(ctx, source)).To(Succeed())
	g.Expect(r.reconcileDeployment(ctx, hcp, "hash")).To(Succeed())
	g.Expect(mc.Get(ctx, targetKey, target)).To(Succeed())
	g.Expect(target.Data[corev1.DockerConfigJsonKey]).To(Equal(source.Data[corev1.DockerConfigJsonKey]))

	g.Expect(mc.Delete(ctx, source)).To(Succeed())
	g.Expect(r.reconcileDeployment(ctx, hcp, "hash")).To(MatchError(apierrors.IsNotFound, "source Secret was removed"))
	g.Expect(mc.Get(ctx, targetKey, target)).To(MatchError(apierrors.IsNotFound, "pull secret copy was removed"))

	r.imagePullSecretSource = client.ObjectKey{}
	g.Expect(r.reconcileDeployment(ctx, hcp, "hash")).To(Succeed())
	g.Expect(mc.Get(ctx, client.ObjectKeyFromObject(deployment), deployment)).To(Succeed())
	g.Expect(deployment.Spec.Template.Spec.ImagePullSecrets).To(BeEmpty())
}

func TestReconciler_CreateOrUpdate(t *testing.T) {
	t.Run("When the object is owned by a different hosted control plane, it should be rejected", func(t *testing.T) {
		g := NewWithT(t)
		hcp := enrolledHCP()
		other := &hyperv1.HostedControlPlane{ObjectMeta: metav1.ObjectMeta{Namespace: hcp.Namespace, Name: "other", UID: types.UID("other-uid")}}
		foreign := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
			Namespace: hcp.Namespace, Name: resourceName,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: hyperv1.GroupVersion.String(), Kind: "HostedControlPlane",
				Name: other.Name, UID: other.UID, Controller: ptr.To(true),
			}},
		}}
		scheme := controllerScheme(t)
		fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, foreign).Build()
		r := &reconciler{mc: fc, scheme: scheme, image: "observer:latest"}

		err := r.createOrUpdate(t.Context(), hcp, &corev1.ServiceAccount{ObjectMeta: objectMeta(hcp)}, func() error { return nil })
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("not owned by the current hosted control plane"))
	})
}

func TestReconciler_Reconcile(t *testing.T) {
	t.Run("When an enrolled hosted control plane is waiting for bootstrap credentials, it should retry before starting the observer", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		hcp := enrolledHCP()
		scheme := controllerScheme(t)
		mc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp).Build()
		reconciler := &reconciler{mc: mc, scheme: scheme, image: "observer:latest"}
		request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hcp)}

		result, err := reconciler.Reconcile(ctx, request)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result.RequeueAfter).To(Equal(credentialPendingRetry))

		report := reportFor(hcp)
		g.Expect(mc.Get(ctx, client.ObjectKeyFromObject(report), report)).To(Succeed())
		g.Expect(report.Spec.ObservationPolicy).To(Equal(hyperv1.DataPlaneDiagnosticsReportObservationPolicyEnabled))
		g.Expect(metav1.IsControlledBy(report, hcp)).To(BeTrue())
		g.Expect(mc.Get(ctx, client.ObjectKey{Namespace: hcp.Namespace, Name: resourceName}, &appsv1.Deployment{})).
			To(MatchError(apierrors.IsNotFound, "deployment should not exist while credentials are pending"))
	})

	t.Run("When an enrolled hosted control plane has fresh scoped credentials, it should start the observer and schedule maintenance", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		hcp := enrolledHCP()
		cert, key := testCertPEM(t)
		bootstrap := adminSecret(hcp, hcp.UID, writeKubeconfig(t,
			&clientcmdapi.Cluster{Server: "https://ignored:6443", CertificateAuthorityData: cert},
			&clientcmdapi.AuthInfo{ClientCertificateData: cert, ClientKeyData: key},
		))
		scheme := controllerScheme(t)
		mc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, bootstrap).Build()
		adminConfig, err := guestAdminConfig(ctx, mc, hcp)
		g.Expect(err).NotTo(HaveOccurred())
		kubeconfig, err := observerKubeconfig(adminConfig)
		g.Expect(err).NotTo(HaveOccurred())
		credential := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: hcp.Namespace, Name: guestKubeconfigName,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(hcp, hyperv1.GroupVersion.WithKind("HostedControlPlane"))},
				Annotations:     map[string]string{guestTokenRenewAfter: time.Now().Add(15 * time.Minute).Format(time.RFC3339Nano)},
			},
			Data: map[string][]byte{guestKubeconfigKey: kubeconfig, guestTokenKey: []byte("test-token")},
		}
		g.Expect(mc.Create(ctx, credential)).To(Succeed())
		credentialResourceVersion := credential.ResourceVersion

		reconciler := &reconciler{mc: mc, scheme: scheme, image: "observer:latest"}
		result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hcp)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result.RequeueAfter).To(Equal(maxMaintenanceInterval))

		deployment := &appsv1.Deployment{}
		g.Expect(mc.Get(ctx, client.ObjectKey{Namespace: hcp.Namespace, Name: resourceName}, deployment)).To(Succeed())
		g.Expect(metav1.IsControlledBy(deployment, hcp)).To(BeTrue())
		g.Expect(deployment.Spec.Template.Annotations).To(HaveKeyWithValue(guestKubeconfigHash,
			fmt.Sprintf("%x", sha256.Sum256(kubeconfig))))
		g.Expect(mc.Get(ctx, client.ObjectKeyFromObject(credential), credential)).To(Succeed())
		g.Expect(credential.ResourceVersion).To(Equal(credentialResourceVersion))
	})

	for _, tc := range []struct {
		name   string
		image  string
		optOut bool
	}{
		{name: "When enrollment ends, it should stop observation and retry pending guest cleanup", image: "observer:latest", optOut: true},
		{name: "When the feature is disabled with enrollment still set, it should stop observation and retry pending guest cleanup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			hcp := enrolledHCP()
			credential := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: hcp.Namespace, Name: guestKubeconfigName,
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(hcp, hyperv1.GroupVersion.WithKind("HostedControlPlane"))},
				},
			}
			scheme := controllerScheme(t)
			mc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, credential).Build()
			reconciler := &reconciler{mc: mc, scheme: scheme, image: "observer:latest"}
			g.Expect(reconciler.enableReport(ctx, hcp)).To(Succeed())
			g.Expect(reconciler.reconcileAccess(ctx, hcp)).To(Succeed())
			g.Expect(reconciler.reconcileDeployment(ctx, hcp, "previous-kubeconfig-hash")).To(Succeed())
			pullSecret := observerImagePullSecret(hcp)
			g.Expect(reconciler.createOrUpdate(ctx, hcp, pullSecret, func() error { return nil })).To(Succeed())

			// A different operator configuration can take over while the
			// enrollment annotation and all observer resources are still present.
			reconciler.image = tc.image
			if tc.optOut {
				delete(hcp.Annotations, diagnostics.EnrollmentAnnotation)
				g.Expect(mc.Update(ctx, hcp)).To(Succeed())
			}

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hcp)})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.RequeueAfter).To(Equal(credentialPendingRetry))

			report := reportFor(hcp)
			g.Expect(mc.Get(ctx, client.ObjectKeyFromObject(report), report)).To(Succeed())
			g.Expect(report.Spec.ObservationPolicy).To(Equal(hyperv1.DataPlaneDiagnosticsReportObservationPolicyDisabled))
			g.Expect(mc.Get(ctx, client.ObjectKeyFromObject(credential), &corev1.Secret{})).To(Succeed())
			g.Expect(mc.Get(ctx, client.ObjectKeyFromObject(pullSecret), &corev1.Secret{})).
				To(MatchError(apierrors.IsNotFound, "observer pull secret was removed"))

			observerKey := client.ObjectKey{Namespace: hcp.Namespace, Name: resourceName}
			for _, obj := range []client.Object{
				&appsv1.Deployment{}, &rbacv1.RoleBinding{}, &rbacv1.Role{}, &corev1.ServiceAccount{},
			} {
				g.Expect(mc.Get(ctx, observerKey, obj)).To(MatchError(apierrors.IsNotFound, "observer resources should be removed"))
			}
		})
	}

	t.Run("When the feature is disabled and only the Deployment remains, it should stop the observer without the report CRD", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		hcp := enrolledHCP()
		scheme := controllerScheme(t)
		mc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*hyperv1.DataPlaneDiagnosticsReport); ok {
					return &meta.NoKindMatchError{GroupKind: hyperv1.GroupVersion.WithKind("DataPlaneDiagnosticsReport").GroupKind()}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		r := &reconciler{mc: mc, scheme: scheme, image: "observer:latest"}
		g.Expect(r.reconcileAccess(ctx, hcp)).To(Succeed())
		g.Expect(r.reconcileDeployment(ctx, hcp, "previous-kubeconfig-hash")).To(Succeed())

		r.image = ""
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hcp)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result.RequeueAfter).To(Equal(credentialPendingRetry))
		deployment := &appsv1.Deployment{ObjectMeta: objectMeta(hcp)}
		g.Expect(mc.Get(ctx, client.ObjectKeyFromObject(deployment), deployment)).To(Succeed())
		g.Expect(deployment.Spec.Replicas).To(Equal(ptr.To[int32](0)))
		g.Expect(mc.Get(ctx, client.ObjectKeyFromObject(deployment), &rbacv1.RoleBinding{})).
			To(MatchError(apierrors.IsNotFound, "observer role binding was removed"))
	})

	t.Run("When a hosted control plane has never enrolled, it should leave it without diagnostics resources", func(t *testing.T) {
		g := NewWithT(t)
		ctx := t.Context()
		hcp := enrolledHCP()
		delete(hcp.Annotations, diagnostics.EnrollmentAnnotation)
		scheme := controllerScheme(t)
		mc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp).Build()
		reconciler := &reconciler{mc: mc, scheme: scheme, image: "observer:latest"}

		result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hcp)})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
		report := reportFor(hcp)
		g.Expect(mc.Get(ctx, client.ObjectKeyFromObject(report), report)).
			To(MatchError(apierrors.IsNotFound, "an unenrolled cluster should not get a report"))
	})
}
