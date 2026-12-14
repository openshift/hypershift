package consoleoperator

import (
	"fmt"
	"maps"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	kasv2 "github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/kas"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/podspec"

	routev1 "github.com/openshift/api/route/v1"

	corev1 "k8s.io/api/core/v1"

	"sigs.k8s.io/yaml"
)

const (
	// schedulingConfigMapKey is the data key of the console-scheduling
	// ConfigMap (named in the console-scheduling.yaml asset) holding the
	// scheduling template. It is pinned to the console-operator's parser: the
	// operator reads key "scheduling" from the ConfigMap (see
	// pkg/console/placement/scheduling.go in the console-operator checkout —
	// SchedulingConfigMapKey/schedulingConfigMapKey there). The operator's
	// parser is the contract; this side must match it exactly.
	schedulingConfigMapKey = "scheduling"

	// socks5ProxyServingPort is the port the konnectivity socks5 proxy
	// sidecar serves on inside the operand pod (the konnectivity-socks5-proxy
	// binary's default).
	socks5ProxyServingPort = 8090
)

// consoleSchedulingTemplate is the scheduling template rendered into the
// console-scheduling ConfigMap. The console-operator parses it (upstream
// pkg/console/placement/scheduling.go) to place its operand: without it the
// operator never goes Available and its downloads sync degrades with
// KonnectivityRequired.
//
// CONTRACT, pinned to the operator's parser (pkg/console/placement/
// scheduling.go in the console-operator checkout, ParseScheduling): the
// ConfigMap data key is "scheduling", the parser is a strict unmarshal of
// the Scheduling/KonnectivitySidecar/TokenMinterSidecar types there, and the
// konnectivity sidecar command is a single whitespace-separated string. The
// field names and shapes below must match those types exactly — any
// mismatch (unknown or missing field, list-form command) makes the
// operator's parse fail or silently fall back to its defaults.
type consoleSchedulingTemplate struct {
	// KubeAPIServerEndpoint is the hosted cluster kube-apiserver endpoint
	// (host:port) the operand's off-cluster bridge dials. Empty until the
	// endpoint is known; the operator applies its own default then (the
	// in-namespace HCP kube-apiserver service).
	// OIDCIssuerURL is the guest user-authentication OIDC issuer URL
	// (spec.configuration.authentication.oidcProviders[0].issuer.issuerURL on
	// the HostedCluster/HostedControlPlane) — the issuer HCCO mirrors into
	// the guest's Authentication CR and the guest kube-apiserver accepts
	// user tokens from. The console-operator takes only its host into the
	// bridge's NO_PROXY so the issuer dial goes direct instead of through
	// the konnectivity tunnel; absent or not parseable it fails closed (no
	// NO_PROXY entry, the issuer rides the tunnel, login fails visibly).
	// INVARIANT: this field is the platform-trust anchor for the operator's
	// issuer egress decision. It must be rendered from the HCP spec only —
	// NEVER from the guest's Authentication CR, which the guest admin can
	// tamper with to reroute the operator's egress. Render it only when an
	// OIDC provider is actually configured: omitted when none is.
	OIDCIssuerURL string `json:"oidcIssuerURL,omitempty"`

	// CustomRoutes is the CPO↔operator contract for the custom Routes the
	// console-operator creates for user-chosen hostnames: their names,
	// TLS termination and the complete label set. The operator carries NO
	// hypershift route knowledge of its own — it builds its custom Routes
	// from these values instead of hardcoding the platform's conventions
	// (the default console and downloads Routes are CPO-owned and never
	// the operator's to shape).
	CustomRoutes customRoutesTemplate `json:"customRoutes"`

	KubeAPIServerEndpoint string              `json:"kubeAPIServerEndpoint"`
	Replicas              int32               `json:"replicas"`
	PriorityClassName     string              `json:"priorityClassName"`
	NodeSelector          map[string]string   `json:"nodeSelector,omitempty"`
	Tolerations           []corev1.Toleration `json:"tolerations,omitempty"`
	PodLabels             map[string]string   `json:"podLabels"`

	KonnectivitySidecar konnectivitySidecarTemplate `json:"konnectivitySidecar"`
	TokenMinterSidecar  tokenMinterSidecarTemplate  `json:"tokenMinterSidecar"`
}

// customRoutesTemplate carries the settings the console-operator must
// apply to the custom Routes it creates for user-chosen hostnames. The
// field names are part of the scheduling-template contract: the operator's
// parser (pkg/console/placement/scheduling.go in the console-operator
// checkout) reads them to shape the custom Routes, so the CPO can evolve
// the contract (add a setting) without the operator hardcoding a platform
// convention. With name, downloadsName, tlsTermination and labels the
// contract is complete: the operator needs no other hypershift route
// knowledge, and the CPO is never a second writer on the custom Routes.
type customRoutesTemplate struct {
	// Name and DownloadsName are the exact Route names the operator must
	// use for its custom Routes: they are whitelisted on the CPO side
	// (manifests.ConsoleOperandRouteNames) for the SNI router's two-pass
	// guard and the Route watches, so a custom Route under any other name
	// would not be admitted or served by the platform's routers.
	Name          string `json:"name"`
	DownloadsName string `json:"downloadsName"`

	// TLSTermination is the TLS termination the custom Routes must use:
	// passthrough. The platform's routers serve console operand traffic as
	// an SNI passthrough (they dial the operand's Service, which serves its
	// own TLS); a terminating policy would break that path, and on the
	// SNI-routed HCP router the Route would not be served at all. The value
	// is the route.openshift.io/v1 TLSTerminationType literal.
	TLSTermination string `json:"tlsTermination"`

	// Labels are the labels the operator must apply verbatim to its custom
	// Routes: the external-dns exclusion (route-visibility=private — a
	// custom hostname is customer-owned, so external-dns must never
	// register it; the value is deliberately the existing upstream private,
	// so external-dns needs no new filter value) plus the router-admission
	// labels (the HCP router label and, on private-only HCPs, the internal
	// label), per mode — see netutil.ConsoleCustomRouteLabelsForHCP. A
	// custom Route is thus created already-admittable and carrying its
	// router selection: there is no unlabeled-route window in which it
	// would fall to the management cluster's router, and mode transitions
	// converge through the re-rendered template (the operator re-labels
	// from the new values).
	Labels map[string]string `json:"labels"`
}

// konnectivitySidecarTemplate describes the konnectivity socks5 proxy sidecar
// the operand pod runs to reach the guest cluster's network: image and
// command (the operator takes both from the template, with its own
// defaults), the guest kubeconfig secret, and the konnectivity proxy client
// certificate and CA references.
type konnectivitySidecarTemplate struct {
	Image string `json:"image"`
	// Command is the sidecar's container command, one whitespace-separated
	// string (the operator's parser takes a single string, not a list).
	Command          string `json:"command"`
	KubeconfigSecret string `json:"kubeconfigSecret"`
	ProxyCertSecret  string `json:"proxyCertSecret"`
	ProxyCAConfigMap string `json:"proxyCAConfigMap"`
}

// tokenMinterSidecarTemplate describes the token-minter sidecar that keeps a
// guest service account token minted for the operand: image, the OIDC
// audience to bind the token to, the guest service account to mint for, and
// the kubeconfig secret used to mint it.
type tokenMinterSidecarTemplate struct {
	Image                   string `json:"image"`
	Audience                string `json:"audience"`
	ServiceAccountNamespace string `json:"serviceAccountNamespace"`
	ServiceAccountName      string `json:"serviceAccountName"`
	KubeconfigSecret        string `json:"kubeconfigSecret"`
}

// consoleSchedulingPredicate guards the console-scheduling ConfigMap on the
// console hostname resolving: during bootstrap the API endpoint is not known
// yet, so the derived hostname does not exist. The component predicate
// already ensures console placement is enabled; the ConfigMap is created on
// a later reconcile once the endpoint is known (never an error).
func consoleSchedulingPredicate(cpContext component.WorkloadContext) bool {
	consoleHostname, err := ResolveConsoleHostname(cpContext.HCP)
	return err == nil && consoleHostname != ""
}

// adaptConsoleSchedulingConfigMap renders the console-scheduling ConfigMap
// from the HCP: the operand is a request-serving control plane workload, so
// the scheduling values mirror what the component framework applies to its
// own deployments (DefaultReplicas, priorityClass, setControlPlaneIsolation,
// setLabels), and the sidecars mirror the framework's konnectivity and
// token-minter container injection.
// consoleReplicas is the replica count rendered into the console-scheduling
// template. It is pinned to 1 regardless of the control plane's
// ControllerAvailabilityPolicy: the console bridge keeps its session store
// in memory per pod (and its cookie is pod-scoped), so more than one
// replica breaks sessions under normal load balancing. Unpin this once the
// bridge has shared session state (openshift/console#17420) or the router
// gains session affinity for the console.
const consoleReplicas int32 = 1

// adaptConsoleSchedulingConfigMap renders the console-scheduling ConfigMap
// from the HCP: the operand is a request-serving control plane workload, so
// the scheduling values mirror what the component framework applies to its
// own deployments (DefaultReplicas, priorityClass, setControlPlaneIsolation,
// setLabels), and the sidecars mirror the framework's konnectivity and
// token-minter container injection.
func adaptConsoleSchedulingConfigMap(cpContext component.WorkloadContext, cm *corev1.ConfigMap) error {
	hcp := cpContext.HCP

	tolerations := []corev1.Toleration{
		{
			Key:      "hypershift.openshift.io/control-plane",
			Operator: corev1.TolerationOpEqual,
			Value:    "true",
			Effect:   corev1.TaintEffectNoSchedule,
		},
		{
			Key:      hyperv1.HostedClusterLabel,
			Operator: corev1.TolerationOpEqual,
			Value:    hcp.Namespace,
			Effect:   corev1.TaintEffectNoSchedule,
		},
	}
	if hcp.Annotations[hyperv1.TopologyAnnotation] == hyperv1.DedicatedRequestServingComponentsTopology {
		tolerations = append(tolerations, corev1.Toleration{
			Key:      hyperv1.RequestServingComponentLabel,
			Operator: corev1.TolerationOpEqual,
			Value:    "true",
			Effect:   corev1.TaintEffectNoSchedule,
		})
	}

	podLabels := map[string]string{
		hyperv1.RequestServingComponentLabel: "true",
	}
	maps.Copy(podLabels, hcp.Spec.Labels)

	kubeAPIServerEndpoint := ""
	if endpoint := hcp.Status.ControlPlaneEndpoint; endpoint.Host != "" {
		kubeAPIServerEndpoint = fmt.Sprintf("%s:%d", endpoint.Host, endpoint.Port)
	}

	// The OIDC issuer for the operator's issuer egress decision comes from
	// the HCP-configured guest user-auth providers, not hcp.Spec.IssuerURL
	// (which is the service-account-token issuer the token-minter audience
	// binds to — a different thing). Omitted unless a provider is configured.
	var oidcIssuerURL string
	if configuration := hcp.Spec.Configuration; configuration != nil && configuration.Authentication != nil && len(configuration.Authentication.OIDCProviders) > 0 {
		oidcIssuerURL = configuration.Authentication.OIDCProviders[0].Issuer.URL
	}

	kubeconfigSecret := manifests.KASServiceKubeconfigSecret(hcp.Namespace).Name
	template := consoleSchedulingTemplate{
		OIDCIssuerURL: oidcIssuerURL,
		CustomRoutes: customRoutesTemplate{
			Name:           manifests.ConsoleCustomRouteName,
			DownloadsName:  manifests.DownloadsCustomRouteName,
			TLSTermination: string(routev1.TLSTerminationPassthrough),
			Labels:         netutil.ConsoleCustomRouteLabelsForHCP(hcp),
		},
		KubeAPIServerEndpoint: kubeAPIServerEndpoint,
		Replicas:              consoleReplicas,
		PriorityClassName:     config.DefaultPriorityClass,
		NodeSelector:          hcp.Spec.NodeSelector,
		Tolerations:           tolerations,
		PodLabels:             podLabels,
		KonnectivitySidecar: konnectivitySidecarTemplate{
			// konnectivity-socks5-proxy runs from the combined CPO image via
			// command, like every other konnectivity sidecar. The operator's
			// parser takes the command as one whitespace-separated string.
			Image: cpContext.ReleaseImageProvider.GetImage(podspec.CPOImageName),
			Command: strings.Join([]string{
				"/usr/bin/control-plane-operator",
				"konnectivity-socks5-proxy",
				"--konnectivity-hostname=" + manifests.KonnectivityServerLocalService(hcp.Namespace).Name,
				fmt.Sprintf("--konnectivity-port=%d", kasv2.KonnectivityServerLocalPort),
				fmt.Sprintf("--serving-port=%d", socks5ProxyServingPort),
			}, " "),
			KubeconfigSecret: kubeconfigSecret,
			ProxyCertSecret:  manifests.KonnectivityClientSecret(hcp.Namespace).Name,
			ProxyCAConfigMap: manifests.KonnectivityCAConfigMap(hcp.Namespace).Name,
		},
		TokenMinterSidecar: tokenMinterSidecarTemplate{
			// The token-minter binary ships in the hypershift image, sourced
			// from the control plane release like the CNO's sidecars. The minted
			// token belongs to the guest console ServiceAccount,
			// openshift-console/console: the operator's own default and the
			// documented shape (see TokenMinter in the console-operator checkout,
			// pkg/console/placement/scheduling.go), NOT the operator's identity
			// (openshift-console-operator/console-operator), whose token would
			// give the bridge unintended guest privileges.
			Image:                   cpContext.ReleaseImageProvider.GetImage("token-minter"),
			Audience:                hcp.Spec.IssuerURL,
			ServiceAccountNamespace: "openshift-console",
			ServiceAccountName:      "console",
			KubeconfigSecret:        kubeconfigSecret,
		},
	}

	data, err := yaml.Marshal(template)
	if err != nil {
		return fmt.Errorf("failed to marshal the console scheduling template: %w", err)
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[schedulingConfigMapKey] = string(data)
	return nil
}
