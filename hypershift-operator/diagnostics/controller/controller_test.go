package controller

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/diagnostics"
	"github.com/openshift/hypershift/support/config"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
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
