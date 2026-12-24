package controlplaneoperator

import (
	"slices"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/rhobsmonitoring"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// cooAuthorizationAPIGroup is the virtual API group that the Cluster Observability Operator
// checks, in addition to native RBAC, when CR write authorization is enabled.
const cooAuthorizationAPIGroup = "authorization.observability.openshift.io"

// cooServiceMonitorAuthorizationRule is the only Cluster Observability Operator virtual rule the
// control-plane-operator Role may carry: CPO creates, replaces and deletes its ServiceMonitors in
// its own namespace.
var cooServiceMonitorAuthorizationRule = rbacv1.PolicyRule{
	APIGroups: []string{cooAuthorizationAPIGroup},
	Resources: []string{"servicemonitors"},
	Verbs:     []string{"create", "update", "delete"},
}

// rulesForAPIGroup returns every rule that can grant permissions in apiGroup,
// including rules that use the API group wildcard.
func rulesForAPIGroup(rules []rbacv1.PolicyRule, apiGroup string) []rbacv1.PolicyRule {
	var result []rbacv1.PolicyRule
	for _, rule := range rules {
		if slices.Contains(rule.APIGroups, apiGroup) || slices.Contains(rule.APIGroups, rbacv1.APIGroupAll) {
			result = append(result, rule)
		}
	}
	return result
}

// loadControlPlaneOperatorRole decodes the embedded control-plane-operator role.yaml asset.
func loadControlPlaneOperatorRole(t *testing.T) *rbacv1.Role {
	t.Helper()
	obj, _, err := assets.LoadManifest(ComponentName, "role.yaml")
	if err != nil {
		t.Fatalf("failed to load the control-plane-operator role.yaml asset: %v", err)
	}
	role, ok := obj.(*rbacv1.Role)
	if !ok {
		t.Fatalf("expected role.yaml to decode into a Role, got %T", obj)
	}
	return role
}

func TestAdaptRole(t *testing.T) {
	metricsRule := rbacv1.PolicyRule{
		APIGroups: []string{"metrics.k8s.io"},
		Resources: []string{"pods"},
		Verbs:     []string{"get"},
	}
	dnsEndpointsRule := rbacv1.PolicyRule{
		APIGroups: []string{"externaldns.k8s.io"},
		Resources: []string{"dnsendpoints"},
		Verbs:     []string{"create", "get", "update", "delete"},
	}
	secretProviderClassRule := rbacv1.PolicyRule{
		APIGroups: []string{"secrets-store.csi.x-k8s.io"},
		Resources: []string{"secretproviderclasses"},
		Verbs:     []string{"get", "list", "create", "update", "watch"},
	}

	testCases := []struct {
		name                     string
		platform                 hyperv1.PlatformSpec
		rhobsMonitoring          bool
		expectedConditionalRules []rbacv1.PolicyRule
	}{
		{
			name: "When the HCP is on AWS without RHOBS monitoring, it should grant only create, update and delete on virtual ServiceMonitors",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS:  &hyperv1.AWSPlatformSpec{},
			},
			expectedConditionalRules: []rbacv1.PolicyRule{dnsEndpointsRule},
		},
		{
			name: "When RHOBS monitoring is enabled for a ROSA HCP, it should grant the virtual ServiceMonitor authorization rule once alongside the metrics rule",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS: &hyperv1.AWSPlatformSpec{
					ResourceTags: []hyperv1.AWSClusterResourceTag{{Key: "red-hat-managed", Value: "true"}},
				},
			},
			rhobsMonitoring:          true,
			expectedConditionalRules: []rbacv1.PolicyRule{metricsRule, dnsEndpointsRule},
		},
		{
			name: "When the HCP is on GCP, it should grant the virtual ServiceMonitor authorization rule once alongside the DNSEndpoint rule",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.GCPPlatform,
			},
			expectedConditionalRules: []rbacv1.PolicyRule{dnsEndpointsRule},
		},
		{
			name: "When the HCP is an ARO HCP, it should grant the virtual ServiceMonitor authorization rule once alongside the SecretProviderClass rule",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.AzurePlatform,
				Azure: &hyperv1.AzurePlatformSpec{
					AzureAuthenticationConfig: hyperv1.AzureAuthenticationConfiguration{
						AzureAuthenticationConfigType: hyperv1.AzureAuthenticationTypeManagedIdentities,
					},
				},
			},
			expectedConditionalRules: []rbacv1.PolicyRule{secretProviderClassRule},
		},
		{
			name: "When the HCP uses the None platform, it should still grant the virtual ServiceMonitor authorization rule",
			platform: hyperv1.PlatformSpec{
				Type: hyperv1.NonePlatform,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			rhobsValue := ""
			if tc.rhobsMonitoring {
				rhobsValue = "1"
			}
			t.Setenv(rhobsmonitoring.EnvironmentVariable, rhobsValue)
			t.Setenv(config.EnableCVOManagementClusterMetricsAccessEnvVar, "")

			hcp := &hyperv1.HostedControlPlane{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "example",
					Namespace:   "clusters-example",
					Annotations: map[string]string{k8sutil.HostedClusterAnnotation: "clusters/example"},
				},
				Spec: hyperv1.HostedControlPlaneSpec{
					Platform: tc.platform,
				},
			}

			role := loadControlPlaneOperatorRole(t)
			g.Expect(adaptRole(component.WorkloadContext{Context: t.Context(), HCP: hcp}, role)).To(Succeed())

			// The virtual ServiceMonitor authorization grant is exact: one rule, no patch, no wildcard,
			// no crossnamespace or bearertokenfile scopes and no resourceNames.
			g.Expect(rulesForAPIGroup(role.Rules, cooAuthorizationAPIGroup)).To(ConsistOf(cooServiceMonitorAuthorizationRule))

			// Native monitoring permissions are kept.
			g.Expect(role.Rules).To(ContainElement(SatisfyAll(
				HaveField("APIGroups", ContainElements("monitoring.coreos.com", "monitoring.rhobs")),
				HaveField("Resources", Equal([]string{rbacv1.ResourceAll})),
				HaveField("Verbs", Equal([]string{rbacv1.VerbAll})),
			)))

			// RBAC writes are limited to explicit verbs on Roles and RoleBindings, without escalate or bind.
			g.Expect(rulesForAPIGroup(role.Rules, rbacv1.GroupName)).To(ConsistOf(rbacv1.PolicyRule{
				APIGroups: []string{rbacv1.GroupName},
				Resources: []string{"roles", "rolebindings"},
				Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
			}))

			// adaptRole appends exactly the platform-specific rules to the static asset rules.
			expectedRules := append(loadControlPlaneOperatorRole(t).Rules, tc.expectedConditionalRules...)
			g.Expect(role.Rules).To(Equal(expectedRules))
			g.Expect(role.Annotations).To(HaveKeyWithValue(k8sutil.HostedClusterAnnotation, "clusters/example"))
		})
	}
}
