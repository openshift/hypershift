package v1beta1

import (
	operatorv1 "github.com/openshift/api/operator/v1"
)

const (
	// KubevirtDefaultV6InternalJoinSubnet is the default IPv6 OVN join subnet
	// for KubeVirt hosted clusters. The upstream OVN-Kubernetes default is fd98::/64,
	// but KubeVirt guests use fd99::/64 to avoid collisions with the management
	// cluster's join subnet when both run OVN-Kubernetes.
	KubevirtDefaultV6InternalJoinSubnet = "fd99::/64"

	// KubevirtDefaultV4InternalSubnet is the default IPv4 OVN internal subnet
	// for KubeVirt hosted clusters. The upstream OVN-Kubernetes default gateway
	// router LRP CIDR is 100.64.0.0/16 and the default UDNs is 100.65.0.0/16.
	// KubeVirt guests use 100.66.0.0/16 to avoid collisions with the management cluster.
	KubevirtDefaultV4InternalSubnet = "100.66.0.0/16"
)

// +kubebuilder:validation:Enum=Normal;Debug;Trace;TraceAll
type LogLevel string

var (
	// Normal is the default. Normal, working log information, everything is fine, but helpful notices for auditing or
	// common operations. In kube, this is probably glog=2.
	Normal LogLevel = "Normal"

	// Debug is used when something went wrong. Even common operations may be logged, and less helpful but more
	// quantity of notices. In kube, this is probably glog=4.
	Debug LogLevel = "Debug"

	// Trace is used when something went really badly and even more verbose logs are needed. Logging every function
	//call as part of a common operation, to tracing execution of a query. In kube, this is probably glog=6.
	Trace LogLevel = "Trace"

	// TraceAll is used when something is broken at the level of API content/decoding. It will dump complete body
	// content. If you turn this on in a production cluster prepare from serious performance issues and massive amounts
	// of logs. In kube, this is probably glog=8.
	TraceAll LogLevel = "TraceAll"
)

// ComponentLogLevelSpec configures the log verbosity for a hosted control plane component.
// +kubebuilder:validation:MinProperties=1
type ComponentLogLevelSpec struct {
	// logLevel sets the log verbosity for the component.
	// Valid values are: "Normal", "Debug", "Trace", "TraceAll".
	// When set to Normal, standard operational log messages are produced for auditing and common operations.
	// When set to Debug, more verbose logging is enabled for diagnosing problems.
	// When set to Trace, very verbose logging is enabled including function-level tracing.
	// When set to TraceAll, the most verbose logging is used, including full API body content,
	// this can cause significant performance impact and produce large volumes of logs.
	// When omitted, this means the user has no opinion and the platform
	// chooses a reasonable default, which is subject to change over time.
	// The current default log level is Normal.
	// +optional
	LogLevel LogLevel `json:"logLevel,omitempty"`
}

// KubeAPIServerOperatorSpec specifies the configuration for the Kube API Server.
// +kubebuilder:validation:MinProperties=1
type KubeAPIServerOperatorSpec struct {
	ComponentLogLevelSpec `json:",inline"`

	// eventTTLMinutes specifies the amount of time, in minutes, that events are stored
	// in etcd before being deleted.
	// The TTL is allowed between 5 minutes minimum up to a maximum of 180 minutes (3 hours).
	//
	// Lowering this value will reduce the storage required in etcd. Note that this setting
	// will only apply to new events being created and will not update existing events.
	//
	// Changing this value causes the kube-apiserver to be rolled out with the new setting.
	//
	// When omitted this means no opinion, and the platform is left to choose a reasonable
	// default, which is subject to change over time.
	// The current default value is 180 minutes (3 hours).
	//
	// +kubebuilder:validation:Minimum=5
	// +kubebuilder:validation:Maximum=180
	// +openshift:enable:FeatureGate=KubeAPIServerEventTTL
	// +optional
	EventTTLMinutes int32 `json:"eventTTLMinutes,omitempty"`
}

// EtcdOperatorSpec specifies the configuration for the etcd.
// +kubebuilder:validation:MinProperties=1
// +kubebuilder:validation:XValidation:rule="!has(self.logLevel) || self.logLevel in ['Normal', 'Debug']",message="etcd only supports Normal and Debug log levels; Trace and TraceAll are not valid for etcd"
type EtcdOperatorSpec struct {
	ComponentLogLevelSpec `json:",inline"`
}

// KubeControllerManagerOperatorSpec specifies the configuration for the Kube Controller Manager.
// +kubebuilder:validation:MinProperties=1
type KubeControllerManagerOperatorSpec struct {
	ComponentLogLevelSpec `json:",inline"`
}

// KubeSchedulerOperatorSpec specifies the configuration for the Kube Scheduler.
// +kubebuilder:validation:MinProperties=1
type KubeSchedulerOperatorSpec struct {
	ComponentLogLevelSpec `json:",inline"`
}

// OpenShiftControllerManagerOperatorSpec specifies the configuration for the OpenShift Controller Manager.
// +kubebuilder:validation:MinProperties=1
type OpenShiftControllerManagerOperatorSpec struct {
	ComponentLogLevelSpec `json:",inline"`
}

// OpenShiftAPIServerOperatorSpec specifies the configuration for the OpenShift API Server.
// +kubebuilder:validation:MinProperties=1
type OpenShiftAPIServerOperatorSpec struct {
	ComponentLogLevelSpec `json:",inline"`
}

// OpenShiftOAuthAPIServerOperatorSpec specifies the configuration for the OpenShift OAuth API Server.
// +kubebuilder:validation:MinProperties=1
type OpenShiftOAuthAPIServerOperatorSpec struct {
	ComponentLogLevelSpec `json:",inline"`
}

// OAuthServerOperatorSpec specifies the configuration for the OAuth Server.
// +kubebuilder:validation:MinProperties=1
type OAuthServerOperatorSpec struct {
	ComponentLogLevelSpec `json:",inline"`
}

// ClusterVersionOperatorSpec is the specification of the desired behavior of the Cluster Version Operator.
type ClusterVersionOperatorSpec struct {
	// operatorLogLevel is an intent based logging for the operator itself. It does not give fine-grained control,
	// but it is a simple way to manage coarse grained logging choices that operators have to interpret for themselves.
	//
	// Valid values are: "Normal", "Debug", "Trace", "TraceAll".
	// Defaults to "Normal".
	// +optional
	// +kubebuilder:default=Normal
	OperatorLogLevel LogLevel `json:"operatorLogLevel,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(oldSelf.ovnKubernetesConfig) || has(self.ovnKubernetesConfig)", message="ovnKubernetesConfig is immutable once set and cannot be removed"
type ClusterNetworkOperatorSpec struct {
	// disableMultiNetwork when set to true disables the Multus CNI plugin and related components
	// in the hosted cluster. This prevents the installation of multus daemon sets in the
	// guest cluster and the multus-admission-controller in the management cluster.
	// Default is false (Multus is enabled).
	// This field is immutable.
	// This field can only be set to true when NetworkType is "Other". Setting it to true
	// with any other NetworkType will result in a validation error during cluster creation.
	//
	// +optional
	// +kubebuilder:default:=false
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="disableMultiNetwork is immutable"
	// +immutable
	DisableMultiNetwork *bool `json:"disableMultiNetwork,omitempty"` // nolint:kubeapilinter

	// ovnKubernetesConfig holds OVN-Kubernetes specific configuration.
	// This is only consumed when NetworkType is OVNKubernetes.
	// +optional
	OVNKubernetesConfig *OVNKubernetesConfig `json:"ovnKubernetesConfig,omitempty"`
}

// OVNKubernetesConfig contains OVN-Kubernetes specific configuration options.
// https://github.com/openshift/api/blob/6d3c4e25a8d3aeb57ad61649d80c38cbd27d1cc8/operator/v1/types_network.go#L400-L471
// +kubebuilder:validation:XValidation:rule="!has(self.ipv4) || !has(self.ipv4.internalJoinSubnet) || !has(self.ipv4.internalTransitSwitchSubnet) || self.ipv4.internalJoinSubnet != self.ipv4.internalTransitSwitchSubnet", message="internalJoinSubnet and internalTransitSwitchSubnet must not be the same"
// +kubebuilder:validation:XValidation:rule="!has(self.ipv6) || !has(self.ipv6.internalJoinSubnet) || !has(self.ipv6.internalTransitSwitchSubnet) || self.ipv6.internalJoinSubnet != self.ipv6.internalTransitSwitchSubnet", message="ipv6 internalJoinSubnet and internalTransitSwitchSubnet must not be the same"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.mtu) || has(self.mtu)",message="mtu is immutable once set and cannot be removed"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.ipv6) || has(self.ipv6)", message="ipv6 is immutable once set and cannot be removed"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.ipv6) || !has(oldSelf.ipv6.internalJoinSubnet) || (has(self.ipv6) && has(self.ipv6.internalJoinSubnet))", message="ipv6.internalJoinSubnet cannot be removed once set"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.ipv6) || !has(oldSelf.ipv6.internalTransitSwitchSubnet) || (has(self.ipv6) && has(self.ipv6.internalTransitSwitchSubnet))", message="ipv6.internalTransitSwitchSubnet cannot be removed once set"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.v4InternalSubnet) || has(self.v4InternalSubnet)",message="v4InternalSubnet is immutable once set and cannot be removed"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.v6InternalSubnet) || has(self.v6InternalSubnet)",message="v6InternalSubnet is immutable once set and cannot be removed"
// +kubebuilder:validation:MinProperties=1
type OVNKubernetesConfig struct {
	// ipv4 allows users to configure IP settings for IPv4 connections. When omitted,
	// this means no opinions and the default configuration is used. Check individual
	// fields within ipv4 for details of default values.
	// +optional
	IPv4 *OVNIPv4Config `json:"ipv4,omitempty"`

	// ipv6 allows users to configure IP settings for IPv6 connections. When omitted,
	// this means no opinions and the default configuration is used. Check individual
	// fields within ipv6 for details of default values.
	// For KubeVirt hosted clusters using dual-stack networking, it is recommended to
	// set ipv6.internalJoinSubnet to a value different from the management cluster's
	// join subnet (default fd98::/64) to avoid IPv6 routing conflicts.
	// +optional
	IPv6 OVNIPv6Config `json:"ipv6,omitzero,omitempty"`

	// mtu is the MTU to use for the tunnel interface on hosted cluster nodes.
	// This must be 100 bytes smaller than the uplink MTU.
	// When unset, the cluster-network-operator will determine the MTU automatically
	// based on the infrastructure (e.g., for commercial AWS regions, it defaults
	// to 8901 based on the 9001 uplink MTU minus 100 bytes overhead).
	// Some non-commercial AWS regions do not support 9001 uplink MTU,
	// requiring this field to be explicitly set to a lower value.
	// The maximum is 9216, which is the standard jumbo frame upper limit
	// supported by datacenter and cloud network interfaces.
	// The minimum is 576, which is the minimum IPv4 MTU per RFC 791.
	// This field is immutable once set.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="mtu is immutable once set"
	// +kubebuilder:validation:Minimum=576
	// +kubebuilder:validation:Maximum=9216
	// +optional
	MTU int32 `json:"mtu,omitempty"`

	// v4InternalSubnet configures the IPv4 subnet used by OVN-Kubernetes for gateway
	// router logical router port (LRP) addresses and masquerade/SNAT traffic within
	// the OVN logical topology. It must not overlap with any other subnet being used
	// by OpenShift or by the node network. The size of the subnet must be larger than
	// the number of nodes.
	// This field is distinct from ipv4.internalJoinSubnet, which configures the subnet
	// for the join switch that interconnects per-node gateway routers with the cluster
	// router. Both default to 100.64.0.0/16 but control different OVN-Kubernetes
	// internal networks and can be configured independently to avoid overlaps with
	// existing network infrastructure.
	// Once set, the value is immutable and cannot be modified in subsequent updates.
	// The default is 100.64.0.0/16.
	// The value must be in IPv4 CIDR notation (e.g., 192.168.0.0/16), consisting of
	// four decimal octets (0-255) separated by dots, followed by a slash and a prefix
	// length. The prefix length must be between 0 and 30 inclusive, and the first
	// octet must not be 0.
	// The value must be between 9 and 18 characters in length.
	// This field is immutable once set.
	// +kubebuilder:validation:MaxLength=18
	// +kubebuilder:validation:MinLength=9
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="v4InternalSubnet is immutable once set"
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 4",message="Subnet must be in a valid IPv4 CIDR format"
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).prefixLength() <= 30",message="subnet must be in the range /0 to /30 inclusive"
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 4 && int(self.split('.')[0]) > 0",message="first IP address octet must not be 0"
	// +optional
	V4InternalSubnet string `json:"v4InternalSubnet,omitempty"`

	// v6InternalSubnet configures the IPv6 subnet used by OVN-Kubernetes for gateway
	// router logical router port (LRP) addresses and masquerade/SNAT traffic within
	// the OVN logical topology. It must not overlap with any other subnet being used
	// by OpenShift or by the node network. The size of the subnet must be larger than
	// the number of nodes.
	// This field is distinct from ipv6.internalJoinSubnet, which configures the subnet
	// for the join switch that interconnects per-node gateway routers with the cluster
	// router. Both default to fd98::/64 but control different OVN-Kubernetes internal
	// networks and can be configured independently to avoid overlaps with existing
	// network infrastructure.
	// Once set, the value is immutable and cannot be modified in subsequent updates.
	// The default is fd98::/64.
	// The value must be in IPv6 CIDR notation (e.g., fd98::/64), consisting of an
	// IPv6 address followed by a slash and a prefix length. The prefix length must
	// be between 0 and 125 inclusive.
	// The value must be between 4 and 48 characters in length.
	// This field is immutable once set.
	// +kubebuilder:validation:MaxLength=48
	// +kubebuilder:validation:MinLength=4
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="v6InternalSubnet is immutable once set"
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 6",message="Subnet must be in valid IPv6 CIDR format"
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).prefixLength() <= 125",message="subnet must be in the range /0 to /125 inclusive"
	// +optional
	V6InternalSubnet string `json:"v6InternalSubnet,omitempty"`
}

// OVNIPv4Config contains IPv4-specific configuration options for OVN-Kubernetes.
// https://github.com/openshift/api/blob/6d3c4e25a8d3aeb57ad61649d80c38cbd27d1cc8/operator/v1/types_network.go#L473-L503
// +kubebuilder:validation:MinProperties=1
type OVNIPv4Config struct {
	// internalTransitSwitchSubnet is a v4 subnet in IPV4 CIDR format used internally
	// by OVN-Kubernetes for the distributed transit switch in the OVN Interconnect
	// architecture that connects the cluster routers on each node together to enable
	// east west traffic. The subnet chosen should not overlap with other networks
	// specified for OVN-Kubernetes as well as other networks used on the host.
	// When omitted, this means no opinion and the platform is left to choose a reasonable
	// default which is subject to change over time.
	// The current default subnet is 100.88.0.0/16
	// The subnet must be large enough to accommodate one IP per node in your cluster
	// The value must be in proper IPV4 CIDR format
	// +kubebuilder:validation:MaxLength=18
	// +kubebuilder:validation:MinLength=9
	// +kubebuilder:validation:XValidation:rule="self.matches('^([0-9]{1,3}\\\\.){3}[0-9]{1,3}/([0-9]|[1-2][0-9]|3[0-2])$') && self.split('/')[0].split('.').all(oct, int(oct) >= 0 && int(oct) <= 255)", message="Subnet must be in a valid IPv4 CIDR format"
	// +kubebuilder:validation:XValidation:rule="self.matches('^.*/[0-9]+$') && int(self.split('/')[1]) <= 30", message="subnet must be in the range /0 to /30 inclusive"
	// +kubebuilder:validation:XValidation:rule="self.matches('^[0-9]{1,3}\\\\..*') && int(self.split('/')[0].split('.')[0]) > 0", message="first IP address octet must not be 0"
	// +optional
	InternalTransitSwitchSubnet string `json:"internalTransitSwitchSubnet,omitempty"`
	// internalJoinSubnet is a v4 subnet used internally by ovn-kubernetes in case the
	// default one is being already used by something else. It must not overlap with
	// any other subnet being used by OpenShift or by the node network. The size of the
	// subnet must be larger than the number of nodes.
	// The current default value is 100.64.0.0/16
	// The subnet must be large enough to accommodate one IP per node in your cluster
	// The value must be in proper IPV4 CIDR format
	// +kubebuilder:validation:MaxLength=18
	// +kubebuilder:validation:MinLength=9
	// +kubebuilder:validation:XValidation:rule="self.matches('^([0-9]{1,3}\\\\.){3}[0-9]{1,3}/([0-9]|[1-2][0-9]|3[0-2])$') && self.split('/')[0].split('.').all(oct, int(oct) >= 0 && int(oct) <= 255)", message="Subnet must be in a valid IPv4 CIDR format (e.g., 192.168.1.1/24)"
	// +kubebuilder:validation:XValidation:rule="self.matches('^.*/[0-9]+$') && int(self.split('/')[1]) <= 30", message="subnet must be in the range /0 to /30 inclusive"
	// +kubebuilder:validation:XValidation:rule="self.matches('^[0-9]{1,3}\\\\..*') && int(self.split('/')[0].split('.')[0]) > 0", message="first IP address octet must not be 0"
	// +optional
	InternalJoinSubnet string `json:"internalJoinSubnet,omitempty"`
}

// OVNIPv6Config contains IPv6-specific configuration options for OVN-Kubernetes.
// https://github.com/openshift/api/blob/6d3c4e25a8d3aeb57ad61649d80c38cbd27d1cc8/operator/v1/types_network.go#L541-L570
// +kubebuilder:validation:MinProperties=1
type OVNIPv6Config struct {
	// internalTransitSwitchSubnet is a v6 subnet in IPv6 CIDR format used internally
	// by OVN-Kubernetes for the distributed transit switch in the OVN Interconnect
	// architecture that connects the cluster routers on each node together to enable
	// east west traffic. The subnet chosen should not overlap with other networks
	// specified for OVN-Kubernetes as well as other networks used on the host.
	// When omitted, this means no opinion and the platform is left to choose a reasonable
	// default which is subject to change over time.
	// The current default subnet is fd97::/64.
	// The subnet must be large enough to accommodate one IP per node in your cluster.
	// The value must be a valid IPv6 CIDR (e.g. fd97::/64). IPv4 addresses,
	// IPv4-mapped IPv6 addresses, and dual-stack addresses are not permitted.
	// The prefix length must be in the range /0 to /125 inclusive.
	// This field is immutable once set.
	// +kubebuilder:validation:MaxLength=48
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 6", message="Subnet must be in valid IPv6 CIDR format (e.g., fd97::/64)"
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).prefixLength() <= 125", message="subnet must be in the range /0 to /125 inclusive"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="internalTransitSwitchSubnet is immutable"
	// +optional
	InternalTransitSwitchSubnet string `json:"internalTransitSwitchSubnet,omitempty"`
	// internalJoinSubnet is a v6 subnet used internally by ovn-kubernetes in case the
	// default one is being already used by something else. It must not overlap with
	// any other subnet being used by OpenShift or by the node network. The size of the
	// subnet must be larger than the number of nodes.
	// The current default value is fd98::/64.
	// For KubeVirt hosted clusters, if this field is not set, HyperShift will
	// automatically use fd99::/64 to avoid collisions with the management cluster's
	// default join subnet (fd98::/64).
	// The subnet must be large enough to accommodate one IP per node in your cluster.
	// The value must be a valid IPv6 CIDR (e.g. fd98::/64). IPv4 addresses,
	// IPv4-mapped IPv6 addresses, and dual-stack addresses are not permitted.
	// The prefix length must be in the range /0 to /125 inclusive.
	// This field is immutable once set.
	// +kubebuilder:validation:MaxLength=48
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 6", message="Subnet must be in valid IPv6 CIDR format (e.g., fd98::/64)"
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).prefixLength() <= 125", message="subnet must be in the range /0 to /125 inclusive"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="internalJoinSubnet is immutable"
	// +optional
	InternalJoinSubnet string `json:"internalJoinSubnet,omitempty"`
}

// IngressOperatorSpec is the specification of the desired behavior of the Ingress Operator.
type IngressOperatorSpec struct {
	// endpointPublishingStrategy is used to publish the default ingress controller endpoints.
	//
	// The endpoint publishing strategy is determined by the following precedence order:
	// 1. User-specified endpointPublishingStrategy (highest priority) - if this field is set,
	//    it takes precedence over all other configuration methods
	// 2. Platform-specific defaults with annotation overrides - if no user strategy is set,
	//    the platform type determines the default strategy, which can be further modified by:
	//    - hypershift.openshift.io/private-ingress-controller annotation (sets PrivateStrategyType)
	//    - hypershift.openshift.io/ingress-controller-load-balancer-scope annotation (sets LoadBalancerScope)
	// 3. Generic LoadBalancer fallback - if the platform is not recognized, defaults to
	//    LoadBalancerService with External scope
	//
	// Platform-specific defaults when endpointPublishingStrategy is not set:
	// - AWS: LoadBalancerService with External scope (or NLB if configured)
	// - Azure, GCP: LoadBalancerService with External scope
	// - IBMCloud: LoadBalancerService with External scope (or NodePort for UPI)
	// - None: HostNetwork
	// - KubeVirt: NodePortService
	// - OpenStack: LoadBalancerService with External scope and optional FloatingIP
	// - Other platforms: LoadBalancerService with External scope
	//
	// See the OpenShift Ingress Operator EndpointPublishingStrategy type for the full specification:
	// https://github.com/openshift/api/blob/master/operator/v1/types_ingress.go
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Type=object
	EndpointPublishingStrategy *operatorv1.EndpointPublishingStrategy `json:"endpointPublishingStrategy,omitempty"`

	// defaultCertificate is a reference to a secret in the HostedCluster namespace
	// that contains the default certificate served by the default ingress controller.
	// When Routes don't specify their own certificate, defaultCertificate is used.
	//
	// The secret must contain the following keys and data:
	//   tls.crt: certificate file contents
	//   tls.key: key file contents
	//
	// When set, this certificate replaces the auto-generated wildcard certificate
	// that is normally created by the control plane operator. The secret is synced
	// from the HostedCluster namespace to the control plane, and then propagated
	// to the hosted cluster's openshift-ingress namespace.
	//
	// When the referenced secret is updated, the new certificate data is
	// automatically propagated to the hosted cluster.
	//
	// When not set, the control plane operator generates a wildcard certificate
	// signed by the cluster's root CA.
	//
	// Note: a cluster-admin in the hosted cluster can override the default ingress
	// controller's certificate directly. That override takes precedence and the
	// certificate referenced here is no longer served.
	//
	// +optional
	DefaultCertificate IngressDefaultCertificateReference `json:"defaultCertificate,omitzero"`

	// defaultIngressControllerPolicy controls whether HyperShift deploys the
	// default catch-all IngressController in the hosted cluster.
	//
	// When Deployed (the default), HyperShift creates and reconciles the default
	// catch-all IngressController. When None, HyperShift does not create a
	// default IngressController; the Ingress capability must still be enabled
	// for the guest ingress operator to run, and customers can create their own
	// IngressControllers. None does not delete an existing default
	// IngressController.
	//
	// The field is a creation-time decision for the platform that creates the
	// HostedCluster: once the policy is Deployed (or unset), it cannot be
	// changed to None anymore, because the existing default IngressController
	// may already accept customer routes and its reconciliation (including the
	// default certificate) must continue. It may only change from None to
	// Deployed, which deploys the default IngressController if it does not
	// exist yet.
	//
	// +optional
	// +default="Deployed"
	DefaultIngressControllerPolicy DefaultIngressControllerPolicy `json:"defaultIngressControllerPolicy,omitempty"`
}

// DefaultIngressControllerPolicy describes how the default catch-all
// IngressController is managed in the hosted cluster.
// +kubebuilder:validation:Enum=Deployed;None
type DefaultIngressControllerPolicy string

const (
	// DefaultIngressControllerPolicyDeployed means HyperShift creates and
	// reconciles the default catch-all IngressController in the hosted cluster.
	DefaultIngressControllerPolicyDeployed DefaultIngressControllerPolicy = "Deployed"

	// DefaultIngressControllerPolicyNone means HyperShift does not create a
	// default IngressController. The Ingress capability must still be enabled
	// for the guest ingress operator to run; IngressControllers are created by
	// the customer.
	DefaultIngressControllerPolicyNone DefaultIngressControllerPolicy = "None"
)

// IngressDefaultCertificateReference contains a reference to a TLS Secret
// in the HostedCluster namespace used as the default serving certificate
// for the ingress controller.
type IngressDefaultCertificateReference struct {
	// name is the name of the Secret containing tls.crt and tls.key.
	// The Secret must exist in the same namespace as the HostedCluster.
	// name must be a valid DNS subdomain name (RFC 1123): it must contain only
	// lowercase alphanumeric characters, '-' or '.', and start and end with an
	// alphanumeric character.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$')",message="name must be a valid DNS subdomain name: contain no more than 253 characters, contain only lowercase alphanumeric characters, '-' or '.', and start and end with an alphanumeric character"
	Name string `json:"name,omitempty"`
}

// CSIDriverOperatorSpec specifies configuration for the CSI driver operator
// running in the control plane. Platform-specific configuration is nested per platform.
// +kubebuilder:validation:MinProperties=1
type CSIDriverOperatorSpec struct {
	// aws configures the AWS EBS CSI driver.
	// It can only be set when spec.platform.type is AWS.
	//
	// When omitted, no AWS-specific CSI driver configuration is applied and the
	// default StorageClass uses the AWS account's default EBS encryption settings.
	// +optional
	AWS AWSCSIDriverConfig `json:"aws,omitzero"`
}

// AWSCSIDriverConfig specifies configuration for the AWS EBS CSI driver.
// +kubebuilder:validation:MinProperties=1
type AWSCSIDriverConfig struct {
	// initialKMSKeyARN is the ARN of an AWS KMS key used to encrypt volumes
	// created by the default StorageClass. When set, new PersistentVolumes
	// provisioned by the default StorageClass are encrypted with this key
	// instead of the AWS account's default EBS encryption key.
	//
	// When omitted, no KMS key is configured on the default StorageClass and
	// EBS volumes are encrypted with the AWS account's default EBS encryption
	// key.
	//
	// The value may be either the ARN or Alias ARN of a KMS key and must follow
	// the format arn:<partition>:kms:<region>:<account-id>:(key|alias)/<key-id-or-alias>,
	// where <partition> is one of aws, aws-cn, aws-us-gov, aws-iso, aws-iso-b,
	// aws-iso-e, or aws-iso-f; <region> is the AWS region; <account-id> is the
	// 12-digit AWS account identifier; and <key-id-or-alias> is the KMS key ID
	// or alias name. The key must be in the same region as the cluster
	// (spec.platform.aws.region).
	//
	// When set, must be between 1 and 2048 characters.
	//
	// This field can only be set when the HostedCluster is created and is
	// immutable afterwards. Day-2 changes to storage encryption must be made
	// directly on the ClusterCSIDriver resource in the hosted cluster.
	//
	// The IAM role in spec.platform.aws.rolesRef.storageARN must have
	// kms:Decrypt, kms:GenerateDataKeyWithoutPlaintext, and kms:CreateGrant
	// permissions on the specified key.
	//
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="self.matches('^arn:(aws|aws-cn|aws-us-gov|aws-iso|aws-iso-b|aws-iso-e|aws-iso-f):kms:[a-z]([a-z0-9]|-[a-z0-9])*:[0-9]{12}:(key|alias)/.+$')",message="initialKMSKeyARN must be a valid AWS KMS key ARN in the format: arn:<partition>:kms:<region>:<account-id>:(key|alias)/<key-id-or-alias>"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="initialKMSKeyARN is immutable"
	InitialKMSKeyARN string `json:"initialKMSKeyARN,omitempty"`
}
