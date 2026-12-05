package manifests

import (
	routev1 "github.com/openshift/api/route/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The console-operator's operand route contract, in placement mode: the
// operator creates a console and a downloads Route in the HCP namespace
// targeting the operand's console and downloads Services. The CPO does not
// create these Routes; it labels them for the router (see
// netutil.LabelConsoleRouteForHCP) and serves them.
const (
	// ConsoleRouteName is the name of the console Route the console-operator
	// creates in the HCP namespace.
	ConsoleRouteName = "console"
	// DownloadsRouteName is the name of the CLI downloads Route the
	// console-operator creates in the HCP namespace.
	DownloadsRouteName = "downloads"
	// ConsoleServiceName is the name of the ClusterIP Service the
	// console-operator creates for the console operand in the HCP namespace.
	ConsoleServiceName = "console"
	// DownloadsServiceName is the name of the ClusterIP Service the
	// console-operator creates for the CLI downloads operand in the HCP
	// namespace.
	DownloadsServiceName = "downloads"
	// ConsoleOperandServicePort is the port the console and downloads
	// Services serve TLS on: in placement mode the operator rewrites the
	// upstream 443->8443 services so the platform router dials the ClusterIP
	// directly.
	ConsoleOperandServicePort = int32(8443)
)

// ConsoleRoute returns the console Route the console-operator creates in the
// HCP namespace.
func ConsoleRoute(namespace string) *routev1.Route {
	return &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ConsoleRouteName,
			Namespace: namespace,
		},
	}
}

// DownloadsRoute returns the CLI downloads Route the console-operator
// creates in the HCP namespace.
func DownloadsRoute(namespace string) *routev1.Route {
	return &routev1.Route{
		ObjectMeta: metav1.ObjectMeta{
			Name:      DownloadsRouteName,
			Namespace: namespace,
		},
	}
}

// ConsoleOperandRouteNames returns the names of the Routes the
// console-operator creates for its operand.
func ConsoleOperandRouteNames() []string {
	return []string{ConsoleRouteName, DownloadsRouteName}
}

// IsConsoleOperandRoute reports whether the name is one of the Routes the
// console-operator creates for its operand.
func IsConsoleOperandRoute(name string) bool {
	return name == ConsoleRouteName || name == DownloadsRouteName
}

// The names of the remaining operand resources the console-operator creates
// in the HCP namespace in placement mode (its standard operand names, see
// pkg/api/api.go in the console-operator checkout). The CPO never creates
// these; it only removes them when console placement is turned off (see
// HostedControlPlaneReconciler.cleanupConsoleOperatorOperands).
const (
	// consoleConfigConfigMapName is the operand's console-config ConfigMap.
	consoleConfigConfigMapName = "console-config"
	// trustedCABundleConfigMapName is the operand's combined trusted CA
	// bundle ConfigMap. It is distinct from the CPO's own
	// trusted-ca-bundle-managed ConfigMap.
	trustedCABundleConfigMapName = "trusted-ca-bundle"
	// oauthServingCertConfigMapName is the operand's copy of the oauth
	// serving cert CA bundle.
	oauthServingCertConfigMapName = "oauth-serving-cert"
	// defaultIngressCertConfigMapName is the operand's copy of the default
	// ingress cert CA bundle.
	defaultIngressCertConfigMapName = "default-ingress-cert"
	// serviceCAConfigMapName is the operand's service CA bundle ConfigMap.
	// It is distinct from the CPO's own service-serving-ca ConfigMap.
	serviceCAConfigMapName = "service-ca"
	// sessionSecretName is the operand's browser session secret.
	sessionSecretName = "session-secret"
	// consoleOAuthConfigSecretName is the operand's OAuth client secret.
	consoleOAuthConfigSecretName = "console-oauth-config"
)

// ConsoleOperandDeployment returns the console Deployment the
// console-operator creates in the HCP namespace.
func ConsoleOperandDeployment(namespace string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: ConsoleServiceName, Namespace: namespace},
	}
}

// DownloadsOperandDeployment returns the CLI downloads Deployment the
// console-operator creates in the HCP namespace.
func DownloadsOperandDeployment(namespace string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: DownloadsServiceName, Namespace: namespace},
	}
}

// ConsoleOperandService returns the console Service the console-operator
// creates in the HCP namespace.
func ConsoleOperandService(namespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: ConsoleServiceName, Namespace: namespace},
	}
}

// DownloadsOperandService returns the CLI downloads Service the
// console-operator creates in the HCP namespace.
func DownloadsOperandService(namespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: DownloadsServiceName, Namespace: namespace},
	}
}

// ConsoleOperandPodDisruptionBudget returns the console PodDisruptionBudget
// the console-operator creates in the HCP namespace.
func ConsoleOperandPodDisruptionBudget(namespace string) *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: ConsoleServiceName, Namespace: namespace},
	}
}

// DownloadsOperandPodDisruptionBudget returns the CLI downloads
// PodDisruptionBudget the console-operator creates in the HCP namespace.
func DownloadsOperandPodDisruptionBudget(namespace string) *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: DownloadsServiceName, Namespace: namespace},
	}
}

// ConsoleOperandConfigMaps returns the ConfigMaps the console-operator
// operand creates in the HCP namespace by fixed name. ConfigMaps the
// operator syncs from the guest under guest-chosen names (custom logos, the
// OIDC provider CA) are not enumerable here; their cleanup rides on the
// console-operator switching those syncs to fixed names.
func ConsoleOperandConfigMaps(namespace string) []*corev1.ConfigMap {
	names := []string{
		consoleConfigConfigMapName,
		trustedCABundleConfigMapName,
		oauthServingCertConfigMapName,
		defaultIngressCertConfigMapName,
		serviceCAConfigMapName,
	}
	result := make([]*corev1.ConfigMap, 0, len(names))
	for _, name := range names {
		result = append(result, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		})
	}
	return result
}

// ConsoleOperandSecrets returns the Secrets the console-operator operand
// creates in the HCP namespace by fixed name. The serving certificate
// secrets are deliberately absent: a user-provided
// spec.console.servingCertSecretName secret must never be deleted, and the
// CPO-managed fallback secrets are cleaned up separately (see
// cleanupConsoleOperatorOperands).
func ConsoleOperandSecrets(namespace string) []*corev1.Secret {
	names := []string{sessionSecretName, consoleOAuthConfigSecretName}
	result := make([]*corev1.Secret, 0, len(names))
	for _, name := range names {
		result = append(result, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		})
	}
	return result
}
