package controlplaneoperator

import (
	"slices"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/rhobsmonitoring"
	"github.com/openshift/hypershift/support/testutil"
	"github.com/openshift/hypershift/support/upsert"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestNewComponent(t *testing.T) {
	const (
		namespace     = "clusters-example"
		staleRoleHash = "hash-written-by-a-previous-hypershift-operator"
		// existingAnnotation is only present on the stored Role. ApplyManifest keeps existing
		// annotations on update, so it survives an in-place update but not a re-creation.
		existingAnnotation = "example.com/existing-role"
	)

	testCases := []struct {
		name         string
		existingRole func(desired *rbacv1.Role) *rbacv1.Role
	}{
		{
			name: "When the control-plane-operator Role does not exist, it should create it with the virtual ServiceMonitor authorization rule",
		},
		{
			name: "When an existing control-plane-operator Role lacks the virtual ServiceMonitor authorization rule, it should update that Role in place",
			existingRole: func(desired *rbacv1.Role) *rbacv1.Role {
				stale := desired.DeepCopy()
				stale.Namespace = namespace
				stale.Annotations[existingAnnotation] = "true"
				stale.Annotations[upsert.DesiredStateHashAnnotation] = staleRoleHash
				stale.Rules = slices.DeleteFunc(stale.Rules, func(rule rbacv1.PolicyRule) bool {
					return slices.Contains(rule.APIGroups, cooAuthorizationAPIGroup)
				})
				return stale
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			t.Setenv(rhobsmonitoring.EnvironmentVariable, "")
			t.Setenv(config.EnableCVOManagementClusterMetricsAccessEnvVar, "")

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "example",
					Namespace:   namespace,
					Annotations: map[string]string{k8sutil.HostedClusterAnnotation: "clusters/example"},
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: hyperv1.PlatformSpec{
						Type: hyperv1.AWSPlatform,
						AWS:  &hyperv1.AWSPlatformSpec{},
					},
					ReleaseImage: "quay.io/openshift-release-dev/ocp-release:4.21.10-x86_64",
				},
			}

			// The Role the HyperShift Operator is expected to converge on, rendered from the real
			// embedded asset and adapter.
			desired := loadControlPlaneOperatorRole(t)
			g.Expect(adaptRole(component.WorkloadContext{Context: t.Context(), HCP: hcp}, desired)).To(Succeed())

			clientBuilder := fake.NewClientBuilder().WithScheme(api.Scheme)
			if tc.existingRole != nil {
				clientBuilder = clientBuilder.WithObjects(tc.existingRole(desired))
			}
			fakeClient := clientBuilder.Build()

			// Same component and apply provider the HyperShift Operator uses in reconcileControlPlaneOperator.
			cpContext := component.ControlPlaneContext{
				Context:              t.Context(),
				Client:               fakeClient,
				ApplyProvider:        upsert.NewApplyProvider(true),
				HCP:                  hcp,
				ReleaseImageProvider: testutil.FakeImageProvider(),
				OmitOwnerReference:   true,
			}
			cpo := NewComponent(&ControlPlaneOperatorOptions{
				HostedCluster: &hyperv1.HostedCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
				},
				Image:             "quay.io/openshift-release-dev/ocp-release:4.21.10-x86_64",
				UtilitiesImage:    "quay.io/openshift-release-dev/ocp-release:4.21.10-x86_64",
				HasUtilities:      true,
				CertRotationScale: 24 * time.Hour,
			})

			// Reconcile twice: repeated passes must not duplicate the virtual ServiceMonitor authorization rule.
			for range 2 {
				g.Expect(cpo.Reconcile(cpContext)).To(Succeed())
			}

			roles := &rbacv1.RoleList{}
			g.Expect(fakeClient.List(t.Context(), roles, crclient.InNamespace(namespace))).To(Succeed())
			g.Expect(roles.Items).To(HaveLen(1))
			role := roles.Items[0]
			g.Expect(role.Name).To(Equal(ComponentName))
			g.Expect(rulesForAPIGroup(role.Rules, cooAuthorizationAPIGroup)).To(ConsistOf(cooServiceMonitorAuthorizationRule))
			g.Expect(role.Rules).To(Equal(desired.Rules))
			if tc.existingRole != nil {
				g.Expect(role.Annotations).To(HaveKeyWithValue(existingAnnotation, "true"), "expected the existing Role to be updated, not replaced")
				g.Expect(role.Annotations).ToNot(HaveKeyWithValue(upsert.DesiredStateHashAnnotation, staleRoleHash))
			}

			// The grant stays namespaced and bound only to the control-plane-operator ServiceAccount.
			bindings := &rbacv1.RoleBindingList{}
			g.Expect(fakeClient.List(t.Context(), bindings, crclient.InNamespace(namespace))).To(Succeed())
			g.Expect(bindings.Items).To(HaveLen(1))
			g.Expect(bindings.Items[0].RoleRef).To(Equal(rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "Role",
				Name:     ComponentName,
			}))
			g.Expect(bindings.Items[0].Subjects).To(Equal([]rbacv1.Subject{{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      ComponentName,
				Namespace: namespace,
			}}))

			clusterRoles := &rbacv1.ClusterRoleList{}
			g.Expect(fakeClient.List(t.Context(), clusterRoles)).To(Succeed())
			g.Expect(clusterRoles.Items).To(BeEmpty())
			clusterRoleBindings := &rbacv1.ClusterRoleBindingList{}
			g.Expect(fakeClient.List(t.Context(), clusterRoleBindings)).To(Succeed())
			g.Expect(clusterRoleBindings.Items).To(BeEmpty())
		})
	}
}
