package cvowithchecker

import (
	"fmt"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/crdcompatibility"
	component "github.com/openshift/hypershift/support/controlplane-component"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const legacyPolicyName = "hypershift-deny-legacy-crd-compatibility-checker"

// reconcileLegacyPolicy prevents a late unfiltered CVO Pod from restoring the
// old Deployments or writer bindings. ReplicaSet status and Pod lists cannot
// rule out an in-flight Pod create. Keep this policy after migration because
// hosted mode does not support an automatic reverse handoff.
func reconcileLegacyPolicy(cp component.ControlPlaneContext, guest client.Client) (bool, error) {
	policy, binding := legacyPolicy()
	unchanged := true
	for _, obj := range []client.Object{policy, binding} {
		result, err := cp.ApplyManifest(cp, guest, obj)
		if err != nil {
			return false, fmt.Errorf("apply legacy checker admission policy object %s: %w", obj.GetName(), err)
		}
		unchanged = unchanged && result == controllerutil.OperationResultNone
	}
	// Do not start deleting legacy resources on the pass that installs or
	// changes the policy. Admission instances observe it asynchronously.
	return unchanged, nil
}

func legacyPolicy() (*admissionv1.ValidatingAdmissionPolicy, *admissionv1.ValidatingAdmissionPolicyBinding) {
	policy := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: legacyPolicyName},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: ptr.To(admissionv1.Fail),
			MatchConstraints: &admissionv1.MatchResources{
				ResourceRules: []admissionv1.NamedRuleWithOperations{
					legacyCreateRule("apps", "deployments"),
					legacyCreateRule("rbac.authorization.k8s.io", "rolebindings", "clusterrolebindings"),
				},
			},
			MatchConditions: []admissionv1.MatchCondition{{
				Name: "legacy-checker-object",
				Expression: fmt.Sprintf(`
(request.namespace == %[1]q && request.resource.resource in ['deployments', 'rolebindings'] &&
 object.metadata.name in [%[2]q, %[3]q]) ||
(request.resource.resource == 'clusterrolebindings' &&
 object.metadata.name in ["system:openshift:%[1]s:%[2]s", "system:openshift:%[1]s:%[3]s"]) ||
(request.namespace == 'default' && request.resource.resource == 'rolebindings' &&
 object.metadata.name == 'system:openshift:compatibility-requirements-events')`, crdcompatibility.GuestNamespace, legacyOperator, legacyOperand),
			}},
			Validations: []admissionv1.Validation{{
				Expression: "false",
				Message:    "the legacy CRD compatibility checker cannot be recreated in hosted mode",
			}},
		},
	}
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: legacyPolicyName},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        legacyPolicyName,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
	return policy, binding
}

func legacyCreateRule(group string, resources ...string) admissionv1.NamedRuleWithOperations {
	// Only block recreation. In particular, the garbage collector must be
	// able to update the foreground-deletion finalizer on the Deployments.
	return admissionv1.NamedRuleWithOperations{RuleWithOperations: admissionv1.RuleWithOperations{
		Operations: []admissionv1.OperationType{admissionv1.Create},
		Rule: admissionv1.Rule{
			APIGroups:   []string{group},
			APIVersions: []string{"v1"},
			Resources:   resources,
		},
	}}
}
