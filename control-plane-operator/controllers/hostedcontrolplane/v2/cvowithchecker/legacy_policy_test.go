package cvowithchecker

import (
	"testing"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/crdcompatibility"

	admissionv1 "k8s.io/api/admissionregistration/v1"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	"github.com/stretchr/testify/require"
)

func TestLegacyPolicy(t *testing.T) {
	policy, binding := legacyPolicy()
	require.Equal(t, policy.Name, binding.Spec.PolicyName)
	require.Equal(t, []admissionv1.ValidationAction{admissionv1.Deny}, binding.Spec.ValidationActions)
	for _, rule := range policy.Spec.MatchConstraints.ResourceRules {
		require.Equal(t, []admissionv1.OperationType{admissionv1.Create}, rule.Operations,
			"updates and deletes must remain available for foreground deletion and cleanup")
	}
	env, err := cel.NewEnv(cel.Variable("request", cel.DynType), cel.Variable("object", cel.DynType))
	require.NoError(t, err)
	ast, issues := env.Compile(policy.Spec.MatchConditions[0].Expression)
	require.NoError(t, issues.Err())
	program, err := env.Program(ast)
	require.NoError(t, err)

	for _, tt := range []struct {
		name, namespace, resource, objectName string
		denied                                bool
	}{
		{name: "When a late CVO recreates the operator, it should be denied", namespace: crdcompatibility.GuestNamespace, resource: "deployments", objectName: legacyOperator, denied: true},
		{name: "When the operator recreates the checker, it should be denied", namespace: crdcompatibility.GuestNamespace, resource: "deployments", objectName: legacyOperand, denied: true},
		{name: "When CVO restores a legacy writer binding, it should be denied", namespace: crdcompatibility.GuestNamespace, resource: "rolebindings", objectName: legacyOperator, denied: true},
		{name: "When CVO restores a legacy cluster writer binding, it should be denied", resource: "clusterrolebindings", objectName: "system:openshift:" + crdcompatibility.GuestNamespace + ":" + legacyOperand, denied: true},
		{name: "When CVO restores the legacy events binding, it should be denied", namespace: "default", resource: "rolebindings", objectName: "system:openshift:compatibility-requirements-events", denied: true},
		{name: "When CPO creates the hosted checker binding, it should be allowed", resource: "clusterrolebindings", objectName: "system:openshift:" + crdcompatibility.HostedAccount},
		{name: "When the same deployment name is used in another namespace, it should be allowed", namespace: "default", resource: "deployments", objectName: legacyOperator},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, _, err := program.Eval(map[string]any{
				"request": map[string]any{"namespace": tt.namespace, "resource": map[string]string{"resource": tt.resource}},
				"object":  map[string]any{"metadata": map[string]string{"name": tt.objectName}},
			})
			require.NoError(t, err)
			require.Equal(t, types.Bool(tt.denied), out)
		})
	}
}
