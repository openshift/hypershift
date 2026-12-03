package manifests

import (
	routev1 "github.com/openshift/api/route/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The console-operator's operand route contract, in placement mode: the
// operator creates a console and a downloads Route in the HCP namespace
// targeting the operand's console and downloads Services. The CPO does not
// create these Routes; it labels them for the router (see
// netutil.LabelRouteForHCP) and serves them.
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
