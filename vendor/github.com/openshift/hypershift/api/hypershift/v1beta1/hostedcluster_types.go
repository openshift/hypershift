package v1beta1

import (
	"fmt"
	"strings"

	hyperconfigv1alpha1 "github.com/openshift/hypershift/api/openshift/config/v1alpha1"
	"github.com/openshift/hypershift/api/util/ipnet"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func init() {
	SchemeBuilder.Register(func(scheme *runtime.Scheme) error {
		scheme.AddKnownTypes(SchemeGroupVersion,
			&HostedCluster{},
			&HostedClusterList{},
		)
		metav1.AddToGroupVersion(scheme, SchemeGroupVersion)

		return nil
	})
}

const (
	// AuditWebhookKubeconfigKey is the key name in the AuditWebhook secret that stores audit webhook kubeconfig
	AuditWebhookKubeconfigKey          = "webhook-kubeconfig"
	DisablePKIReconciliationAnnotation = "hypershift.openshift.io/disable-pki-reconciliation"
	// SkipReleaseImageValidation skips any release validation that the HO version might dictate for any HC and skip min supported version check for NodePools.
	SkipReleaseImageValidation                = "hypershift.openshift.io/skip-release-image-validation"
	IdentityProviderOverridesAnnotationPrefix = "idpoverrides.hypershift.openshift.io/"
	OauthLoginURLOverrideAnnotation           = "oauth.hypershift.openshift.io/login-url-override"
	// HCDestroyGracePeriodAnnotation is an annotation which will delay the removal of the HostedCluster finalizer to allow consumers to read the status of the HostedCluster
	// before the resource goes away. The format of the annotation is a go duration string with a numeric component and unit.
	// sample: hypershift.openshift.io/destroy-grace-period: "600s"
	HCDestroyGracePeriodAnnotation = "hypershift.openshift.io/destroy-grace-period"
	// ControlPlanePriorityClass is for pods in the HyperShift Control Plane that are not API critical but still need elevated priority. E.g Cluster Version Operator.
	ControlPlanePriorityClass = "hypershift.openshift.io/control-plane-priority-class"
	// APICriticalPriorityClass is for pods that are required for API calls and resource admission to succeed. This includes pods like kube-apiserver, aggregated API servers, and webhooks.
	APICriticalPriorityClass = "hypershift.openshift.io/api-critical-priority-class"
	// EtcdPriorityClass is for etcd pods.
	EtcdPriorityClass = "hypershift.openshift.io/etcd-priority-class"
	// KonnectivityServerImageAnnotation is a temporary annotation that allows the specification of the konnectivity server image.
	// This will be removed when Konnectivity is added to the Openshift release payload
	KonnectivityServerImageAnnotation = "hypershift.openshift.io/konnectivity-server-image"
	// KonnectivityAgentImageAnnotation is a temporary annotation that allows the specification of the konnectivity agent image.
	// This will be removed when Konnectivity is added to the Openshift release payload
	KonnectivityAgentImageAnnotation = "hypershift.openshift.io/konnectivity-agent-image"
	// NodePoolHAProxyImageAnnotation can be set on a NodePool to override the HAProxy image
	// used for worker node API server proxy. This takes precedence over the environment
	// variable IMAGE_SHARED_INGRESS_HAPROXY and the default shared ingress image.
	NodePoolHAProxyImageAnnotation = "hypershift.openshift.io/haproxy-image"
	// ControlPlaneOperatorImageAnnotation is an annotation that allows the specification of the control plane operator image.
	// This is used for development and e2e workflows
	ControlPlaneOperatorImageAnnotation = "hypershift.openshift.io/control-plane-operator-image"
	// MultiShardEtcdBackupCapabilityLabel is set to "true" on the
	// HostedControlPlane by the control plane operator when the image actually
	// deployed supports multi-shard etcd backup. The HyperShift operator's etcd
	// backup controller gates multi-shard backup Job creation on it: feature
	// gates control API exposure, but do not prove that a particular (possibly
	// overridden or older) control plane operator image supports the
	// multi-shard backup flags.
	MultiShardEtcdBackupCapabilityLabel = "hypershift.openshift.io/control-plane-operator-supports-multishard-etcd-backup"
	// ControlPlaneOperatorImageLabelsAnnotation is an annotation that allows the specification of the control plane operator image labels.
	// Labels are provided in a comma-delimited format: key=value,key2=value2
	// This is used for development and e2e workflows
	ControlPlaneOperatorImageLabelsAnnotation = "hypershift.openshift.io/control-plane-operator-image-labels"
	// RestartDateAnnotation is a annotation that can be used to trigger a rolling restart of all components managed by hypershift.
	// it is important in some situations like CA rotation where components need to be fully restarted to pick up new CAs. It's also
	// important in some recovery situations where a fresh start of the component helps fix symptoms a user might be experiencing.
	RestartDateAnnotation = "hypershift.openshift.io/restart-date"
	// ReleaseImageAnnotation is an annotation that can be used to see what release image a given deployment is tied to
	ReleaseImageAnnotation = "hypershift.openshift.io/release-image"
	// ClusterAPIManagerImage is an annotation that allows the specification of the cluster api manager image.
	// This is a temporary workaround necessary for compliance reasons on the IBM Cloud side:
	// no images can be pulled from registries outside of IBM Cloud's official regional registries
	ClusterAPIManagerImage = "hypershift.openshift.io/capi-manager-image"
	// ClusterAutoscalerImage is an annotation that allows the specification of the cluster autoscaler image.
	// This is a temporary workaround necessary for compliance reasons on the IBM Cloud side:
	// no images can be pulled from registries outside of IBM Cloud's official regional registries
	ClusterAutoscalerImage = "hypershift.openshift.io/cluster-autoscaler-image"
	// AWSKMSProviderImage is an annotation that allows the specification of the AWS kms provider image.
	// Upstream code located at: https://github.com/kubernetes-sigs/aws-encryption-provider
	AWSKMSProviderImage = "hypershift.openshift.io/aws-kms-provider-image"
	// ManagedAzureResourceIDAnnotation is an annotation set by Cluster Service on the HostedCluster CR
	// containing the Azure resource ID. It is propagated to the hosted control plane namespace.
	// This annotation is consumed by ARO-HCP logging and observability components to correlate the
	// HostedCluster with the corresponding Azure resources.
	ManagedAzureResourceIDAnnotation = "azure.microsoft.com/hcp-cluster-azure-resource-id"
	// IBMCloudKMSProviderImage is an annotation that allows the specification of the IBM Cloud kms provider image.
	IBMCloudKMSProviderImage = "hypershift.openshift.io/ibmcloud-kms-provider-image"
	// PortierisImageAnnotation is an annotation that allows the specification of the portieries component
	// (performs container image verification).
	PortierisImageAnnotation = "hypershift.openshift.io/portieris-image"
	// PrivateIngressControllerAnnotation is an annotation that configures ingress controller with endpoint publishing strategy as Private.
	// This overrides any opinionated strategy set by platform in ReconcileDefaultIngressController.
	// It's used by IBM cloud to support ingress endpoint publishing strategy scope
	// NOTE: We'll expose this in the API if the use case gets generalised.
	PrivateIngressControllerAnnotation = "hypershift.openshift.io/private-ingress-controller"
	// IngressControllerLoadBalancerScope is an annotation that allows the specification of the LoadBalancer scope for ingress controller.
	IngressControllerLoadBalancerScope = "hypershift.openshift.io/ingress-controller-load-balancer-scope"

	// CertifiedOperatorsCatalogImageAnnotation, CommunityOperatorsCatalogImageAnnotation, RedHatMarketplaceCatalogImageAnnotation and RedHatOperatorsCatalogImageAnnotation
	// are annotations that can be used to override the address of the images used for the OLM catalogs if in the `management` OLMCatalogPlacement mode.
	// If used, all of them should be set at the same time referring images only by digest (`...@sha256:<id>`).
	// This will disable the imagestream used to keep the catalog images up to date.
	CertifiedOperatorsCatalogImageAnnotation = "hypershift.openshift.io/certified-operators-catalog-image"
	CommunityOperatorsCatalogImageAnnotation = "hypershift.openshift.io/community-operators-catalog-image"
	RedHatMarketplaceCatalogImageAnnotation  = "hypershift.openshift.io/redhat-marketplace-catalog-image"
	RedHatOperatorsCatalogImageAnnotation    = "hypershift.openshift.io/redhat-operators-catalog-image"

	// OLMCatalogsISRegistryOverridesAnnotation overrides the image registries used for the ImageStream used for the OLM catalogs.
	// It contains the source registry string as a key and the destination registry string as value.
	// Images before being applied are scanned for the source registry string and if found the string is replaced with the destination registry string.
	// Format is: "sr1=dr1,sr2=dr2"
	OLMCatalogsISRegistryOverridesAnnotation = "hypershift.openshift.io/olm-catalogs-is-registry-overrides"

	// ClusterAPIProviderAWSImage overrides the CAPI AWS provider image to use for
	// a HostedControlPlane.
	ClusterAPIProviderAWSImage = "hypershift.openshift.io/capi-provider-aws-image"

	// ClusterAPIKubeVirtProviderImage overrides the CAPI KubeVirt provider image to use for
	// a HostedControlPlane.
	ClusterAPIKubeVirtProviderImage = "hypershift.openshift.io/capi-provider-kubevirt-image"

	// ClusterAPIAgentProviderImage overrides the CAPI Agent provider image to use for
	// a HostedControlPlane.
	ClusterAPIAgentProviderImage = "hypershift.openshift.io/capi-provider-agent-image"

	// ClusterAPIAzureProviderImage overrides the CAPI Azure provider image to use for
	// a HostedControlPlane.
	ClusterAPIAzureProviderImage = "hypershift.openshift.io/capi-provider-azure-image"

	// ClusterAPIPowerVSProviderImage overrides the CAPI PowerVS provider image to use for
	// a HostedControlPlane.
	ClusterAPIPowerVSProviderImage = "hypershift.openshift.io/capi-provider-powervs-image"

	// ClusterAPIOpenStackProviderImage overrides the CAPI OpenStack provider image to use for
	// a HostedControlPlane.
	ClusterAPIOpenStackProviderImage = "hypershift.openshift.io/capi-provider-openstack-image"

	// ClusterAPIGCPProviderImage overrides the CAPI GCP provider image to use for
	// a HostedControlPlane.
	ClusterAPIGCPProviderImage = "hypershift.openshift.io/capi-provider-gcp-image"

	// OpenStackResourceControllerImage overrides the ORC image to use for a HostedControlPlane.
	OpenStackResourceControllerImage = "hypershift.openshift.io/orc-image"

	// AESCBCKeySecretKey defines the Kubernetes secret key name that contains the aescbc encryption key
	// in the AESCBC secret encryption strategy
	AESCBCKeySecretKey = "key"
	// IBMCloudIAMAPIKeySecretKey defines the Kubernetes secret key name that contains
	// the customer IBMCloud apikey in the unmanaged authentication strategy for IBMCloud KMS secret encryption
	IBMCloudIAMAPIKeySecretKey = "iam_apikey"
	// AWSCredentialsFileSecretKey defines the Kubernetes secret key name that contains
	// the customer AWS credentials in the unmanaged authentication strategy for AWS KMS secret encryption
	AWSCredentialsFileSecretKey = "credentials"
	// ControlPlaneComponentLabel identifies a resource as belonging to a hosted control plane.
	ControlPlaneComponentLabel = "hypershift.openshift.io/control-plane-component"

	// OperatorComponent identifies a component as belonging to the operator.
	OperatorComponent = "hypershift.openshift.io/operator-component"
	// MachineApproverImage is an annotation that allows the specification of the machine approver image.
	// This is a temporary workaround necessary for compliance reasons on the IBM Cloud side:
	// no images can be pulled from registries outside of IBM Cloud's official regional registries
	MachineApproverImage = "hypershift.openshift.io/machine-approver-image"

	// ExternalDNSHostnameAnnotation is the annotation external-dns uses to register DNS name for different HCP services.
	ExternalDNSHostnameAnnotation = "external-dns.alpha.kubernetes.io/hostname"

	// ForceUpgradeToAnnotation is the annotation that forces HostedCluster upgrade even if the underlying ClusterVersion
	// is reporting it is not Upgradeable.  The annotation value must be set to the release image being forced.
	ForceUpgradeToAnnotation = "hypershift.openshift.io/force-upgrade-to"

	// ServiceAccountSigningKeySecretKey is the name of the secret key that should contain the service account signing
	// key if specified.
	ServiceAccountSigningKeySecretKey = "key"

	// ServiceAccountOldPublicKeySecretKey is the name of the secret key that should contain the old service account public
	// key if specified.
	ServiceAccountOldPublicKeySecretKey = "old-key.pub"

	// DisableProfilingAnnotation is the annotation that allows disabling profiling for control plane components.
	// Any components specified in this list will have profiling disabled. Profiling is disabled by default for etcd and konnectivity.
	// Components this annotation can apply to: kube-scheduler, kube-controller-manager, kube-apiserver.
	DisableProfilingAnnotation = "hypershift.openshift.io/disable-profiling"

	// CleanupCloudResourcesAnnotation is an annotation that indicates whether a guest cluster's resources should be
	// removed when deleting the corresponding HostedCluster. If set to "true", resources created on the cloud provider during the life
	// of the cluster will be removed, including image registry storage, ingress dns records, load balancers, and persistent storage.
	CleanupCloudResourcesAnnotation = "hypershift.openshift.io/cleanup-cloud-resources"

	// ResourceRequestOverrideAnnotationPrefix is a prefix for an annotation to override resource requests for a particular deployment/container
	// in a hosted control plane. The format of the annotation is:
	// resource-request-override.hypershift.openshift.io/[deployment-name].[container-name]: [resource-type-1]=[value1],[resource-type-2]=[value2],...
	// For example, to override the memory and cpu request for the Kubernetes APIServer:
	// resource-request-override.hypershift.openshift.io/kube-apiserver.kube-apiserver: memory=3Gi,cpu=2000m
	ResourceRequestOverrideAnnotationPrefix = "resource-request-override.hypershift.openshift.io"

	// LimitedSupportLabel is a label that can be used by consumers to indicate
	// a cluster is somehow out of regular support policy.
	// https://docs.openshift.com/rosa/rosa_architecture/rosa_policy_service_definition/rosa-service-definition.html#rosa-limited-support_rosa-service-definition.
	LimitedSupportLabel = "api.openshift.com/limited-support"

	// SilenceClusterAlertsLabel  is a label that can be used by consumers to indicate
	// alerts from a cluster can be silenced or ignored
	SilenceClusterAlertsLabel = "hypershift.openshift.io/silence-cluster-alerts"

	// KubeVirtInfraCredentialsSecretName is a name of the secret in the hosted control plane namespace containing the kubeconfig
	// of an external infrastructure cluster for kubevirt provider
	KubeVirtInfraCredentialsSecretName = "kubevirt-infra-credentials"

	// InfraIDLabel is a label that indicates the hosted cluster's infra id
	// that the resource is associated with.
	InfraIDLabel = "hypershift.openshift.io/infra-id"

	// NodePoolNameLabel is a label that indicates the name of the node pool
	// a resource is associated with
	NodePoolNameLabel = "hypershift.openshift.io/nodepool-name"

	// RouteVisibilityLabel is a label that can be used by external-dns to filter routes
	// it should not consider for name registration
	RouteVisibilityLabel = "hypershift.openshift.io/route-visibility"

	// RouteVisibilityPrivate is a value for RouteVisibilityLabel that will result
	// in the labeled route being ignored by external-dns
	RouteVisibilityPrivate = "private"

	// AllowUnsupportedKubeVirtRHCOSVariantsAnnotation allows a NodePool to use image sources
	// other than the official rhcos kubevirt variant, such as the openstack variant. This
	// allows the creation of guest clusters <= 4.13, which are before the rhcos kubevirt
	// variant was released.
	AllowUnsupportedKubeVirtRHCOSVariantsAnnotation = "hypershift.openshift.io/allow-unsupported-kubevirt-rhcos-variants"

	// ImageOverridesAnnotation is passed as a flag to the CPO to allow overriding release images.
	// The format of the annotation value is a comma-separated list of image=ref pairs like:
	// cluster-network-operator=example.com/cno:latest,ovn-kubernetes=example.com/ovnkube:latest
	ImageOverridesAnnotation = "hypershift.openshift.io/image-overrides"

	// EnsureExistsPullSecretReconciliation enables a reconciliation behavior on in cluster pull secret
	// resources that enables user modifications to the resources while ensuring they do exist. This
	// allows users to execute workflows like disabling insights operator
	EnsureExistsPullSecretReconciliation = "hypershift.openshift.io/ensureexists-pullsecret-reconcile"

	// HostedClusterLabel is used as a label on nodes that are dedicated to a specific hosted cluster
	HostedClusterLabel = "hypershift.openshift.io/cluster"

	// RequestServingComponentLabel is used as a label on pods and nodes for dedicated serving components.
	RequestServingComponentLabel = "hypershift.openshift.io/request-serving-component"

	// TopologyAnnotation indicates the type of topology that should take effect for the
	// hosted cluster's control plane workloads. Currently the only value supported is "dedicated-request-serving-components".
	// We implicitly support shared and dedicated.
	TopologyAnnotation = "hypershift.openshift.io/topology"

	// HostedClusterScheduledAnnotation indicates that a hosted cluster with dedicated request serving components
	// has been assigned dedicated nodes. If not present, the hosted cluster needs scheduling.
	HostedClusterScheduledAnnotation = "hypershift.openshift.io/cluster-scheduled"

	// DedicatedRequestServingComponentsTopology indicates that control plane request serving
	// components should be scheduled on dedicated nodes in the management cluster.
	DedicatedRequestServingComponentsTopology = "dedicated-request-serving-components"

	// RequestServingNodeAdditionalSelectorAnnotation is used to specify an additional node selector for
	// request serving nodes. The value is a comma-separated list of key=value pairs.
	RequestServingNodeAdditionalSelectorAnnotation = "hypershift.openshift.io/request-serving-node-additional-selector"

	// DisableMachineManagement Disable deployments related to machine management that includes cluster-api, cluster-autoscaler, machine-approver.
	DisableMachineManagement = "hypershift.openshift.io/disable-machine-management"

	// AllowGuestWebhooksServiceLabel marks a service deployed in the control plane as a valid target
	// for validating/mutating webhooks running in the guest cluster.
	AllowGuestWebhooksServiceLabel = "hypershift.openshift.io/allow-guest-webhooks"

	// PodSecurityAdmissionLabelOverrideAnnotation allows overriding the pod security admission label on
	// hosted control plane namespacces. The default is 'Restricted'. Valid values are 'Restricted', 'Baseline', or 'Privileged'
	// See https://github.com/openshift/enhancements/blob/master/enhancements/authentication/pod-security-admission.md
	PodSecurityAdmissionLabelOverrideAnnotation = "hypershift.openshift.io/pod-security-admission-label-override"

	// DisableMonitoringServices introduces an option to disable monitor services IBM Cloud do not use.
	DisableMonitoringServices = "hypershift.openshift.io/disable-monitoring-services"

	// EnableMetricsForwarding enables metrics forwarding from the management cluster to hosted clusters.
	// When present, components like the endpoint-resolver and metrics-proxy will be deployed.
	// Deprecated: Use spec.monitoring.metricsForwarding instead. This annotation is preserved
	// for backward compatibility and will be honored when spec.monitoring is not set.
	EnableMetricsForwarding = "hypershift.openshift.io/enable-metrics-forwarding"

	// JSONPatchAnnotation allow modifying the kubevirt VM template using jsonpatch
	JSONPatchAnnotation = "hypershift.openshift.io/kubevirt-vm-jsonpatch"

	// KubeAPIServerGOGCAnnotation allows modifying the kube-apiserver GOGC environment variable to impact how often
	// the GO garbage collector runs. This can be used to reduce the memory footprint of the kube-apiserver.
	KubeAPIServerGOGCAnnotation = "hypershift.openshift.io/kube-apiserver-gogc"

	// KubeAPIServerGOMemoryLimitAnnotation allows modifying the kube-apiserver GOMEMLIMIT environment variable to increase
	// the frequency of memory collection when memory used rises above a particular threshold. This can be used to reduce
	// the memory footprint of the kube-apiserver during upgrades.
	KubeAPIServerGOMemoryLimitAnnotation = "hypershift.openshift.io/kube-apiserver-gomemlimit"

	// KubeAPIServerMaximumRequestsInFlight allows overriding the default value for the kube-apiserver max-requests-inflight
	// flag. This allows controlling how many concurrent requests can be handled by the Kube API server at any given time.
	KubeAPIServerMaximumRequestsInFlight = "hypershift.openshift.io/kube-apiserver-max-requests-inflight"

	// KubeAPIServerMaximumMutatingRequestsInFlight allows overring the default value for the kube-apiserver max-mutating-requests-inflight
	// flag. This allows controlling how many mutating concurrent requests can be handled by the Kube API server at any given time.
	KubeAPIServerMaximumMutatingRequestsInFlight = "hypershift.openshift.io/kube-apiserver-max-mutating-requests-inflight"

	// AWSLoadBalancerSubnetsAnnotation allows specifying the subnets to use for control plane load balancers
	// in the AWS platform. These subnets only apply to private load balancers.
	// Deprecated: Subnets should not be specified for the private load balancer. This results in
	// private link creation failures. The annotation has no effect.
	AWSLoadBalancerSubnetsAnnotation = "hypershift.openshift.io/aws-load-balancer-subnets"

	// AWSLoadBalancerTargetNodesAnnotation allows specifying label selectors to choose target nodes for
	// control plane load balancers in the AWS platform.
	AWSLoadBalancerTargetNodesAnnotation = "hypershift.openshift.io/aws-load-balancer-target-node-labels"

	// AWSLoadBalancerHealthProbeModeAnnotation allows overriding the health probe mode for AWS load balancers.
	// Valid values are "Shared" or "ServiceNodePort".
	// When set to "Shared", all services on the cluster that use a LoadBalancer share a single health probe (default).
	// When set to "ServiceNodePort", each service gets its own dedicated health probe.
	AWSLoadBalancerHealthProbeModeAnnotation = "hypershift.openshift.io/aws-load-balancer-health-probe-mode"

	// SharedLoadBalancerHealthProbePathAnnotation allows overriding the health probe path for shared load balancers.
	// This annotation applies to both AWS and Azure platforms.
	// For AWS, this annotation only takes effect when aws-load-balancer-health-probe-mode is set to "Shared".
	// For Azure, this annotation only takes effect when azure-load-balancer-health-probe-mode is set to "shared".
	// The default value is "/healthz".
	SharedLoadBalancerHealthProbePathAnnotation = "hypershift.openshift.io/shared-load-balancer-health-probe-path"

	// SharedLoadBalancerHealthProbePortAnnotation allows overriding the health probe port for shared load balancers.
	// This annotation applies to both AWS and Azure platforms.
	// For AWS, this annotation only takes effect when aws-load-balancer-health-probe-mode is set to "Shared".
	// For Azure, this annotation only takes effect when azure-load-balancer-health-probe-mode is set to "shared".
	// The value must be a valid port number (1-65535). The default value is 10256.
	SharedLoadBalancerHealthProbePortAnnotation = "hypershift.openshift.io/shared-load-balancer-health-probe-port"

	// AzureLoadBalancerHealthProbeModeAnnotation allows overriding the health probe mode for Azure load balancers.
	// Valid values are "shared" or "servicenodeport".
	// When set to "shared", all services on the cluster that use a LoadBalancer share a single health probe (default).
	// When set to "servicenodeport", each service gets its own dedicated health probe.
	AzureLoadBalancerHealthProbeModeAnnotation = "hypershift.openshift.io/azure-load-balancer-health-probe-mode"

	// DisableClusterAutoscalerAnnotation allows disabling the cluster autoscaler for a hosted cluster.
	// This annotation is only set by the hypershift-operator on HosterControlPlanes.
	// It is not set by the end-user.
	DisableClusterAutoscalerAnnotation = "hypershift.openshift.io/disable-cluster-autoscaler"

	// DisableAWSNodeTerminationHandlerAnnotation allows disabling the AWS Node Termination Handler for a hosted cluster.
	// This annotation is only set by the hypershift-operator on HostedControlPlanes.
	// It is not set by the end-user.
	DisableAWSNodeTerminationHandlerAnnotation = "hypershift.openshift.io/disable-aws-node-termination-handler"

	// AroHCP represents the ARO HCP managed service offering
	AroHCP = "ARO-HCP"

	// HostedClusterSizeLabel is a label on HostedClusters indicating a size based on the number of nodes.
	HostedClusterSizeLabel = "hypershift.openshift.io/hosted-cluster-size"

	// NodeSizeLabel is a label on nodes used to match cluster size to a node size.
	NodeSizeLabel = "hypershift.openshift.io/cluster-size"

	// ManagementPlatformAnnotation specifies the infrastructure platform of the underlying management cluster
	ManagementPlatformAnnotation = "hypershift.openshift.io/management-platform"

	// MachineHealthCheckTimeoutAnnotation allows overriding the default machine health check timeout for
	// nodepools. The annotation can be set in either the HostedCluster or the NodePool. If set on both, the
	// one on the NodePool takes precedence. The value is a go duration string with a number and a unit (ie. 8m, 1h, etc)
	MachineHealthCheckTimeoutAnnotation = "hypershift.openshift.io/machine-health-check-timeout"

	// MachineHealthCheckNodeStartupTimeoutAnnotation allows overriding the default machine health check timeout for
	// node startup on nodepools. The annotation can be set in either the HostedCluster or the NodePool. If set on both, the
	// one on the NodePool takes precedence. The value is a go duration string with a number and a unit (ie. 8m, 1h, etc)
	MachineHealthCheckNodeStartupTimeoutAnnotation = "hypershift.openshift.io/machine-health-check-node-startup-timeout"

	// MachineHealthCheckMaxUnhealthyAnnotation allows overriding the max unhealthy value of the machine
	// health check created for a NodePool. The annotation can be set in either the HostedCluster or the NodePool.
	// If set on both, the one on the NodePool takes precedence. The value can be a number or a percentage value.
	MachineHealthCheckMaxUnhealthyAnnotation = "hypershift.openshift.io/machine-health-check-max-unhealthy"

	// ClusterSizeOverrideAnnotation allows overriding the value of the size label regardless of the number
	// of workers associated with the HostedCluster. The value should be the desired size label.
	ClusterSizeOverrideAnnotation = "hypershift.openshift.io/cluster-size-override"

	// ResourceBasedControlPlaneAutoscalingAnnotation, if "true", enables setting the size label of a cluster based on actual Kube API server
	// resource usage as opposed to node count of the cluster. It only takes effect if size tagging is enabled.
	ResourceBasedControlPlaneAutoscalingAnnotation = "hypershift.openshift.io/resource-based-cp-auto-scaling"

	// RecommendedClusterSizeAnnotation is the annotation used by the control plane autoscaler to recommend a size
	// for the hosted cluster.
	RecommendedClusterSizeAnnotation = "hypershift.openshift.io/recommended-cluster-size"

	// KubeAPIServerVerbosityLevelAnnotation allows specifying the log verbosity of kube-apiserver.
	// Deprecated: Use spec.operatorConfiguration.kubeAPIServer.logLevel instead.
	// When both are set, the OperatorConfiguration field takes precedence.
	// This annotation will be removed in a future release.
	KubeAPIServerVerbosityLevelAnnotation = "hypershift.openshift.io/kube-apiserver-verbosity-level"

	// NodePoolSupportsKubevirtTopologySpreadConstraintsAnnotation indicates if the NodePool currently supports
	// using TopologySpreadConstraints on the KubeVirt VMs.
	//
	// Newer versions of the NodePool controller transitioned to spreading VMs across the cluster
	// using TopologySpreadConstraints instead of Pod Anti-Affinity. When the new controller interacts
	// with a older NodePool that was previously using pod anti-affinity, we don't want to immediately
	// start using TopologySpreadConstraints because it will cause the MachineSet controller to update
	// and replace all existing VMs. For example, it would be unexpected for a user to update the
	// NodePool controller and for that to trigger a rolling update of all KubeVirt VMs.
	//
	// This annotation signals to the NodePool controller that it is safe to use TopologySpreadConstraints on a NodePool
	// without triggering an unexpected update of KubeVirt VMs.
	NodePoolSupportsKubevirtTopologySpreadConstraintsAnnotation = "hypershift.openshift.io/nodepool-supports-kubevirt-topology-spread-constraints"

	// NodePoolSupportsKubevirtArchitectureAnnotation indicates that it is safe to set the VMI
	// Architecture field and inject the kubernetes.io/arch NodeSelector on KubeVirt VMs in
	// this NodePool without triggering an unexpected fleet-wide rolling update.
	//
	// Because nodePool.Spec.Arch has +kubebuilder:default:=amd64, every existing NodePool
	// already carries Arch="amd64". Setting Architecture="amd64" on the VMI spec changes the
	// JSON-serialised KubevirtMachineTemplateSpec, which changes the hash-derived template name
	// and causes CAPI to replace all VMs — identical in impact to the TopologySpreadConstraints
	// migration. The annotation is only set for new NodePools or NodePools already undergoing a
	// version update, so idle existing NodePools are never unexpectedly disrupted.
	NodePoolSupportsKubevirtArchitectureAnnotation = "hypershift.openshift.io/nodepool-supports-kubevirt-architecture"

	// IsKubeVirtRHCOSVolumeLabelName labels rhcos DataVolumes and PVCs, to be able to filter them, e.g. for backup
	IsKubeVirtRHCOSVolumeLabelName = "hypershift.openshift.io/is-kubevirt-rhcos"

	// SkipControlPlaneNamespaceDeletionAnnotation tells the the hosted cluster controller not to delete the hosted control plane
	// namespace during hosted cluster deletion when this annotation is set to the value "true".
	SkipControlPlaneNamespaceDeletionAnnotation = "hypershift.openshift.io/skip-delete-hosted-controlplane-namespace"

	// GCPFirewallSkipDeletionAnnotation is a manual escape hatch for the GCP worker
	// firewall rule finalizer. If GCP Workload Identity Federation credentials
	// never become available, the control-plane-operator cannot even check
	// whether the managed rule exists, so it retains the HCP finalizer and
	// retries indefinitely. Set this annotation to "true" only after manually
	// confirming (e.g. via gcloud) that no stale rule is left behind in the
	// project, to let deletion proceed anyway.
	GCPFirewallSkipDeletionAnnotation = "hypershift.openshift.io/skip-gcp-firewall-rule-cleanup"

	// GCPFirewallRuleProvisioningAttemptedAnnotation is durable evidence, persisted
	// before the control-plane-operator mutates GCP, that a managed worker firewall
	// rule creation was attempted. The control-plane-operator sets it to "true"
	// immediately before its first InsertFirewall call and only proceeds with the
	// create once the write succeeds. Its absence therefore proves no rule was
	// ever created, which lets deletion safely skip cleanup even when WIF
	// credentials are unavailable (the rule's existence cannot be checked). Its
	// presence means a rule may exist, so deletion retains the HCP finalizer until
	// the rule is confirmed gone. It records an attempt, not confirmed existence: a
	// create that is attempted but fails still sets it, which is deliberately
	// conservative (it can over-retain the finalizer but can never leak a rule).
	GCPFirewallRuleProvisioningAttemptedAnnotation = "hypershift.openshift.io/gcp-firewall-rule-provisioning-attempted"

	// DisableIgnitionServerAnnotation controls skipping of the ignition server deployment.
	DisableIgnitionServerAnnotation = "hypershift.openshift.io/disable-ignition-server"

	// KubeAPIServerGoAwayChance allows the --goaway-chance parameter of the kube-apiserver to be overridden from its default of 0
	KubeAPIServerGoAwayChance = "hypershift.openshift.io/kube-apiserver-goaway-chance"

	// KubeAPIServerServiceAccountTokenMaxExpiration allows setting the maximum expiration duration
	// for service account tokens issued by the kube-apiserver. This is useful during service account
	// signing key rotation to enforce a limited token lifetime, ensuring tokens are re-issued with
	// the new signing key. The value must be a valid Go duration string (e.g., "24h", "168h", "720h").
	// Minimum value is 600s (10 minutes) per Kubernetes requirements.
	KubeAPIServerServiceAccountTokenMaxExpiration = "hypershift.openshift.io/kube-apiserver-service-account-token-max-expiration"

	// AWSMachinePublicIPs, if set to "true", results in an AWS machine template that creates machines with public IPs
	// WARNING: This option is for development and testing purposes only
	AWSMachinePublicIPs = "hypershift.openshift.io/aws-machine-public-ips"

	// AWSKarpenterDefaultInstanceProfile specifies the default IAM instance profile
	// for EC2 instances created by Karpenter. This will be set directly on the
	// EC2NodeClass. The instance profile must already exist in AWS.
	// This is platform-controlled and bypasses OpenshiftEC2NodeClass.
	AWSKarpenterDefaultInstanceProfile = "hypershift.openshift.io/aws-karpenter-default-instance-profile"

	// HostedClusterRestoredFromBackupAnnotation is set to true when the HostedCluster is restored from a backup using Hypershift
	// OADP plugin. This annotation is set by the Hypershift OADP plugin during the Backup/Restore process. The annotation will trigger
	// a process to check if the different components in the DataPlane are working as expected. Checks:
	// - Validates the monitoring stack is properly working after restoration, if not HCCO will restart the prometheus-k8s pods.
	HostedClusterRestoredFromBackupAnnotation = "hypershift.openshift.io/restored-from-backup"

	// HostedClusterSourcedAnnotation is set to true on Secret and ConfigMap resources to designate them as
	// hosted-cluster-sourced resources. This means that the hosted cluster version of these resources is the source of
	// truth and the management cluster version will be just empty resources that have this annotation. This is useful
	// to enable day-two configuration use cases where such resources are expected to be provided by the end-user after
	// the cluster creation, and, due to certain restrictions, those resources include sensitive data that can't live
	// on the control-plane. Setting this annotation will instruct HyperShift to skip creating this resource on the hosted
	// cluster and to not override any changes done later on the hosted cluster version of this resource.
	//
	// This annotation can only be set on empty resources and currently it's only honored when set on secrets that are
	// referenced in the HostedCluster `spec.configuration.authentication.oidcProviders[*].oidcClients[*].clientSecret`
	// and only for the ARO-HCP platform.
	HostedClusterSourcedAnnotation = "hypershift.openshift.io/hosted-cluster-sourced"

	// SkipKASCertificateConflicSANValidation allows skipping the validation of the KAS certificate SANs so they do not conflict with ServicePublishingStrategy Hostname.
	// This annotation is useful as a escape hatch, that IBM could use.
	SkipKASConflicSANValidation = "hypershift.openshift.io/skip-kas-conflict-san-validation"

	// SwiftPodNetworkInstanceAnnotation indicates that Swift networking is enabled for the HostedCluster.
	// This is used by ARO. The value of this annotation is the name of the Swift pod network instance to be attached to the router pods.
	// We still support absence of this annotation in ARO to keep CI working until swift is available there.
	SwiftPodNetworkInstanceAnnotation = "hypershift.openshift.io/swift-pod-network-instance"
)

// RetentionPolicy defines the policy for handling resources associated with a cluster when the cluster is deleted.
//
// +kubebuilder:validation:Enum:=Orphan;Prune
type RetentionPolicy string

const (
	// OrphanRetentionPolicy will keep the resources associated with the cluster
	// when the cluster is deleted.
	OrphanRetentionPolicy RetentionPolicy = "Orphan"

	// PruneRetentionPolicy will delete the resources associated with the cluster
	// when the cluster is deleted.
	PruneRetentionPolicy RetentionPolicy = "Prune"
)

// +kubebuilder:validation:Enum=ImageRegistry;openshift-samples;Insights;baremetal;Console;NodeTuning;Ingress
type OptionalCapability string

const ImageRegistryCapability OptionalCapability = OptionalCapability(configv1.ClusterVersionCapabilityImageRegistry)
const OpenShiftSamplesCapability OptionalCapability = OptionalCapability(configv1.ClusterVersionCapabilityOpenShiftSamples)
const InsightsCapability OptionalCapability = OptionalCapability(configv1.ClusterVersionCapabilityInsights)
const BaremetalCapability OptionalCapability = OptionalCapability(configv1.ClusterVersionCapabilityBaremetal)
const ConsoleCapability OptionalCapability = OptionalCapability(configv1.ClusterVersionCapabilityConsole)
const NodeTuningCapability OptionalCapability = OptionalCapability(configv1.ClusterVersionCapabilityNodeTuning)
const IngressCapability OptionalCapability = OptionalCapability(configv1.ClusterVersionCapabilityIngress)

// capabilities allows enabling or disabling optional components at install time.
// When this is not supplied, the cluster will use the DefaultCapabilitySet defined for the respective
// OpenShift version, minus the baremetal capability.
// Once set, it cannot be changed.
//
// +kubebuilder:validation:XValidation:rule="has(self.enabled) && has(self.disabled) ? self.enabled.all(e, !(e in self.disabled)) : true", message="Capabilities can not be both enabled and disabled at once."
type Capabilities struct {
	// enabled when specified, explicitly enables the specified capabilitíes on the hosted cluster.
	// Once set, this field cannot be changed.
	//
	// +listType=atomic
	// +immutable
	// +optional
	// +kubebuilder:validation:MaxItems=25
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="Enabled is immutable. Changes might result in unpredictable and disruptive behavior."
	Enabled []OptionalCapability `json:"enabled,omitempty"`

	// TODO: Remove the validation that requires the Ingress capability to be disabled only when Console is also disabled, once OCPBUGS-58422 is resolved by the console team

	// disabled when specified, explicitly disables the specified capabilitíes on the hosted cluster.
	// Once set, this field cannot be changed.
	//
	// Note: Disabling 'openshift-samples','Insights', 'Console', 'NodeTuning', 'Ingress' are only supported in OpenShift versions 4.20 and above.
	//
	// +listType=atomic
	// +immutable
	// +optional
	// +kubebuilder:validation:MaxItems=25
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="Disabled is immutable. Changes might result in unpredictable and disruptive behavior."
	// +kubebuilder:validation:XValidation:rule="!self.exists(cap, cap == 'Ingress') || self.exists(cap, cap == 'Console')",message="Ingress capability can only be disabled if Console capability is also disabled"
	Disabled []OptionalCapability `json:"disabled,omitempty"`
}

// HostedClusterSpec is the desired behavior of a HostedCluster.

// +kubebuilder:validation:XValidation:rule="self.platform.type == 'IBMCloud' ? size(self.services) >= 3 : size(self.services) >= 4",message="spec.services in body should have at least 4 items or 3 for IBMCloud"
// +kubebuilder:validation:XValidation:rule=`self.platform.type != "IBMCloud" ? self.services == oldSelf.services : true`, message="Services is immutable. Changes might result in unpredictable and disruptive behavior."
// +kubebuilder:validation:XValidation:rule=`self.platform.type != "Azure" || self.platform.?azure.azureAuthenticationConfig.azureAuthenticationConfigType.orValue("") == "WorkloadIdentities" || self.services.exists(s, s.service == "OAuthServer" && s.servicePublishingStrategy.type == "Route")`,message="Azure managed platform (ARO HCP) requires OAuthServer to use Route"
// +kubebuilder:validation:XValidation:rule=`self.platform.type != "Azure" || self.platform.?azure.azureAuthenticationConfig.azureAuthenticationConfigType.orValue("") != "WorkloadIdentities" || self.services.exists(s, s.service == "OAuthServer" && (s.servicePublishingStrategy.type == "Route" || s.servicePublishingStrategy.type == "LoadBalancer"))`,message="Self-managed Azure requires OAuthServer to use Route or LoadBalancer"
// +kubebuilder:validation:XValidation:rule=`self.platform.type == "Azure" ? self.services.exists(s, s.service == "Konnectivity" && s.servicePublishingStrategy.type == "Route") : true`,message="Azure platform requires Konnectivity to use Route service publishing strategy"
// +kubebuilder:validation:XValidation:rule=`self.platform.type == "Azure" ? self.services.exists(s, s.service == "Ignition" && s.servicePublishingStrategy.type == "Route") : true`,message="Azure platform requires Ignition to use Route service publishing strategy"
// +kubebuilder:validation:XValidation:rule=`has(self.issuerURL) || !has(self.serviceAccountSigningKey)`,message="If serviceAccountSigningKey is set, issuerURL must be set"
// +kubebuilder:validation:XValidation:rule=`!self.services.exists(s, s.service == 'APIServer' && has(s.servicePublishingStrategy.loadBalancer) && s.servicePublishingStrategy.loadBalancer.hostname != "" && has(self.configuration) && has(self.configuration.apiServer) && has(self.configuration.apiServer.servingCerts) && has(self.configuration.apiServer.servingCerts.namedCertificates) && self.configuration.apiServer.servingCerts.namedCertificates.exists(cert, has(cert.names) && cert.names.exists(n, n == s.servicePublishingStrategy.loadBalancer.hostname)))`, message="APIServer loadBalancer hostname cannot be in ClusterConfiguration.apiserver.servingCerts.namedCertificates[]"
// +kubebuilder:validation:XValidation:rule="!has(self.operatorConfiguration) || !has(self.operatorConfiguration.clusterNetworkOperator) || !has(self.operatorConfiguration.clusterNetworkOperator.disableMultiNetwork) || !self.operatorConfiguration.clusterNetworkOperator.disableMultiNetwork || self.networking.networkType == 'Other'",message="disableMultiNetwork can only be set to true when networkType is 'Other'"
// +kubebuilder:validation:XValidation:rule="self.networking.networkType == 'OVNKubernetes' || !has(self.operatorConfiguration) || !has(self.operatorConfiguration.clusterNetworkOperator) || !has(self.operatorConfiguration.clusterNetworkOperator.ovnKubernetesConfig)", message="ovnKubernetesConfig is forbidden when networkType is not OVNKubernetes"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.secretEncryption) || has(self.secretEncryption)",message="secretEncryption cannot be removed once configured"
// +kubebuilder:validation:XValidation:rule="self.?operatorConfiguration.?csiDriverOperator.?aws.?initialKMSKeyARN.hasValue() == oldSelf.?operatorConfiguration.?csiDriverOperator.?aws.?initialKMSKeyARN.hasValue()",message="initialKMSKeyARN can only be set when the HostedCluster is created and cannot be added or removed afterwards"
// +kubebuilder:validation:XValidation:rule="!self.?operatorConfiguration.?csiDriverOperator.?aws.hasValue() || self.platform.type == 'AWS'",message="csiDriverOperator.aws can only be set when platform.type is AWS"
// +kubebuilder:validation:XValidation:rule="!self.?operatorConfiguration.?csiDriverOperator.?aws.?initialKMSKeyARN.hasValue() || !has(self.platform.aws) || self.operatorConfiguration.csiDriverOperator.aws.initialKMSKeyARN.split(':').size() < 4 || self.operatorConfiguration.csiDriverOperator.aws.initialKMSKeyARN.split(':')[3] == self.platform.aws.region",message="initialKMSKeyARN must be in the same region as the cluster (platform.aws.region)"
type HostedClusterSpec struct {
	// release specifies the desired OCP release payload for all the hosted cluster components.
	// This includes those components running management side like the Kube API Server and the CVO but also the operands which land in the hosted cluster data plane like the ingress controller, ovn agents, etc.
	// The maximum and minimum supported release versions are determined by the running Hypersfhit Operator.
	// Attempting to use an unsupported version will result in the HostedCluster being degraded and the validateReleaseImage condition being false.
	// Attempting to use a release with a skew against a NodePool release bigger than N-3 for the y-stream will result in leaving the NodePool in an unsupported state.
	// Changing this field will trigger a rollout of the control plane components.
	// The behavior of the rollout will be driven by the ControllerAvailabilityPolicy and InfrastructureAvailabilityPolicy for PDBs and maxUnavailable and surce policies.
	// +required
	Release Release `json:"release"`

	// controlPlaneRelease is like spec.release but only for the components running on the management cluster.
	// This excludes any operand which will land in the hosted cluster data plane.
	// It is useful when you need to apply patch management side like a CVE, transparently for the hosted cluster.
	// Version input for this field is free, no validation is performed against spec.release or maximum and minimum is performed.
	// If defined, it will dicate the version of the components running management side, while spec.release will dictate the version of the components landing in the hosted cluster data plane.
	// If not defined, spec.release is used for both.
	// Changing this field will trigger a rollout of the control plane.
	// The behavior of the rollout will be driven by the ControllerAvailabilityPolicy and InfrastructureAvailabilityPolicy for PDBs and maxUnavailable and surce policies.
	// +optional
	ControlPlaneRelease *Release `json:"controlPlaneRelease,omitempty"`

	// clusterID uniquely identifies this cluster. This is expected to be an RFC4122 UUID value (xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx in hexadecimal digits).
	// As with a Kubernetes metadata.uid, this ID uniquely identifies this cluster in space and time.
	// This value identifies the cluster in metrics pushed to telemetry and metrics produced by the control plane operators.
	// If a value is not specified, a random clusterID will be generated and set by the controller.
	// Once set, this value is immutable.
	// +kubebuilder:validation:XValidation:rule="self.matches('[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}')",message="clusterID must be an RFC4122 UUID value (xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx in hexadecimal digits)"
	// +kubebuilder:validation:XValidation:rule=`oldSelf == "" || self == oldSelf`, message="clusterID is immutable"
	// +kubebuilder:validation:MaxLength=36
	// +kubebuilder:validation:MinLength=36
	// +optional
	ClusterID string `json:"clusterID,omitempty"`

	// infraID is a globally unique identifier for the cluster.
	// It must consist of lowercase alphanumeric characters and hyphens ('-') only, and start and end with an alphanumeric character.
	// It must be no more than 253 characters in length.
	// This identifier will be used to associate various cloud resources with the HostedCluster and its associated NodePools.
	// infraID is used to compute and tag created resources with "kubernetes.io/cluster/"+hcluster.Spec.InfraID which has contractual meaning for the cloud provider implementations.
	// If a value is not specified, a random infraID will be generated and set by the controller.
	// Once set, this value is immutable.
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="infraID must consist of lowercase alphanumeric characters or '-', start and end with an alphanumeric character, and be between 1 and 253 characters"
	// +kubebuilder:validation:XValidation:rule=`oldSelf == "" || self == oldSelf`, message="infraID is immutable"
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:MinLength=1
	// +optional
	InfraID string `json:"infraID,omitempty"`

	// updateService may be used to specify the preferred upstream update service.
	// If omitted we will use the appropriate update service for the cluster and region.
	// This is used by the control plane operator to determine and signal the appropriate available upgrades in the hostedCluster.status.
	// +kubebuilder:validation:XValidation:rule="isURL(self)",message="updateService must be a valid absolute URL"
	// +optional
	UpdateService configv1.URL `json:"updateService,omitempty"`

	// channel is an identifier for explicitly requesting that a non-default set of updates be applied to this cluster.
	// If omitted no particular upgrades are suggested.
	// TODO(alberto): Consider the backend to use the default channel by default. Default channel will contain stable updates that are appropriate for production clusters.
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:MinLength=1
	// +optional
	Channel string `json:"channel,omitempty"`

	// platform specifies the underlying infrastructure provider for the cluster
	// and is used to configure platform specific behavior.
	// +required
	Platform PlatformSpec `json:"platform"`

	// kubeAPIServerDNSName specifies a desired DNS name to resolve to the KAS.
	// When set, the controller will automatically generate a secret with kubeconfig and expose it in the hostedCluster Status.customKubeconfig field.
	// If it's set or removed day 2, the kubeconfig generated secret will be created, recreated or deleted.
	// The DNS entries should be resolvable from the cluster, so this should be manually configured in the DNS provider.
	// This field works in conjunction with configuration.APIServer.ServingCerts.NamedCertificates to enable
	// access to the API server via a custom domain name. The NamedCertificates provide the TLS certificates
	// for the custom domain, while this field triggers the generation of a kubeconfig that uses those certificates.
	// This API endpoint only works in OCP version 4.19 or later. Older versions will result in a no-op.
	// +kubebuilder:validation:XValidation:rule=`self == "" || self.matches('^(?:(?:[a-zA-Z0-9-]+\\.)+[a-zA-Z]{2,}|[a-zA-Z0-9-]+)$')`,message="kubeAPIServerDNSName must be a valid URL name (e.g., api.example.com)"
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:example: "api.example.com"
	// +optional
	KubeAPIServerDNSName string `json:"kubeAPIServerDNSName,omitempty"`

	// controllerAvailabilityPolicy specifies the availability policy applied to critical control plane components like the Kube API Server.
	// Possible values are HighlyAvailable and SingleReplica. The default value is HighlyAvailable.
	// This field is immutable.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="ControllerAvailabilityPolicy is immutable"
	// +kubebuilder:default:="HighlyAvailable"
	ControllerAvailabilityPolicy AvailabilityPolicy `json:"controllerAvailabilityPolicy,omitempty"`

	// infrastructureAvailabilityPolicy specifies the availability policy applied to infrastructure services which run on the hosted cluster data plane like the ingress controller and image registry controller.
	// Possible values are HighlyAvailable and SingleReplica. The default value is SingleReplica.
	// +optional
	// +kubebuilder:default:="SingleReplica"
	InfrastructureAvailabilityPolicy AvailabilityPolicy `json:"infrastructureAvailabilityPolicy,omitempty"`

	// dns specifies the DNS configuration for the hosted cluster ingress.
	// +optional
	DNS DNSSpec `json:"dns,omitempty"`

	// networking specifies network configuration for the hosted cluster.
	// Defaults to OVNKubernetes with a cluster network of cidr: "10.132.0.0/14" and a service network of cidr: "172.31.0.0/16".
	// +required
	// +kubebuilder:default={networkType: "OVNKubernetes", clusterNetwork: {{cidr: "10.132.0.0/14"}}, serviceNetwork: {{cidr: "172.31.0.0/16"}}}
	Networking ClusterNetworking `json:"networking"`

	// autoscaling specifies auto-scaling behavior that applies to all NodePools
	// associated with this HostedCluster.
	//
	// +optional
	Autoscaling ClusterAutoscaling `json:"autoscaling,omitempty"`

	// autoNode specifies the configuration for automatic node provisioning and lifecycle management.
	// When set, the provisioner(e.g. Karpenter) will be used to provision nodes for targeted workloads.
	//
	// +optional
	AutoNode AutoNode `json:"autoNode,omitzero"`

	// etcd specifies configuration for the control plane etcd cluster. The
	// default managementType is Managed. Once set, the managementType cannot be
	// changed.
	//
	// +kubebuilder:default={managementType: "Managed", managed: {storage: {type: "PersistentVolume", persistentVolume: {size: "8Gi"}}}}
	// +required
	// +immutable
	Etcd EtcdSpec `json:"etcd"`

	// services specifies how individual control plane services endpoints are published for consumption.
	// This requires APIServer;OAuthServer;Konnectivity;Ignition.
	// This field is immutable for all platforms but IBMCloud.
	// Max is 6 to account for OIDC;OVNSbDb for backward compatibility though they are no-op.
	//
	// +kubebuilder:validation:MaxItems=6
	// +kubebuilder:validation:ListType=atomic
	// -kubebuilder:validation:XValidation:rule="self.all(s, !(s.service == 'APIServer' && s.servicePublishingStrategy.type == 'Route') || has(s.servicePublishingStrategy.route.hostname))",message="If serviceType is 'APIServer' and publishing strategy is 'Route', then hostname must be set"
	// -kubebuilder:validation:XValidation:rule="self.platform.type == 'IBMCloud' ? ['APIServer', 'OAuthServer', 'Konnectivity'].all(requiredType, self.exists(s, s.service == requiredType))",message="Services list must contain at least 'APIServer', 'OAuthServer', and 'Konnectivity' service types" : ['APIServer', 'OAuthServer', 'Konnectivity', 'Ignition'].all(requiredType, self.exists(s, s.service == requiredType))",message="Services list must contain at least 'APIServer', 'OAuthServer', 'Konnectivity', and 'Ignition' service types"
	// -kubebuilder:validation:XValidation:rule="self.filter(s, s.servicePublishingStrategy.type == 'Route' && has(s.servicePublishingStrategy.route) && has(s.servicePublishingStrategy.route.hostname)).all(x, self.filter(y, y.servicePublishingStrategy.type == 'Route' && (has(y.servicePublishingStrategy.route) && has(y.servicePublishingStrategy.route.hostname) && y.servicePublishingStrategy.route.hostname == x.servicePublishingStrategy.route.hostname)).size() <= 1)",message="Each route publishingStrategy 'hostname' must be unique within the Services list."
	// -kubebuilder:validation:XValidation:rule="self.filter(s, s.servicePublishingStrategy.type == 'NodePort' && has(s.servicePublishingStrategy.nodePort) && has(s.servicePublishingStrategy.nodePort.address) && has(s.servicePublishingStrategy.nodePort.port)).all(x, self.filter(y, y.servicePublishingStrategy.type == 'NodePort' && (has(y.servicePublishingStrategy.nodePort) && has(y.servicePublishingStrategy.nodePort.address) && y.servicePublishingStrategy.nodePort.address == x.servicePublishingStrategy.nodePort.address && has(y.servicePublishingStrategy.nodePort.port) && y.servicePublishingStrategy.nodePort.port == x.servicePublishingStrategy.nodePort.port )).size() <= 1)",message="Each nodePort publishingStrategy 'nodePort' and 'hostname' must be unique within the Services list."
	// TODO(alberto): this breaks the cost budget for < 4.17. We should figure why and enable it back. And If not fixable, consider imposing a minimum version on the management cluster.
	// +required
	// +immutable
	Services []ServicePublishingStrategyMapping `json:"services"`

	// pullSecret is a local reference to a Secret that must have a ".dockerconfigjson" key whose content must be a valid Openshift pull secret JSON.
	// If the reference is set but none of the above requirements are met, the HostedCluster will enter a degraded state.
	// TODO(alberto): Signal this in a condition.
	// This pull secret is included in NodePool ignition/bootstrap payloads and applied to the container runtime when nodes provision.
	// Changing this value will trigger a rollout for all existing NodePools in the cluster (for both replace and inplace upgrade types).
	// Updating the referenced Secret's data in place (without changing this reference) does not trigger that rollout.
	// In AWS and Azure NodePools using the Replace upgrade strategy, the Secret's data in place changes
	// will still propagate the updated credentials down to the guest cluster and kubelet config.
	// +required
	// +rollout
	// TODO(alberto): have our own local reference type to include our opinions and avoid transparent changes.
	PullSecret corev1.LocalObjectReference `json:"pullSecret"`

	// sshKey is a local reference to a Secret that must have a "id_rsa.pub" key whose content must be the public part of 1..N SSH keys.
	// If the reference is set but none of the above requirements are met, the HostedCluster will enter a degraded state.
	// TODO(alberto): Signal this in a condition.
	// When sshKey is set, the controllers will generate a machineConfig with the sshAuthorizedKeys https://coreos.github.io/ignition/configuration-v3_2/ populated with this value.
	// This MachineConfig will be part of every payload generated by the controllers for any NodePool of the HostedCluster.
	// Changing this value will trigger a rollout for all existing NodePools in the cluster.
	// +rollout
	// +optional
	SSHKey corev1.LocalObjectReference `json:"sshKey"`

	// issuerURL is an OIDC issuer URL which will be used as the issuer in all
	// ServiceAccount tokens generated by the control plane API server via --service-account-issuer kube api server flag.
	// https://k8s-docs.netlify.app/en/docs/reference/command-line-tools-reference/kube-apiserver/
	// https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/#serviceaccount-token-volume-projection
	// The default value is kubernetes.default.svc, which only works for in-cluster
	// validation.
	// If the platform is AWS and this value is set, the controller will update an s3 object with the appropriate OIDC documents (using the serviceAccountSigningKey info) into that issuerURL.
	// The expectation is for this s3 url to be backed by an OIDC provider in the AWS IAM.
	// Once set, this value is immutable.
	// +kubebuilder:default:="https://kubernetes.default.svc"
	// +immutable
	// +optional
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="issuerURL is immutable"
	// +kubebuilder:validation:XValidation:rule="isURL(self)",message="issuerURL must be a valid absolute URL"
	IssuerURL string `json:"issuerURL,omitempty"`

	// serviceAccountSigningKey is a local reference to a secret that must have a "key" key whose content must be the private key
	// used by the service account token issuer.
	// If not specified, a service account signing key will
	// be generated automatically for the cluster.
	// When specifying a service account signing key, an IssuerURL must also be specified.
	// If the reference is set but none of the above requirements are met, the HostedCluster will enter a degraded state.
	// TODO(alberto): Signal this in a condition.
	//
	// For key rotation, the secret may optionally contain an "old-key.pub" key whose content is the PEM-encoded
	// public key of the previous signing key. When present, the kube-apiserver will accept tokens signed by
	// both the current and previous keys, allowing for graceful key rotation without invalidating existing tokens.
	//
	// +optional
	ServiceAccountSigningKey *corev1.LocalObjectReference `json:"serviceAccountSigningKey,omitempty"`

	// configuration specifies configuration for individual OCP components in the
	// cluster, represented as embedded resources that correspond to the openshift
	// configuration API.
	//
	// +optional
	Configuration *ClusterConfiguration `json:"configuration,omitempty"`

	// operatorConfiguration specifies configuration for individual OCP operators in the cluster.
	//
	// +optional
	OperatorConfiguration *OperatorConfiguration `json:"operatorConfiguration,omitempty"`

	// auditWebhook contains metadata for configuring an audit webhook endpoint
	// for a cluster to process cluster audit events. It references a secret that
	// contains the webhook information for the audit webhook endpoint. It is a
	// secret because if the endpoint has mTLS the kubeconfig will contain client
	// keys. The kubeconfig needs to be stored in the secret with a secret key
	// name that corresponds to the constant AuditWebhookKubeconfigKey.
	//
	// +optional
	// +immutable
	AuditWebhook *corev1.LocalObjectReference `json:"auditWebhook,omitempty"`

	// imageContentSources specifies image mirrors that can be used by cluster
	// nodes to pull content.
	// When imageContentSources is set, the controllers will generate a machineConfig.
	// This MachineConfig will be part of every payload generated by the controllers for any NodePool of the HostedCluster.
	// Changing this value will trigger a rollout for all existing NodePools in the cluster.
	// +optional
	// +kubebuilder:validation:MaxItems=255
	ImageContentSources []ImageContentSource `json:"imageContentSources,omitempty"`

	// additionalTrustBundle is a local reference to a ConfigMap that must have a "ca-bundle.crt" key
	// whose content must be a PEM-encoded X.509 certificate bundle that will be added to the hosted controlplane and nodes
	// If the reference is set but none of the above requirements are met, the HostedCluster will enter a degraded state.
	// TODO(alberto): Signal this in a condition.
	// This will be part of every payload generated by the controllers for any NodePool of the HostedCluster.
	// Changing this value will trigger a rollout for all existing NodePools in the cluster.
	// +optional
	AdditionalTrustBundle *corev1.LocalObjectReference `json:"additionalTrustBundle,omitempty"`

	// secretEncryption specifies a Kubernetes secret encryption strategy for the
	// control plane.
	//
	// +optional
	SecretEncryption *SecretEncryptionSpec `json:"secretEncryption,omitempty"`

	// pki specifies the PKI policy for the hosted control plane: the certificates
	// the control plane operator generates and rotates (such as root-ca and the API
	// server and etcd signers). It is set by the service provider and will be
	// reconciled by the control plane operator on the management cluster. The
	// named entries of managed.configuration use the hypershift.openshift.io/
	// prefix.
	//
	// managementType determines who will reconcile the control plane PKI:
	// Managed (the default) has HyperShift generate and rotate all control plane
	// certificates; Unmanaged disables HyperShift's PKI reconciliation and
	// certificate material must be supplied externally. managementType is
	// immutable. Once the control plane operator consumes spec.pki, changing
	// managed.configuration will re-issue affected certificates at the next
	// rotation.
	//
	// Requires the ConfigurablePKI feature gate. When pki is omitted, HyperShift
	// generates certificates with its built-in defaults, matching the behavior
	// of clusters that do not set it.
	//
	// This is distinct from spec.configuration.pki: that field seeds the PKI object
	// inside the hosted cluster for the guest's own operators, is owned by the
	// hosted cluster administrator after seeding, and uses the openshift.io/
	// prefix. The two planes hold independent policies.
	//
	// Nothing reads this field yet: no controller consumes it, so setting
	// spec.pki has no effect. It establishes the API surface only.
	//
	// +optional
	// +openshift:enable:FeatureGate=ConfigurablePKI
	PKI *PKIManagementSpec `json:"pki,omitempty"`

	// fips indicates whether this cluster's nodes will be running in FIPS mode.
	// If set to true, the control plane's ignition server will be configured to
	// expect that nodes joining the cluster will be FIPS-enabled.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="fips is immutable"
	// +optional
	// +immutable
	FIPS bool `json:"fips"`

	// pausedUntil is a field that can be used to pause reconciliation on the HostedCluster controller, resulting in any change to the HostedCluster being ignored.
	// Either a date can be provided in RFC3339 format or a boolean as in 'true', 'false', 'True', 'False'. If a date is
	// provided: reconciliation is paused on the resource until that date. If the boolean true is
	// provided: reconciliation is paused on the resource until the field is removed.
	// +kubebuilder:validation:MaxLength=35
	// +kubebuilder:validation:MinLength=4
	// +kubebuilder:validation:XValidation:rule=`self.matches('^\\d{4}-\\d{2}-\\d{2}T\\d{2}:\\d{2}:\\d{2}.*$') || self in ['true', 'false', 'True', 'False']`,message="PausedUntil must be a date in RFC3339 format or 'True', 'true', 'False' or 'false'"
	// +optional
	PausedUntil *string `json:"pausedUntil,omitempty"`

	// olmCatalogPlacement specifies the placement of OLM catalog components. By default,
	// this is set to management and OLM catalog components are deployed onto the management
	// cluster. If set to guest, the OLM catalog components will be deployed onto the guest
	// cluster.
	//
	// +kubebuilder:default=management
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="OLMCatalogPlacement is immutable"
	// +optional
	// +immutable
	OLMCatalogPlacement OLMCatalogPlacement `json:"olmCatalogPlacement,omitempty"`

	// nodeSelector when specified, is propagated to all control plane Deployments and Stateful sets running management side.
	// It must be satisfied by the management Nodes for the pods to be scheduled. Otherwise the HostedCluster will enter a degraded state.
	// Changes to this field will propagate to existing Deployments and StatefulSets.
	// +kubebuilder:validation:XValidation:rule="size(self) <= 20",message="nodeSelector map can have at most 20 entries"
	// TODO(alberto): add additional validation for the map key/values.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// tolerations when specified, define what custom tolerations are added to the hcp pods.
	//
	// +optional
	// +kubebuilder:validation:MaxItems=25
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// labels when specified, define what custom labels are added to the hcp pods.
	// Changing this day 2 will cause a rollout of all hcp pods.
	// Duplicate keys are not supported. If duplicate keys are defined, only the last key/value pair is preserved.
	// Valid values are those in https://kubernetes.io/docs/concepts/overview/working-with-objects/labels/#syntax-and-character-set
	//
	// -kubebuilder:validation:XValidation:rule=`self.all(key, size(key) <= 317 && key.matches('^(([A-Za-z0-9]+(\\.[A-Za-z0-9]+)?)*[A-Za-z0-9]\\/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$'))`, message="label key must have two segments: an optional prefix and name, separated by a slash (/). The name segment is required and must be 63 characters or less, beginning and ending with an alphanumeric character ([a-z0-9A-Z]) with dashes (-), underscores (_), dots (.), and alphanumerics between. The prefix is optional. If specified, the prefix must be a DNS subdomain: a series of DNS labels separated by dots (.), not longer than 253 characters in total, followed by a slash (/)"
	// -kubebuilder:validation:XValidation:rule=`self.all(key, size(self[key]) <= 63 && self[key].matches('^(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?$'))`, message="label value must be 63 characters or less (can be empty), consist of alphanumeric characters, dashes (-), underscores (_) or dots (.), and begin and end with an alphanumeric character"
	// TODO: key/value validations break cost budget for <=4.17. We should figure why and enable it back.
	// +kubebuilder:validation:MaxProperties=20
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// capabilities allows for disabling optional components at cluster install time.
	// This field is optional and once set cannot be changed.
	// +immutable
	// +optional
	// +kubebuilder:default={}
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="Capabilities is immutable. Changes might result in unpredictable and disruptive behavior."
	Capabilities *Capabilities `json:"capabilities,omitempty"`

	// monitoring configures monitoring for the hosted cluster, including
	// forwarding of control plane metrics to the hosted cluster's monitoring stack.
	// When omitted, metrics forwarding behavior is determined by the
	// hypershift.openshift.io/enable-metrics-forwarding annotation for backward compatibility.
	// If neither is set, metrics forwarding is disabled.
	//
	// +optional
	Monitoring MonitoringSpec `json:"monitoring,omitzero"`
}

// OLMCatalogPlacement is an enum specifying the placement of OLM catalog components.
// +kubebuilder:validation:Enum=management;guest
type OLMCatalogPlacement string

const (
	// ManagementOLMCatalogPlacement indicates OLM catalog components will be placed in
	// the management cluster.
	ManagementOLMCatalogPlacement OLMCatalogPlacement = "management"

	// GuestOLMCatalogPlacement indicates OLM catalog components will be placed in
	// the guest cluster.
	GuestOLMCatalogPlacement OLMCatalogPlacement = "guest"
)

func (olm *OLMCatalogPlacement) String() string {
	return string(*olm)
}

func (olm *OLMCatalogPlacement) Set(s string) error {
	switch strings.ToLower(s) {
	case "guest":
		*olm = GuestOLMCatalogPlacement
	case "management":
		*olm = ManagementOLMCatalogPlacement
	default:
		return fmt.Errorf("unknown OLMCatalogPlacement type used '%s'", s)
	}
	return nil
}

func (olm *OLMCatalogPlacement) Type() string {
	return "OLMCatalogPlacement"
}

// MetricsForwardingMode controls whether metrics forwarding is active for a hosted cluster.
//
// +kubebuilder:validation:Enum=Forward;None
type MetricsForwardingMode string

const (
	// MetricsForwardingModeForward indicates metrics forwarding is active.
	MetricsForwardingModeForward MetricsForwardingMode = "Forward"

	// MetricsForwardingModeNone indicates metrics forwarding is inactive.
	MetricsForwardingModeNone MetricsForwardingMode = "None"
)

// MetricsSet specifies the set of metrics to collect and forward from hosted clusters.
//
// +kubebuilder:validation:Enum=Telemetry;SRE;All
type MetricsSet string

const (
	// MetricsSetTelemetry collects only the minimal set of metrics required for
	// OpenShift Telemetry. Use this to minimize metrics volume while still
	// satisfying cluster telemetry requirements.
	MetricsSetTelemetry MetricsSet = "Telemetry"

	// MetricsSetSRE collects the metrics defined in the sre-metric-set ConfigMap,
	// which includes the Telemetry set plus additional metrics needed for SRE
	// monitoring dashboards and alerts. Use this for clusters that require
	// SRE observability.
	MetricsSetSRE MetricsSet = "SRE"

	// MetricsSetAll collects all metrics from control plane components without
	// any filtering. Use this for debugging or when full metric visibility is
	// needed, but be aware it produces significantly higher metrics volume.
	MetricsSetAll MetricsSet = "All"
)

// MonitoringSpec configures monitoring for the hosted cluster.
// At least one field must be specified when this struct is present.
//
// +kubebuilder:validation:MinProperties=1
type MonitoringSpec struct {
	// metricsForwarding configures forwarding of control plane metrics into
	// the hosted cluster's monitoring stack.
	// When omitted, metrics forwarding behavior is determined by the
	// hypershift.openshift.io/enable-metrics-forwarding annotation for backward compatibility.
	// If neither is set, metrics forwarding is disabled.
	//
	// +optional
	MetricsForwarding MetricsForwardingSpec `json:"metricsForwarding,omitzero"`

	// metricsSet specifies which set of metrics to collect and forward.
	// This overrides the global METRICS_SET environment variable configured on the HyperShift Operator.
	// When not specified, the global METRICS_SET value is used, which defaults to "Telemetry".
	//
	// "Telemetry" collects only the minimal set of metrics required for OpenShift Telemetry.
	// "SRE" collects the Telemetry set plus additional metrics defined in the sre-metric-set ConfigMap,
	// needed for SRE dashboards and alerts.
	// "All" collects all metrics from control plane components without filtering,
	// which produces significantly higher metrics volume.
	//
	// +optional
	MetricsSet MetricsSet `json:"metricsSet,omitempty"`
}

// MetricsForwardingSpec configures metrics forwarding for the hosted cluster.
type MetricsForwardingSpec struct {
	// mode controls whether metrics forwarding is active for this hosted cluster.
	// When set to "Forward", metrics-proxy and endpoint-resolver are deployed in the
	// control plane, and a metrics-forwarder is deployed in the hosted cluster.
	// When set to "None", metrics forwarding is inactive.
	//
	// +required
	Mode MetricsForwardingMode `json:"mode,omitempty"`

	// metricsSet specifies which set of metrics to forward to the hosted
	// cluster's monitoring stack. This controls only the metrics-proxy forwarding
	// path and does not affect management-cluster-side ServiceMonitor/PodMonitor
	// relabel configurations.
	// When not specified, the value from monitoring.metricsSet is used, which itself
	// falls back to the global METRICS_SET environment variable (default "Telemetry").
	//
	// "Telemetry" forwards only the minimal set of metrics required for OpenShift Telemetry.
	// "SRE" forwards the Telemetry set plus additional metrics defined in the sre-metric-set
	// ConfigMap, needed for SRE dashboards and alerts.
	// "All" forwards all metrics from control plane components without filtering,
	// which produces significantly higher metrics volume.
	//
	// +optional
	MetricsSet MetricsSet `json:"metricsSet,omitempty"`
}

// ImageContentSource specifies image mirrors that can be used by cluster nodes
// to pull content. For cluster workloads, if a container image registry host of
// the pullspec matches Source then one of the Mirrors are substituted as hosts
// in the pullspec and tried in order to fetch the image.
type ImageContentSource struct {
	// source is the repository that users refer to, e.g. in image pull
	// specifications.
	//
	// +immutable
	// +kubebuilder:validation:MaxLength=255
	// +required
	Source string `json:"source"`

	// mirrors are one or more repositories that may also contain the same images.
	//
	// +optional
	// +immutable
	// +kubebuilder:validation:MaxItems=255
	// +listType=set
	// +kubebuilder:validation:items:MaxLength=255
	Mirrors []string `json:"mirrors,omitempty"`
}

// ServicePublishingStrategyMapping specifies how individual control plane services endpoints are published for consumption.
// This includes APIServer;OAuthServer;Konnectivity;Ignition.
// If a given service is not present in this list, it will be exposed publicly by default.
type ServicePublishingStrategyMapping struct {
	// service identifies the type of service being published.
	// It can be APIServer;OAuthServer;Konnectivity;Ignition
	// OVNSbDb;OIDC are no-op and kept for backward compatibility.
	// This field is immutable.
	//
	// +kubebuilder:validation:Enum=APIServer;OAuthServer;OIDC;Konnectivity;Ignition;OVNSbDb
	// +immutable
	// +required
	Service ServiceType `json:"service"`

	// servicePublishingStrategy specifies how to publish a service endpoint.
	// +required
	ServicePublishingStrategy `json:"servicePublishingStrategy"`
}

// ServicePublishingStrategy specifies how to publish a ServiceType.
// +kubebuilder:validation:XValidation:rule="self.type == 'NodePort' ? has(self.nodePort) : !has(self.nodePort)",message="nodePort is required when type is NodePort, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="self.type == 'Route' ? !has(self.nodePort) && !has(self.loadBalancer) : !has(self.route)",message="only route is allowed when type is Route, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="self.type == 'LoadBalancer' ? !has(self.nodePort) && !has(self.route) : !has(self.loadBalancer)",message="only loadBalancer is required when type is LoadBalancer, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="self.type == 'None' ? !has(self.nodePort) && !has(self.route) && !has(self.loadBalancer) : true",message="None does not allowed any configuration for loadBalancer, nodePort, or route"
// +kubebuilder:validation:XValidation:rule="self.type == 'S3' ? !has(self.nodePort) && !has(self.route) && !has(self.loadBalancer) : true",message="S3 does not allowed any configuration for loadBalancer, nodePort, or route"

type ServicePublishingStrategy struct {
	// type is the publishing strategy used for the service.
	// It can be LoadBalancer;NodePort;Route;None;S3
	//
	// +kubebuilder:validation:Enum=LoadBalancer;NodePort;Route;None;S3
	// +required
	Type PublishingStrategyType `json:"type"`

	// nodePort configures exposing a service using a NodePort.
	// +optional
	NodePort *NodePortPublishingStrategy `json:"nodePort,omitempty"`

	// loadBalancer configures exposing a service using a dedicated LoadBalancer.
	// +optional
	LoadBalancer *LoadBalancerPublishingStrategy `json:"loadBalancer,omitempty"`

	// route configures exposing a service using a Route through and an ingress controller behind a cloud Load Balancer.
	// The specifics of the setup are platform dependent.
	// +optional
	Route *RoutePublishingStrategy `json:"route,omitempty"`
}

// PublishingStrategyType defines publishing strategies for services.
type PublishingStrategyType string

var (
	// LoadBalancer exposes a service with a LoadBalancer kube service.
	LoadBalancer PublishingStrategyType = "LoadBalancer"
	// NodePort exposes a service with a NodePort kube service.
	NodePort PublishingStrategyType = "NodePort"
	// Route exposes services with a Route + ClusterIP kube service.
	Route PublishingStrategyType = "Route"
	// S3 exposes a service through an S3 bucket
	S3 PublishingStrategyType = "S3"
	// None disables exposing the service
	None PublishingStrategyType = "None"
)

// ServiceType defines what control plane services can be exposed from the
// management control plane.
type ServiceType string

var (
	// APIServer is the control plane API server.
	APIServer ServiceType = "APIServer"

	// Konnectivity is the control plane Konnectivity networking service.
	Konnectivity ServiceType = "Konnectivity"

	// OAuthServer is the control plane OAuth service.
	OAuthServer ServiceType = "OAuthServer"

	// Ignition is the control plane ignition service for nodes.
	Ignition ServiceType = "Ignition"

	// OVNSbDb is the optional control plane ovn southbound database service used by OVNKubernetes CNI.
	// Deprecated: This service is no longer used by OVNKubernetes CNI for >= 4.14.
	OVNSbDb ServiceType = "OVNSbDb"

	// OIDC is the control plane OIDC service.
	// Deprecated: This service is no longer used by the control plane.
	OIDC ServiceType = "OIDC"
)

// NodePortPublishingStrategy specifies a NodePort used to expose a service.
type NodePortPublishingStrategy struct {
	// address is the host/ip that the NodePort service is exposed over.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule=`self.matches('^(([a-zA-Z0-9][-a-zA-Z0-9]*\\.)+[a-zA-Z]{2,}|localhost)$') || self.matches('^((\\d{1,3}\\.){3}\\d{1,3})$') || self.matches('^(([0-9a-fA-F]{1,4}:){7}[0-9a-fA-F]{1,4}|([0-9a-fA-F]{1,4}:){1,7}:|([0-9a-fA-F]{1,4}:){1,6}:[0-9a-fA-F]{1,4}|([0-9a-fA-F]{1,4}:){1,5}(:[0-9a-fA-F]{1,4}){1,2}|([0-9a-fA-F]{1,4}:){1,4}(:[0-9a-fA-F]{1,4}){1,3}|([0-9a-fA-F]{1,4}:){1,3}(:[0-9a-fA-F]{1,4}){1,4}|([0-9a-fA-F]{1,4}:){1,2}(:[0-9a-fA-F]{1,4}){1,5}|[0-9a-fA-F]{1,4}:((:[0-9a-fA-F]{1,4}){1,6})|:((:[0-9a-fA-F]{1,4}){1,7}|:))$')`, message="address must be a valid hostname, IPv4, or IPv6 address"
	// +required
	Address string `json:"address"`

	// port is the port of the NodePort service.
	// If omitted, the port is dynamically assigned when the service is created.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Port int32 `json:"port,omitempty"`
}

// LoadBalancerPublishingStrategy specifies setting used to expose a service as a LoadBalancer.
type LoadBalancerPublishingStrategy struct {
	// hostname is the name of the DNS record that will be created pointing to the LoadBalancer and passed through to consumers of the service.
	// If omitted, the value will be inferred from the corev1.Service Load balancer type .status.
	// +kubebuilder:validation:XValidation:rule=`self.matches('^(?:[a-zA-Z0-9-]+\\.)+[a-zA-Z]{2,}$')`,message="hostname must be a valid domain name (e.g., example.com)"
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:MinLength=1
	// +optional
	Hostname string `json:"hostname,omitempty"`

	// loadBalancerClass sets Service.spec.loadBalancerClass to select which
	// LB controller provisions the Service. Required when the management
	// cluster runs multiple LB controllers (e.g., F5 for management + MetalLB
	// for tenant workloads). Maps to the Kubernetes Service field directly.
	// Immutable after creation — matches Kubernetes semantics.
	// Must be a valid Kubernetes qualified-name: an optional lowercase DNS
	// subdomain prefix followed by '/' and a name segment starting and ending
	// with an alphanumeric character (e.g., "example.com/my-lb-class").
	// Maximum length is 253 characters.
	//
	// +openshift:enable:FeatureGate=DeterministicLBIP
	// +kubebuilder:validation:XValidation:rule=`self.matches('^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*\\/)?[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$')`,message="loadBalancerClass must be a valid qualified-name (e.g., example.com/my-lb-class)"
	// +kubebuilder:validation:XValidation:rule=`self.contains("/") ? self.split("/")[1].size() <= 63 : self.size() <= 63`,message="loadBalancerClass name segment must be at most 63 characters"
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:MinLength=1
	// +optional
	LoadBalancerClass string `json:"loadBalancerClass,omitempty"`

	// serviceAnnotations is a map of annotations passed through to the
	// LoadBalancer Service. The user provides the exact annotations their LB
	// provider expects (e.g., metallb.io/loadBalancerIPs,
	// service.beta.kubernetes.io/aws-load-balancer-eip-allocations).
	// Immutable during TechPreview — set at creation, cannot be changed.
	// Becomes mutable at GA when the Day 2 sidecar mechanism is in place.
	//
	// Annotations are applied per-key — existing annotations set by other
	// controllers are preserved. HyperShift does not validate annotation
	// value semantics — correctness is the user's responsibility, same as
	// setting annotations on any Kubernetes Service.
	// Only keys starting with a known load balancer provider prefix are
	// accepted: metallb.io/, metallb.universe.tf/,
	// service.beta.kubernetes.io/aws-load-balancer-eip,
	// service.beta.kubernetes.io/aws-load-balancer-subnet,
	// service.beta.kubernetes.io/aws-load-balancer-target-group,
	// service.beta.kubernetes.io/azure-load-balancer-ipv,
	// service.beta.kubernetes.io/azure-load-balancer-resource-group,
	// networking.gke.io/, cis.f5.com/, lbipam.cilium.io/ and
	// loadbalancer.openstack.org/. The networking.gke.io/load-balancer-type
	// annotation is not allowed because it controls whether the load
	// balancer is internal or external. Annotation keys are limited to 317
	// characters. The name segment must start and end with an alphanumeric
	// character and is limited to 63 characters.
	// Values are limited to 253 characters.
	// Minimum 1, maximum 10 annotations per service.
	//
	// +openshift:enable:FeatureGate=DeterministicLBIP
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=10
	// +kubebuilder:validation:XValidation:rule=`self.all(k, k.startsWith('metallb.io/') || k.startsWith('metallb.universe.tf/') || k.startsWith('service.beta.kubernetes.io/aws-load-balancer-eip') || k.startsWith('service.beta.kubernetes.io/aws-load-balancer-subnet') || k.startsWith('service.beta.kubernetes.io/aws-load-balancer-target-group') || k.startsWith('service.beta.kubernetes.io/azure-load-balancer-ipv') || k.startsWith('service.beta.kubernetes.io/azure-load-balancer-resource-group') || (k.startsWith('networking.gke.io/') && k != 'networking.gke.io/load-balancer-type') || k.startsWith('cis.f5.com/') || k.startsWith('lbipam.cilium.io/') || k.startsWith('loadbalancer.openstack.org/'))`,message="serviceAnnotations keys must start with a known load balancer provider prefix (e.g. metallb.io/, service.beta.kubernetes.io/aws-load-balancer-eip, lbipam.cilium.io/); networking.gke.io/load-balancer-type is not allowed; see the field description for the full list"
	// +kubebuilder:validation:XValidation:rule=`self.all(k, size(k) <= 317)`,message="annotation keys must be at most 317 characters"
	// +kubebuilder:validation:XValidation:rule=`self.all(k, k.matches('^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*\\/)?[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$'))`,message="annotation keys must be valid qualified names: an optional DNS subdomain prefix followed by '/', then a name of at most 63 characters starting and ending with an alphanumeric character"
	// +kubebuilder:validation:XValidation:rule=`self.all(k, size(self[k]) <= 253)`,message="annotation values must be at most 253 characters"
	// +optional
	ServiceAnnotations map[string]string `json:"serviceAnnotations,omitempty"`
}

// RoutePublishingStrategy specifies options for exposing a service as a Route.
type RoutePublishingStrategy struct {
	// hostname is the name of the DNS record that will be created pointing to the Route and passed through to consumers of the service.
	// If omitted, the value will be inferred from management ingress.Spec.Domain.
	// +kubebuilder:validation:XValidation:rule=`self.matches('^(?:[a-zA-Z0-9-]+\\.)+[a-zA-Z]{2,}$')`,message="hostname must be a valid domain name (e.g., example.com)"
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:MinLength=1
	// +optional
	Hostname string `json:"hostname,omitempty"`
}

// DNSSpec specifies the DNS configuration for the hosted cluster ingress.
type DNSSpec struct {
	// baseDomain is the base domain of the hosted cluster.
	// It will be used to configure ingress in the hosted cluster through the subdomain baseDomainPrefix.baseDomain.
	// If baseDomainPrefix is omitted, the hostedCluster.name will be used as the subdomain.
	// Once set, this field is immutable.
	// When the value is the empty string "", the controller might default to a value depending on the platform.
	// +kubebuilder:validation:XValidation:rule=`self == "" || self.matches('^(?:(?:[a-zA-Z0-9-]+\\.)+[a-zA-Z]{2,}|[a-zA-Z0-9-]+)$')`,message="baseDomain must be a valid domain name (e.g., example, example.com, sub.example.com)"
	// +kubebuilder:validation:XValidation:rule=`oldSelf == "" || self == oldSelf`, message="baseDomain is immutable"
	// +kubebuilder:validation:MaxLength=253
	// +immutable
	// +required
	BaseDomain string `json:"baseDomain"`

	// baseDomainPrefix is the base domain prefix for the hosted cluster ingress.
	// It will be used to configure ingress in the hosted cluster through the subdomain baseDomainPrefix.baseDomain.
	// If baseDomainPrefix is omitted, the hostedCluster.name will be used as the subdomain.
	// Set baseDomainPrefix to an empty string "", if you don't want a prefix at all (not even hostedCluster.name) to be prepended to baseDomain.
	// +kubebuilder:validation:XValidation:rule=`self == "" || self.matches('^(?:(?:[a-zA-Z0-9-]+\\.)+[a-zA-Z]{2,}|[a-zA-Z0-9-]+)$')`,message="baseDomainPrefix must be a valid domain name (e.g., example, example.com, sub.example.com)"
	// This field is immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="baseDomainPrefix is immutable"
	// +kubebuilder:validation:MaxLength=253
	// +optional
	BaseDomainPrefix *string `json:"baseDomainPrefix,omitempty"`

	// publicZoneID is the Hosted Zone ID where all the DNS records that are publicly accessible to the internet exist.
	// This field is optional and mainly leveraged in cloud environments where the DNS records for the .baseDomain are created by controllers in this zone.
	// Once set, this value is immutable.
	//
	// On Azure, this is a full Azure resource ID for a DNS Zone in the format:
	//   /subscriptions/{subscriptionID}/resourceGroups/{resourceGroup}/providers/Microsoft.Network/dnsZones/{zoneName}
	// The maximum length of 258 is derived from Azure resource naming limits
	// (see https://learn.microsoft.com/en-us/azure/azure-resource-manager/management/resource-name-rules):
	//   /subscriptions/ (15) + UUID (36) + /resourceGroups/ (16) + resource group name (90)
	//   + /providers/Microsoft.Network/dnsZones/ (38) + zone name (63) = 258
	//
	// +optional
	// +kubebuilder:validation:XValidation:rule=`oldSelf == "" || self == oldSelf`, message="publicZoneID is immutable"
	// +kubebuilder:validation:MaxLength=258
	// +kubebuilder:validation:MinLength=1
	// +immutable
	PublicZoneID string `json:"publicZoneID,omitempty"`

	// privateZoneID is the Hosted Zone ID where all the DNS records that are only available internally to the cluster exist.
	// This field is optional and mainly leveraged in cloud environments where the DNS records for the .baseDomain are created by controllers in this zone.
	// Once set, this value is immutable.
	//
	// On Azure, this is a full Azure resource ID for a Private DNS Zone in the format:
	//   /subscriptions/{subscriptionID}/resourceGroups/{resourceGroup}/providers/Microsoft.Network/privateDnsZones/{zoneName}
	// The maximum length of 265 is derived from Azure resource naming limits
	// (see https://learn.microsoft.com/en-us/azure/azure-resource-manager/management/resource-name-rules):
	//   /subscriptions/ (15) + UUID (36) + /resourceGroups/ (16) + resource group name (90)
	//   + /providers/Microsoft.Network/privateDnsZones/ (45) + zone name (63) = 265
	//
	// +optional
	// +kubebuilder:validation:XValidation:rule=`oldSelf == "" || self == oldSelf`, message="privateZoneID is immutable"
	// +kubebuilder:validation:MaxLength=265
	// +kubebuilder:validation:MinLength=1
	// +immutable
	PrivateZoneID string `json:"privateZoneID,omitempty"`
}

// clusterNetworking specifies network configuration for a cluster.
// All CIDRs must be unique. Additional validation to check for CIDRs overlap and consistent network stack is performed by the controllers.
// Failing that validation will result in the HostedCluster being degraded and the validConfiguration condition being false.
// TODO this is available in vanilla kube from 1.31 API servers and in Openshift from 4.16.
// TODO(alberto): Use CEL cidr library for all these validation when all management clusters are >= 1.31.
// +kubebuilder:validation:XValidation:rule="(!has(self.machineNetwork) && self.clusterNetwork.all(c, self.serviceNetwork.all(s, c.cidr != s.cidr)) || (has(self.machineNetwork) && (self.machineNetwork.all(m, self.clusterNetwork.all(c, m.cidr != c.cidr)) && self.machineNetwork.all(m, self.serviceNetwork.all(s, m.cidr != s.cidr)) && self.clusterNetwork.all(c, self.serviceNetwork.all(s, c.cidr != s.cidr)))))",message="CIDR ranges in machineNetwork, clusterNetwork, and serviceNetwork must be unique and non-overlapping"
// +kubebuilder:validation:XValidation:rule="has(self.allocateNodeCIDRs) && self.allocateNodeCIDRs == 'Enabled' ? self.networkType == 'Other' : true",message="allocateNodeCIDRs can only be set to Enabled when networkType is 'Other'"
type ClusterNetworking struct {
	// machineNetwork is the list of IP address pools for machines.
	// This might be used among other things to generate appropriate networking security groups in some clouds providers.
	// Currently only one entry or two for dual stack is supported.
	// This field is immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="machineNetwork is immutable and cannot be modified once set."
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:ListType=atomic
	// +immutable
	// +optional
	MachineNetwork []MachineNetworkEntry `json:"machineNetwork,omitempty"`

	// clusterNetwork is the list of IP address pools for pods.
	// Defaults to cidr: "10.132.0.0/14".
	// Currently only one entry is supported.
	// This field is immutable.
	// +immutable
	// +optional
	// +kubebuilder:default:={{cidr: "10.132.0.0/14"}}
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="clusterNetwork is immutable and cannot be modified once set."
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:MinItems=1
	ClusterNetwork []ClusterNetworkEntry `json:"clusterNetwork,omitempty"`

	// serviceNetwork is the list of IP address pools for services.
	// Defaults to cidr: "172.31.0.0/16".
	// Currently only one entry is supported.
	// This field is immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="serviceNetwork is immutable and cannot be modified once set."
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:MinItems=1
	// +optional
	// +kubebuilder:default:={{cidr: "172.31.0.0/16"}}
	ServiceNetwork []ServiceNetworkEntry `json:"serviceNetwork,omitempty"`

	// networkType specifies the SDN provider used for cluster networking.
	// Defaults to OVNKubernetes.
	// This field is required and immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkType is immutable"
	// +optional
	// +kubebuilder:default:="OVNKubernetes"
	// +immutable
	NetworkType NetworkType `json:"networkType,omitempty"`

	// apiServer contains advanced network settings for the API server that affect
	// how the APIServer is exposed inside a hosted cluster node.
	//
	// +optional
	APIServer *APIServerNetworking `json:"apiServer,omitempty"`

	// allocateNodeCIDRs controls whether the kube-controller-manager manages node CIDR allocation.
	// When using networkType=Other, it is recommended to set this field to "Enabled"
	// if Flannel is used as the CNI, as it relies on this behavior.
	// Default is "Disabled".
	// This field can only be set to "Enabled" when NetworkType is "Other". Setting it to "Enabled"
	// with any other NetworkType will result in a validation error during cluster creation.
	//
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="allocateNodeCIDRs is immutable and cannot be modified once set."
	AllocateNodeCIDRs *AllocateNodeCIDRsMode `json:"allocateNodeCIDRs,omitempty"`
}

// MachineNetworkEntry is a single IP address block for node IP blocks.
type MachineNetworkEntry struct {
	// cidr is the IP block address pool for machines within the cluster.
	// +required
	CIDR ipnet.IPNet `json:"cidr"`
}

// ClusterNetworkEntry is a single IP address block for pod IP blocks. IP blocks
// are allocated with size 2^HostSubnetLength.
type ClusterNetworkEntry struct {
	// cidr is the IP block address pool.
	// +required
	CIDR ipnet.IPNet `json:"cidr"`

	// hostPrefix is the prefix size to allocate to each node from the CIDR.
	// For example, 24 would allocate 2^(32-24)=2^8=256 addresses to each node. If this
	// field is not used by the plugin, it can be left unset.
	// +optional
	HostPrefix int32 `json:"hostPrefix,omitempty"`
}

// ServiceNetworkEntry is a single IP address block for the service network.
type ServiceNetworkEntry struct {
	// cidr is the IP block address pool for services within the cluster in CIDR format (e.g., 192.168.1.0/24 or 2001:0db8::/64)
	// +required
	CIDR ipnet.IPNet `json:"cidr"`
}

// +kubebuilder:validation:XValidation:rule=`self.matches('^((\\d{1,3}\\.){3}\\d{1,3}/\\d{1,2})$') || self.matches('^([0-9a-fA-F]{0,4}:){2,7}([0-9a-fA-F]{0,4})?/[0-9]{1,3}$')`,message="cidr must be a valid IPv4 or IPv6 CIDR notation (e.g., 192.168.1.0/24 or 2001:db8::/64)"
// +kubebuilder:validation:MaxLength=43
type CIDRBlock string

// APIServerNetworking specifies how the APIServer is exposed inside a cluster
// node.
type APIServerNetworking struct {
	// advertiseAddress is the address that pods within the nodes will use to talk to the API
	// server. This is an address associated with the loopback adapter of each
	// node. If not specified, the controller will take default values.
	// The default values will be set as 172.20.0.1 or fd00::1.
	// This value is immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="advertiseAddress is immutable"
	// +optional
	// +kubebuilder:validation:MaxLength=255
	AdvertiseAddress *string `json:"advertiseAddress,omitempty"`

	// port is the port at which the APIServer is exposed inside a node. Other
	// pods using host networking cannot listen on this port.
	// If omitted 6443 is used.
	// This is useful to choose a port other than the default one which might interfere with customer environments e.g. https://github.com/openshift/hypershift/pull/356.
	// Setting this to 443 is possible only for backward compatibility reasons and it's discouraged.
	// Doing so, it would result in the controller overriding the KAS endpoint in the guest cluster having a discrepancy with the KAS Pod and potentially causing temporarily network failures.
	// This value is immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="port is immutable"
	// +optional
	Port *int32 `json:"port,omitempty"`

	// allowedCIDRBlocks is an allow list of CIDR blocks that can access the APIServer.
	// If not specified, traffic is allowed from all addresses.
	// This field is enforced for ARO (Azure Red Hat OpenShift) via the shared-ingress HAProxy.
	// For platforms other than ARO, the enforcement depends on whether the underlying cloud provider supports the Service LoadBalancerSourceRanges field.
	// If the platform does not support LoadBalancerSourceRanges, this field may have no effect.
	// +kubebuilder:validation:MaxItems=500
	// +listType=set
	// +optional
	AllowedCIDRBlocks []CIDRBlock `json:"allowedCIDRBlocks,omitempty"`
}

// NetworkType specifies the SDN provider used for cluster networking.
//
// +kubebuilder:validation:Enum=OpenShiftSDN;Calico;OVNKubernetes;Other
type NetworkType string

const (
	// OpenShiftSDN specifies OpenShiftSDN as the SDN provider
	OpenShiftSDN NetworkType = "OpenShiftSDN"

	// Calico specifies Calico as the SDN provider
	Calico NetworkType = "Calico"

	// OVNKubernetes specifies OVN as the SDN provider
	OVNKubernetes NetworkType = "OVNKubernetes"

	// Other specifies an undefined SDN provider
	Other NetworkType = "Other"
)

// AllocateNodeCIDRsMode specifies whether the KCM manages node CIDR allocation.
// +kubebuilder:validation:Enum=Enabled;Disabled
type AllocateNodeCIDRsMode string

const (
	// AllocateNodeCIDRsEnabled enables node CIDR allocation by the KCM
	AllocateNodeCIDRsEnabled AllocateNodeCIDRsMode = "Enabled"

	// AllocateNodeCIDRsDisabled disables node CIDR allocation by the KCM
	AllocateNodeCIDRsDisabled AllocateNodeCIDRsMode = "Disabled"
)

// PlatformType is a specific supported infrastructure provider.
// +kubebuilder:validation:MaxLength=100
type PlatformType string

const (
	// AWSPlatform represents Amazon Web Services infrastructure.
	AWSPlatform PlatformType = "AWS"

	// NonePlatform represents user supplied (e.g. bare metal) infrastructure.
	NonePlatform PlatformType = "None"

	// IBMCloudPlatform represents IBM Cloud infrastructure.
	IBMCloudPlatform PlatformType = "IBMCloud"

	// AgentPlatform represents user supplied insfrastructure booted with agents.
	AgentPlatform PlatformType = "Agent"

	// KubevirtPlatform represents Kubevirt infrastructure.
	KubevirtPlatform PlatformType = "KubeVirt"

	// AzurePlatform represents Azure infrastructure.
	AzurePlatform PlatformType = "Azure"

	// PowerVSPlatform represents PowerVS infrastructure.
	PowerVSPlatform PlatformType = "PowerVS"

	// OpenStackPlatform represents OpenStack infrastructure.
	OpenStackPlatform PlatformType = "OpenStack"

	// GCPPlatform represents Google Cloud Platform infrastructure.
	GCPPlatform PlatformType = "GCP"
)

// List all PlatformType instances
func PlatformTypes() []PlatformType {
	return []PlatformType{
		AWSPlatform,
		NonePlatform,
		IBMCloudPlatform,
		AgentPlatform,
		KubevirtPlatform,
		AzurePlatform,
		PowerVSPlatform,
		OpenStackPlatform,
		GCPPlatform,
	}
}

// PlatformSpec specifies the underlying infrastructure provider for the cluster
// and is used to configure platform specific behavior.
//
// +openshift:validation:FeatureGateAwareXValidation:featureGate=GCPPlatform,rule="(has(self.gcp) && has(self.gcp.resourceTags)) == (has(oldSelf.gcp) && has(oldSelf.gcp.resourceTags))",message="resourceTags may only be configured during installation"
// +openshift:validation:FeatureGateAwareXValidation:featureGate=GCPPlatform,rule="!has(oldSelf.gcp) || !has(oldSelf.gcp.delegation) || (has(self.gcp) && has(self.gcp.delegation))",message="delegation cannot be removed once set"
type PlatformSpec struct {
	// type is the type of infrastructure provider for the cluster.
	//
	// +unionDiscriminator
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="Type is immutable"
	// +immutable
	// +openshift:validation:FeatureGateAwareEnum:featureGate="",enum=AWS;Azure;IBMCloud;KubeVirt;Agent;PowerVS;None
	// +openshift:validation:FeatureGateAwareEnum:featureGate=OpenStack;GCPPlatform,enum=AWS;Azure;IBMCloud;KubeVirt;Agent;PowerVS;None;OpenStack;GCP
	// +required
	Type PlatformType `json:"type"`

	// aws specifies configuration for clusters running on Amazon Web Services.
	//
	// +optional
	// +immutable
	AWS *AWSPlatformSpec `json:"aws,omitempty"`

	// agent specifies configuration for agent-based installations.
	//
	// +optional
	// +immutable
	Agent *AgentPlatformSpec `json:"agent,omitempty"`

	// ibmcloud defines IBMCloud specific settings for components
	// +optional
	IBMCloud *IBMCloudPlatformSpec `json:"ibmcloud,omitempty"`

	// azure defines azure specific settings
	// +optional
	Azure *AzurePlatformSpec `json:"azure,omitempty"`

	// powervs specifies configuration for clusters running on IBMCloud Power VS Service.
	// This field is immutable. Once set, it cannot be changed.
	//
	// +optional
	// +immutable
	PowerVS *PowerVSPlatformSpec `json:"powervs,omitempty"`

	// kubevirt defines KubeVirt specific settings for cluster components.
	//
	// +optional
	// +immutable
	Kubevirt *KubevirtPlatformSpec `json:"kubevirt,omitempty"`

	// openstack specifies configuration for clusters running on OpenStack.
	// +optional
	// +openshift:enable:FeatureGate=OpenStack
	OpenStack *OpenStackPlatformSpec `json:"openstack,omitempty"`

	// gcp specifies configuration for clusters running on Google Cloud Platform.
	//
	// +optional
	// +immutable
	// +openshift:enable:FeatureGate=GCPPlatform
	GCP *GCPPlatformSpec `json:"gcp,omitempty"`
}

// IBMCloudPlatformSpec defines IBMCloud specific settings for components
type IBMCloudPlatformSpec struct {
	// providerType is a specific supported infrastructure provider within IBM Cloud.
	// +optional
	ProviderType configv1.IBMCloudProviderType `json:"providerType,omitempty"`
}

// Release represents the metadata for an OCP release payload image.
type Release struct {
	// image is the image pullspec of an OCP release payload image.
	// See https://quay.io/repository/openshift-release-dev/ocp-release?tab=tags for a list of available images.
	// +kubebuilder:validation:XValidation:rule=`self.matches('^(\\w+\\S+)$')`,message="Image must start with a word character (letters, digits, or underscores) and contain no white spaces"
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:MinLength=1
	// +required
	Image string `json:"image"`
}

// AutoNode specifies the configuration for automatic node provisioning and lifecycle management.
type AutoNode struct {
	// provisionerConfig specifies the provisioner used for automatic node management.
	// +required
	Provisioner ProvisionerConfig `json:"provisionerConfig,omitzero"`
}

// ProvisionerConfig specifies the provisioner used for automatic node management
// and its associated configuration.
//
// +kubebuilder:validation:XValidation:rule="self.name == 'Karpenter' ? has(self.karpenter) : !has(self.karpenter)",message="karpenter is required when name is Karpenter, and forbidden otherwise"
// +union
type ProvisionerConfig struct {
	// name specifies the name of the provisioner to use for automatic node management.
	//
	// +required
	// +unionDiscriminator
	// +kubebuilder:validation:Enum=Karpenter
	Name Provisioner `json:"name,omitempty"`

	// karpenter specifies the configuration for the Karpenter provisioner.
	//
	// +optional
	// +unionMember
	Karpenter KarpenterConfig `json:"karpenter,omitzero"`
}

// KarpenterConfig specifies the configuration for the Karpenter provisioner
// including the target platform and platform-specific settings.
//
// +kubebuilder:validation:XValidation:rule="self.platform == 'AWS' ? has(self.aws) : !has(self.aws)",message="aws is required when platform is AWS, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="self.platform == 'Azure' ? has(self.azure) : !has(self.azure)",message="azure is required when platform is Azure, and forbidden otherwise"
// +union
type KarpenterConfig struct {
	// platform specifies the infrastructure platform that Karpenter should provision nodes on.
	//
	// +required
	// +unionDiscriminator
	// +kubebuilder:validation:Enum=AWS;Azure
	Platform PlatformType `json:"platform,omitempty"`

	// aws specifies the AWS-specific configuration for Karpenter.
	// Required when platform is "AWS", and forbidden otherwise.
	//
	// +optional
	// +unionMember
	AWS KarpenterAWSConfig `json:"aws,omitzero"`

	// azure specifies the Azure-specific configuration for Karpenter.
	// Required when platform is "Azure", and forbidden otherwise.
	//
	// +optional
	// +unionMember
	Azure KarpenterAzureConfig `json:"azure,omitzero"`
}

// KarpenterAWSConfig specifies AWS-specific configuration for the Karpenter provisioner.
type KarpenterAWSConfig struct {
	// roleARN specifies the ARN of the IAM role that Karpenter assumes to provision
	// and manage EC2 instances in the hosted cluster's AWS account.
	//
	// The referenced role must have a trust relationship that allows it to be assumed
	// by the karpenter service account in the hosted cluster via OIDC.
	// Example:
	// {
	// 	"Version": "2012-10-17",
	// 	"Statement": [
	// 		{
	// 			"Effect": "Allow",
	// 			"Principal": {
	// 				"Federated": "<oidc-provider-arn>"
	// 			},
	// 			"Action": "sts:AssumeRoleWithWebIdentity",
	// 			"Condition": {
	// 				"StringEquals": {
	// 					"<oidc-provider-name>:sub": "system:serviceaccount:kube-system:karpenter"
	// 				}
	// 			}
	// 		}
	// 	]
	// }
	//
	// The following is an example of the policy document for this role.
	//
	// {
	// 	"Version": "2012-10-17",
	// 	"Statement": [
	// 		{
	// 			"Sid": "AllowScopedEC2InstanceAccessActions",
	// 			"Effect": "Allow",
	// 			"Resource": [
	// 				"arn:*:ec2:*::image/*",
	// 				"arn:*:ec2:*::snapshot/*",
	// 				"arn:*:ec2:*:*:security-group/*",
	// 				"arn:*:ec2:*:*:subnet/*"
	// 			],
	// 			"Action": [
	// 				"ec2:RunInstances",
	// 				"ec2:CreateFleet"
	// 			]
	// 		},
	// 		{
	// 			"Sid": "AllowScopedEC2LaunchTemplateAccessActions",
	// 			"Effect": "Allow",
	// 			"Resource": "arn:*:ec2:*:*:launch-template/*",
	// 			"Action": [
	// 				"ec2:RunInstances",
	// 				"ec2:CreateFleet"
	// 			]
	// 		},
	// 		{
	// 			"Sid": "AllowScopedEC2InstanceActionsWithTags",
	// 			"Effect": "Allow",
	// 			"Resource": [
	// 				"arn:*:ec2:*:*:fleet/*",
	// 				"arn:*:ec2:*:*:instance/*",
	// 				"arn:*:ec2:*:*:volume/*",
	// 				"arn:*:ec2:*:*:network-interface/*",
	// 				"arn:*:ec2:*:*:launch-template/*",
	// 				"arn:*:ec2:*:*:spot-instances-request/*"
	// 			],
	// 			"Action": [
	// 				"ec2:RunInstances",
	// 				"ec2:CreateFleet",
	// 				"ec2:CreateLaunchTemplate"
	// 			],
	// 			"Condition": {
	// 				"StringLike": {
	// 					"aws:RequestTag/karpenter.sh/nodepool": "*"
	// 				}
	// 			}
	// 		},
	// 		{
	// 			"Sid": "AllowScopedResourceCreationTagging",
	// 			"Effect": "Allow",
	// 			"Resource": [
	// 				"arn:*:ec2:*:*:fleet/*",
	// 				"arn:*:ec2:*:*:instance/*",
	// 				"arn:*:ec2:*:*:volume/*",
	// 				"arn:*:ec2:*:*:network-interface/*",
	// 				"arn:*:ec2:*:*:launch-template/*",
	// 				"arn:*:ec2:*:*:spot-instances-request/*"
	// 			],
	// 			"Action": "ec2:CreateTags",
	// 			"Condition": {
	// 				"StringEquals": {
	// 					"ec2:CreateAction": [
	// 						"RunInstances",
	// 						"CreateFleet",
	// 						"CreateLaunchTemplate"
	// 					]
	// 				},
	// 				"StringLike": {
	// 					"aws:RequestTag/karpenter.sh/nodepool": "*"
	// 				}
	// 			}
	// 		},
	// 		{
	// 			"Sid": "AllowScopedResourceTagging",
	// 			"Effect": "Allow",
	// 			"Resource": "arn:*:ec2:*:*:instance/*",
	// 			"Action": "ec2:CreateTags",
	// 			"Condition": {
	// 				"StringLike": {
	// 					"aws:ResourceTag/karpenter.sh/nodepool": "*"
	// 				}
	// 			}
	// 		},
	// 		{
	// 			"Sid": "AllowScopedDeletion",
	// 			"Effect": "Allow",
	// 			"Resource": [
	// 				"arn:*:ec2:*:*:instance/*",
	// 				"arn:*:ec2:*:*:launch-template/*"
	// 			],
	// 			"Action": [
	// 				"ec2:TerminateInstances",
	// 				"ec2:DeleteLaunchTemplate"
	// 			],
	// 			"Condition": {
	// 				"StringLike": {
	// 					"aws:ResourceTag/karpenter.sh/nodepool": "*"
	// 				}
	// 			}
	// 		},
	// 		{
	// 			"Sid": "AllowRegionalReadActions",
	// 			"Effect": "Allow",
	// 			"Resource": "*",
	// 			"Action": [
	// 				"ec2:DescribeImages",
	// 				"ec2:DescribeInstances",
	// 				"ec2:DescribeInstanceTypeOfferings",
	// 				"ec2:DescribeInstanceTypes",
	// 				"ec2:DescribeLaunchTemplates",
	// 				"ec2:DescribeSecurityGroups",
	// 				"ec2:DescribeSpotPriceHistory",
	// 				"ec2:DescribeSubnets"
	// 			]
	// 		},
	// 		{
	// 			"Sid": "AllowSSMReadActions",
	// 			"Effect": "Allow",
	// 			"Resource": "arn:*:ssm:*::parameter/aws/service/*",
	// 			"Action": "ssm:GetParameter"
	// 		},
	// 		{
	// 			"Sid": "AllowPricingReadActions",
	// 			"Effect": "Allow",
	// 			"Resource": "*",
	// 			"Action": "pricing:GetProducts"
	// 		},
	// 		{
	// 			"Sid": "AllowInterruptionQueueActions",
	// 			"Effect": "Allow",
	// 			"Resource": "*",
	// 			"Action": [
	// 				"sqs:DeleteMessage",
	// 				"sqs:GetQueueUrl",
	// 				"sqs:ReceiveMessage"
	// 			]
	// 		},
	// 		{
	// 			"Sid": "AllowPassingInstanceRole",
	// 			"Effect": "Allow",
	// 			"Resource": "arn:*:iam::*:role/*",
	// 			"Action": "iam:PassRole",
	// 			"Condition": {
	// 				"StringEquals": {
	// 					"iam:PassedToService": [
	// 						"ec2.amazonaws.com",
	// 						"ec2.amazonaws.com.cn"
	// 					]
	// 				}
	// 			}
	// 		},
	// 		{
	// 			"Sid": "AllowScopedInstanceProfileCreationActions",
	// 			"Effect": "Allow",
	// 			"Resource": "arn:*:iam::*:instance-profile/*",
	// 			"Action": [
	// 				"iam:CreateInstanceProfile"
	// 			],
	// 			"Condition": {
	// 				"StringLike": {
	// 					"aws:RequestTag/karpenter.k8s.aws/ec2nodeclass": "*"
	// 				}
	// 			}
	// 		},
	// 		{
	// 			"Sid": "AllowScopedInstanceProfileTagActions",
	// 			"Effect": "Allow",
	// 			"Resource": "arn:*:iam::*:instance-profile/*",
	// 			"Action": [
	// 				"iam:TagInstanceProfile"
	// 			],
	// 			"Condition": {
	// 				"StringLike": {
	// 					"aws:ResourceTag/karpenter.k8s.aws/ec2nodeclass": "*",
	// 					"aws:RequestTag/karpenter.k8s.aws/ec2nodeclass": "*"
	// 				}
	// 			}
	// 		},
	// 		{
	// 			"Sid": "AllowScopedInstanceProfileActions",
	// 			"Effect": "Allow",
	// 			"Resource": "arn:*:iam::*:instance-profile/*",
	// 			"Action": [
	// 				"iam:AddRoleToInstanceProfile",
	// 				"iam:RemoveRoleFromInstanceProfile",
	// 				"iam:DeleteInstanceProfile"
	// 			],
	// 			"Condition": {
	// 				"StringLike": {
	// 					"aws:ResourceTag/karpenter.k8s.aws/ec2nodeclass": "*"
	// 				}
	// 			}
	// 		},
	// 		{
	// 			"Sid": "AllowInstanceProfileReadActions",
	// 			"Effect": "Allow",
	// 			"Resource": "arn:*:iam::*:instance-profile/*",
	// 			"Action": "iam:GetInstanceProfile"
	// 		},
	// 		{
	// 			"Sid": "AllowUnscopedInstanceProfileListAction",
	// 			"Effect": "Allow",
	// 			"Resource": "*",
	// 			"Action": "iam:ListInstanceProfiles"
	// 		}
	// 	]
	// }
	//
	// +required
	// +kubebuilder:validation:XValidation:rule="self.matches('^arn:(aws|aws-cn|aws-us-gov):iam::[0-9]{12}:role/.+$')",message="roleARN must be a valid AWS IAM role ARN (e.g. arn:aws:iam::123456789012:role/MyRole)"
	// +kubebuilder:validation:MaxLength=2048
	RoleARN string `json:"roleARN,omitempty"`

	// interruptionQueueName is the name of the SQS queue from which Karpenter reads
	// EC2 interruption events to drain and replace affected nodes ahead of time.
	// When omitted, interruption handling is disabled.
	// It must be an SQS queue name, not a URL or ARN: at most 80 characters in total,
	// consisting of alphanumeric characters, '-' or '_', with an optional '.fifo' suffix.
	// The queue must be in the same AWS account as the roleARN role and in the region
	// set in spec.platform.aws.region, and be used only by this cluster's Karpenter,
	// which deletes every message it receives.
	// The roleARN role needs sqs:GetQueueUrl, sqs:ReceiveMessage and sqs:DeleteMessage
	// on the queue, plus kms:Decrypt on its key if the queue uses SSE-KMS.
	//
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=80
	// +kubebuilder:validation:XValidation:rule=`self.matches('^[a-zA-Z0-9_-]+(\\.fifo)?$')`,message="interruptionQueueName must consist of alphanumeric characters, '-' or '_', with an optional '.fifo' suffix"
	InterruptionQueueName string `json:"interruptionQueueName,omitempty"`
}

// KarpenterAzureConfig specifies Azure-specific configuration for the Karpenter provisioner.
type KarpenterAzureConfig struct {
	// clientID is the client ID of the user-assigned managed identity Karpenter uses
	// to provision and manage Azure VMs in the hosted cluster's subscription.
	//
	// The identity must have a federated credential that trusts the hosted cluster
	// OIDC issuer for subject system:serviceaccount:kube-system:karpenter.
	//
	// The identity must be granted Virtual Machine Contributor, Network Contributor,
	// and Managed Identity Operator on the cluster resource group (and Network Contributor
	// on the VNet resource group when it differs).
	//
	// The client ID must be a valid UUID. It should be 5 groups of hyphen separated hexadecimal characters in the form 8-4-4-4-12.
	// +required
	ClientID AzureClientID `json:"clientID,omitempty"`
}

const (
	// ProvisionerKarpenter indicates that Karpenter is used for automatic node provisioning.
	ProvisionerKarpenter Provisioner = "Karpenter"
)

// Provisioner is the name of a supported node provisioner.
type Provisioner string

// Configures when and how to scale down cluster nodes.
type ScaleDownConfig struct {
	// delayAfterAddSeconds sets how long after scale up the scale down evaluation resumes in seconds.
	// It must be between 0 and 86400 (24 hours).
	// When set to 0, this means scale down evaluation will resume immediately after scale up, without any delay.
	// When omitted, the autoscaler defaults to 600s (10 minutes).
	//
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=86400
	// +optional
	DelayAfterAddSeconds *int32 `json:"delayAfterAddSeconds,omitempty"`

	// delayAfterDeleteSeconds sets how long after node deletion, scale down evaluation resumes, defaults to scan-interval.
	// It must be between 0 and 86400 (24 hours).
	// When set to 0, this means scale down evaluation will resume immediately after node deletion, without any delay.
	// When omitted, the autoscaler defaults to 0s.
	//
	// When scaling is set to ScaleUpAndScaleDown and resourceLimits configures a minimum greater than 0
	// for any resource type, this field must be explicitly set to at least 60 seconds.
	// This requirement does not apply when scaling is ScaleUpOnly.
	//
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=86400
	// +optional
	DelayAfterDeleteSeconds *int32 `json:"delayAfterDeleteSeconds,omitempty"`

	// delayAfterFailureSeconds sets how long after a scale down failure, scale down evaluation resumes.
	// It must be between 0 and 86400 (24 hours).
	// When set to 0, this means scale down evaluation will resume immediately after a scale down failure, without any delay.
	// When omitted, the autoscaler defaults to 180s (3 minutes).
	//
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=86400
	// +optional
	DelayAfterFailureSeconds *int32 `json:"delayAfterFailureSeconds,omitempty"`

	// unneededDurationSeconds establishes how long a node should be unneeded before it is eligible for scale down in seconds.
	// It must be between 0 and 86400 (24 hours).
	// When omitted, the autoscaler defaults to 600s (10 minutes).
	//
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=86400
	// +optional
	UnneededDurationSeconds *int32 `json:"unneededDurationSeconds,omitempty"`

	// utilizationThresholdPercent determines the node utilization level, defined as sum of requested resources divided by capacity, below which a node can be considered for scale down.
	// The value represents a percentage from 0 to 100.
	// When set to 0, this means nodes will only be considered for scale down if they are completely idle (0% utilization).
	// When set to 100, this means nodes will be considered for scale down regardless of their utilization level.
	// A value between 0 and 100 represents the utilization threshold below which a node can be considered for scale down.
	// When omitted, the autoscaler defaults to 50%.
	//
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	UtilizationThresholdPercent *int32 `json:"utilizationThresholdPercent,omitempty"`

	// nodeTerminationPolicy controls whether the autoscaler marks a node unschedulable before
	// draining and terminating it during scale-down.
	// Valid values are Cordon and DoNotCordon.
	// When set to Cordon, the node is marked unschedulable before it is drained and terminated,
	// so no new pods are scheduled onto a node that is about to go away.
	// When set to DoNotCordon, the node is drained and terminated without first being marked
	// unschedulable.
	// When omitted, this means no opinion, and the platform is left to choose a reasonable default,
	// which is subject to change over time. The current default is Cordon.
	//
	// +optional
	// +openshift:enable:FeatureGate=HostedClusterAutoscalerConfiguration
	NodeTerminationPolicy NodeTerminationPolicy `json:"nodeTerminationPolicy,omitempty"`

	// nodesWithLocalStoragePolicy controls whether nodes running pods with local storage, such as
	// EmptyDir or HostPath volumes, are eligible for scale-down.
	// Valid values are Delete and Skip.
	// When set to Delete, the autoscaler may remove such nodes like any other node, and any data
	// held in the local storage of the pods running on them is lost.
	// When set to Skip, such nodes are protected from scale-down.
	// When omitted, this defaults to Delete, so local storage data may be lost during scale-down.
	//
	// +optional
	// +openshift:enable:FeatureGate=HostedClusterAutoscalerConfiguration
	NodesWithLocalStoragePolicy NodesWithLocalStoragePolicy `json:"nodesWithLocalStoragePolicy,omitempty"`

	// daemonSetUtilization controls whether DaemonSet pod resource requests count toward node
	// utilization when the autoscaler decides whether a node is underutilized enough to scale down.
	// Valid values are Include and Exclude.
	// When set to Include, DaemonSet pod requests count toward node utilization, so a node running
	// only DaemonSet pods may still look utilized and be kept.
	// When set to Exclude, DaemonSet pod requests are left out of node utilization, so a node running
	// only DaemonSet pods looks idle and becomes eligible for scale-down.
	// When omitted, this means no opinion, and the platform is left to choose a reasonable default,
	// which is subject to change over time. The current default is Include.
	//
	// +optional
	// +openshift:enable:FeatureGate=HostedClusterAutoscalerConfiguration
	DaemonSetUtilization DaemonSetUtilizationPolicy `json:"daemonSetUtilization,omitempty"`
}

// ExpanderString contains the name of an expander to be used by the cluster autoscaler.
// +kubebuilder:validation:Enum=LeastWaste;Priority;Random
type ExpanderString string

// These constants define the valid values for an ExpanderString
const (
	LeastWasteExpander ExpanderString = "LeastWaste" // Selects the node group with the least idle resources.
	PriorityExpander   ExpanderString = "Priority"   // Selects the node group with the highest priority.
	RandomExpander     ExpanderString = "Random"     // Selects a node group randomly.
)

// ScalingType defines the scaling behavior for the cluster autoscaler.
// +kubebuilder:validation:Enum=ScaleUpOnly;ScaleUpAndScaleDown
type ScalingType string

const (
	// ScaleUpOnly means the autoscaler will only scale up nodes, never scale down.
	ScaleUpOnly ScalingType = "ScaleUpOnly"

	// ScaleUpAndScaleDown means the autoscaler will both scale up and scale down nodes.
	ScaleUpAndScaleDown ScalingType = "ScaleUpAndScaleDown"
)

// NodesWithLocalStoragePolicy controls whether nodes running pods with local storage are
// eligible for scale-down.
// +kubebuilder:validation:Enum=Delete;Skip
type NodesWithLocalStoragePolicy string

const (
	// NodesWithLocalStorageDelete allows nodes running pods with local storage to be
	// scaled down like any other node.
	NodesWithLocalStorageDelete NodesWithLocalStoragePolicy = "Delete"

	// NodesWithLocalStorageSkip protects nodes running pods with local storage from scale-down.
	NodesWithLocalStorageSkip NodesWithLocalStoragePolicy = "Skip"
)

// SimilarNodePoolsBalancingPolicy controls whether the autoscaler balances scale-up across
// similar NodePools.
// +kubebuilder:validation:Enum=Balance;DoNotBalance
type SimilarNodePoolsBalancingPolicy string

const (
	// SimilarNodePoolsBalancingBalance directs the autoscaler to automatically identify similar
	// NodePools and keep them at similar sizes when scaling up.
	SimilarNodePoolsBalancingBalance SimilarNodePoolsBalancingPolicy = "Balance"

	// SimilarNodePoolsBalancingDoNotBalance disables balancing across NodePools: each scale-up is
	// placed without regard to the size of similar NodePools.
	SimilarNodePoolsBalancingDoNotBalance SimilarNodePoolsBalancingPolicy = "DoNotBalance"
)

// DaemonSetUtilizationPolicy controls whether DaemonSet pod resource requests count toward
// node utilization when evaluating scale-down.
// +kubebuilder:validation:Enum=Include;Exclude
type DaemonSetUtilizationPolicy string

const (
	// DaemonSetUtilizationInclude counts DaemonSet pod resource requests toward node utilization.
	DaemonSetUtilizationInclude DaemonSetUtilizationPolicy = "Include"

	// DaemonSetUtilizationExclude leaves DaemonSet pod resource requests out of node utilization.
	DaemonSetUtilizationExclude DaemonSetUtilizationPolicy = "Exclude"
)

// NodeTerminationPolicy controls whether the autoscaler marks a node unschedulable before
// draining and terminating it during scale-down.
// +kubebuilder:validation:Enum=Cordon;DoNotCordon
type NodeTerminationPolicy string

const (
	// NodeTerminationPolicyCordon directs the autoscaler to mark a node unschedulable before
	// draining and terminating it during scale-down.
	NodeTerminationPolicyCordon NodeTerminationPolicy = "Cordon"

	// NodeTerminationPolicyDoNotCordon directs the autoscaler to drain and terminate a node
	// during scale-down without first marking it unschedulable.
	NodeTerminationPolicyDoNotCordon NodeTerminationPolicy = "DoNotCordon"
)

// ScaleUpConfig configures the behavior of the Cluster Autoscaler scale up operation.
// At least one field must be set.
// +kubebuilder:validation:MinProperties=1
type ScaleUpConfig struct {
	// newPodScaleUpDelaySeconds delays scale-up evaluation for pods younger than this many seconds,
	// measured from the pod's creation timestamp on the guest cluster. This is useful for short-lived,
	// bursty, or batch workloads that should not trigger scale-up before they have a chance to be
	// scheduled on existing capacity.
	// The value must be between 0 and 3600 (1 hour).
	// When set to 0, pods are considered for scale-up as soon as they are created, without any delay.
	// When omitted, this means no opinion, and the platform is left to choose a reasonable default,
	// which is subject to change over time. The current default is 0 seconds.
	//
	// A shorter per-pod "cluster-autoscaler.kubernetes.io/pod-scale-up-delay" annotation on an
	// individual pod cannot override this value; the autoscaler keeps the longer of the two delays.
	//
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3600
	NewPodScaleUpDelaySeconds *int32 `json:"newPodScaleUpDelaySeconds,omitempty"`

	// similarNodePoolsBalancing controls whether the autoscaler tries to keep similar NodePools,
	// meaning NodePools with the same instance type and labels, at similar sizes when scaling up.
	// Valid values are Balance and DoNotBalance.
	// When set to Balance, the autoscaler spreads scale-up across similar NodePools to keep them at
	// similar sizes. Balancing is applied only when scaling up; NodePools that become unbalanced
	// through scale-down are not rebalanced.
	// When set to DoNotBalance, each scale-up is placed without regard to the size of similar NodePools.
	// When omitted, this defaults to Balance.
	//
	// +optional
	SimilarNodePoolsBalancing SimilarNodePoolsBalancingPolicy `json:"similarNodePoolsBalancing,omitempty"`
}

// ResourceLimits specifies cluster-wide bounds on aggregate guest-cluster node resources,
// across all NodePools. Maximums cap scale-up and minimums are floors that scale-down must
// preserve.
// At least one of cores, memory or gpus must be set.
//
// When scaling is ScaleUpAndScaleDown and any minimum here is greater than 0,
// ClusterAutoscaling.scaleDown.delayAfterDeleteSeconds must be explicitly set to at least
// 60 seconds. This does not apply when scaling is ScaleUpOnly,
// since scale-down is disabled in that mode.
//
// +kubebuilder:validation:MinProperties=1
type ResourceLimits struct {
	// cores bounds the total CPU cores, in whole cores, across all guest-cluster nodes.
	// Its maximum caps scale-up and its minimum is a floor that scale-down must preserve.
	// When omitted, this means no opinion, and the platform is left to choose a reasonable default,
	// which is subject to change over time. The current default is a minimum of 0 and a maximum
	// of 320000 cores.
	//
	// +optional
	Cores ResourceRange `json:"cores,omitzero"`

	// memory bounds the total memory, in whole GiB, across all guest-cluster nodes.
	// Its maximum caps scale-up and its minimum is a floor that scale-down must preserve.
	// When omitted, this means no opinion, and the platform is left to choose a reasonable default,
	// which is subject to change over time. The current default is a minimum of 0 and a maximum
	// of 6400000 GiB.
	//
	// +optional
	Memory ResourceRange `json:"memory,omitzero"`

	// gpus bounds the total number of GPU devices of each listed type across all
	// guest-cluster nodes. Each entry's maximum caps scale-up and its minimum is a floor
	// that scale-down must preserve. Each entry's type must match the value of the
	// "cluster-api/accelerator" label that administrators set on the GPU-capable NodePool
	// and that is applied to its guest Nodes.
	// At most one entry may be listed per GPU type, and between 1 and 64 entries may be
	// listed in total.
	// When omitted, no GPU limits are applied.
	//
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	GPUs []GPULimit `json:"gpus,omitempty"`
}

// ResourceRange specifies a minimum and maximum bound, in whole units, for a cluster-wide
// CPU or memory resource limit. Both bounds are required, so a minimum of zero must be stated
// explicitly rather than inferred from an omitted field. min must not be greater than max.
// +kubebuilder:validation:XValidation:rule="self.min <= self.max",message="min must not exceed max"
type ResourceRange struct {
	// min is the minimum amount of this resource that scale-down must preserve across all
	// guest-cluster nodes. A configured minimum prevents scale-down from reducing aggregate
	// capacity below this floor; it does not trigger scale-up to reach it.
	// The value must be between 0 and 2147483647 (inclusive) and must not be greater than max.
	//
	// +required
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=2147483647
	Min *int32 `json:"min,omitempty"`

	// max is the maximum amount of this resource allowed across all guest-cluster nodes.
	// The autoscaler will not scale up beyond this ceiling.
	// The value must be between 1 and 2147483647 (inclusive) and must not be less than min.
	//
	// +required
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=2147483647
	Max int32 `json:"max,omitempty"`
}

// GPULimit specifies a minimum and maximum bound on the number of GPU devices of a given
// accelerator type across all guest-cluster nodes. min must not be greater than max.
// +kubebuilder:validation:XValidation:rule="self.min <= self.max",message="min must not exceed max"
type GPULimit struct {
	// type identifies the GPU accelerator type this limit applies to, matching the value of
	// the "cluster-api/accelerator" label on the guest Nodes it applies to. It is a label
	// value, not a resource name.
	// The value must be between 1 and 63 characters, must consist of alphanumeric characters,
	// '-', '_' or '.', and must start and end with an alphanumeric character.
	// The values "cpu" and "memory" are reserved and are rejected, because the autoscaler
	// tracks CPU, memory and GPU limits under the same set of names, so a GPU entry using
	// either name would overwrite the corresponding CPU or memory limit.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$')",message="type must be a valid label value"
	// +kubebuilder:validation:XValidation:rule="self != 'cpu' && self != 'memory'",message="type must not be \"cpu\" or \"memory\""
	Type string `json:"type,omitempty"`

	// min is the minimum number of GPU devices of this type that scale-down must preserve
	// across all guest-cluster nodes. A configured minimum prevents scale-down from
	// reducing aggregate capacity below this floor; it does not trigger scale-up to reach
	// it.
	// The value must be between 0 and 2147483647 (inclusive) and must not be greater than max.
	//
	// +required
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=2147483647
	Min *int32 `json:"min,omitempty"`

	// max is the maximum number of GPU devices of this type allowed across all
	// guest-cluster nodes. The autoscaler will not scale up beyond this ceiling.
	// The value must be between 0 and 2147483647 (inclusive) and must not be less than min.
	// When set to 0, all scale-up of this GPU type is blocked.
	//
	// +required
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=2147483647
	Max *int32 `json:"max,omitempty"`
}

// ClusterAutoscaling specifies auto-scaling behavior that applies to all
// NodePools associated with a control plane.
// +kubebuilder:validation:XValidation:rule="self.scaling == 'ScaleUpAndScaleDown' ? true : !has(self.scaleDown)",message="scaleDown can only be set when scaling is ScaleUpAndScaleDown"
// +openshift:validation:FeatureGateAwareXValidation:featureGate=HostedClusterAutoscalerConfiguration,rule="self.scaling != 'ScaleUpAndScaleDown' || !((has(self.resourceLimits) && ((has(self.resourceLimits.cores) && self.resourceLimits.cores.min > 0) || (has(self.resourceLimits.memory) && self.resourceLimits.memory.min > 0) || (has(self.resourceLimits.gpus) && self.resourceLimits.gpus.exists(g, g.min > 0))))) || (has(self.scaleDown) && has(self.scaleDown.delayAfterDeleteSeconds) && self.scaleDown.delayAfterDeleteSeconds >= 60)",message="scaleDown.delayAfterDeleteSeconds must be explicitly set to at least 60 seconds when scaling is ScaleUpAndScaleDown and resourceLimits configures a minimum greater than 0 for cores, memory, or any gpu type"
type ClusterAutoscaling struct {
	// scaling defines the scaling behavior for the cluster autoscaler.
	// ScaleUpOnly means the autoscaler will only scale up nodes, never scale down.
	// ScaleUpAndScaleDown means the autoscaler will both scale up and scale down nodes.
	// When set to ScaleUpAndScaleDown, the scaleDown field can be used to configure scale down behavior.
	//
	// Note: This field is only supported in OpenShift versions 4.19 and above.
	//
	// +kubebuilder:default=ScaleUpAndScaleDown
	// +optional
	Scaling ScalingType `json:"scaling,omitempty"`

	// scaleDown configures the behavior of the Cluster Autoscaler scale down operation.
	// This field is only valid when scaling is set to ScaleUpAndScaleDown.
	//
	// +optional
	ScaleDown *ScaleDownConfig `json:"scaleDown,omitempty"`

	// balancingIgnoredLabels sets "--balancing-ignore-label <label name>" flag on cluster-autoscaler for each listed label.
	// This option specifies labels that cluster autoscaler should ignore when considering node group similarity.
	// For example, if you have nodes with "topology.ebs.csi.aws.com/zone" label, you can add name of this label here
	// to prevent cluster autoscaler from splitting nodes into different node groups based on its value.
	//
	// HyperShift automatically appends platform-specific balancing ignore labels:
	// - AWS: "lifecycle", "k8s.amazonaws.com/eniConfig", "topology.k8s.aws/zone-id"
	// - Azure: "agentpool", "kubernetes.azure.com/agentpool"
	// - Common:
	//   - "hypershift.openshift.io/nodePool"
	//   - "topology.ebs.csi.aws.com/zone"
	//   - "topology.disk.csi.azure.com/zone"
	//   - "ibm-cloud.kubernetes.io/worker-id"
	//   - "vpc-block-csi-driver-labels"
	// These labels are added by default and do not need to be manually specified.
	//
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=317
	// +kubebuilder:validation:XValidation:rule="self.all(l, l.matches('^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\\\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[a-zA-Z0-9]([a-zA-Z0-9_.-]{0,61}[a-zA-Z0-9])?$'))", message="Each balancingIgnoredLabels item must be a valid label key"
	// +optional
	BalancingIgnoredLabels []string `json:"balancingIgnoredLabels,omitempty"`

	// maxNodesTotal is the maximum allowable number of nodes for the Autoscaler scale out to be operational.
	// The autoscaler will not grow the cluster beyond this number.
	// If omitted, the autoscaler will not have a maximum limit.
	// number.
	//
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxNodesTotal *int32 `json:"maxNodesTotal,omitempty"`

	// maxPodGracePeriod is the maximum seconds to wait for graceful pod
	// termination before scaling down a NodePool. The default is 600 seconds.
	//
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxPodGracePeriod *int32 `json:"maxPodGracePeriod,omitempty"`

	// maxNodeProvisionTime is the maximum time to wait for node provisioning
	// before considering the provisioning to be unsuccessful, expressed as a Go
	// duration string. The default is 15 minutes.
	//
	// +kubebuilder:validation:Pattern=^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$
	// +optional
	// +kubebuilder:validation:MaxLength=100
	MaxNodeProvisionTime string `json:"maxNodeProvisionTime,omitempty"`

	// maxFreeDifferenceRatioPercent sets the maximum difference ratio for free resources between similar node groups. This parameter controls how strict the similarity check is when comparing node groups for load balancing.
	// The value represents a percentage from 0 to 100.
	// When set to 0, this means node groups must have exactly the same free resources to be considered similar (no difference allowed).
	// When set to 100, this means node groups will be considered similar regardless of their free resource differences (any difference allowed).
	// A value between 0 and 100 represents the maximum allowed difference ratio for free resources between node groups to be considered similar.
	// When omitted, the autoscaler defaults to 10%.
	// This affects the "--max-free-difference-ratio" flag on cluster-autoscaler.
	//
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxFreeDifferenceRatioPercent *int32 `json:"maxFreeDifferenceRatioPercent,omitempty"`

	// podPriorityThreshold enables users to schedule "best-effort" pods, which
	// shouldn't trigger autoscaler actions, but only run when there are spare
	// resources available. The default is -10.
	//
	// See the following for more details:
	// https://github.com/kubernetes/autoscaler/blob/master/cluster-autoscaler/FAQ.md#how-does-cluster-autoscaler-work-with-pod-priority-and-preemption
	//
	// +optional
	PodPriorityThreshold *int32 `json:"podPriorityThreshold,omitempty"`

	// expanders guide the autoscaler in choosing node groups during scale-out.
	// Sets the order of expanders for scaling out node groups.
	// Options include:
	// * LeastWaste - selects the group with minimal idle CPU and memory after scaling.
	// * Priority - selects the group with the highest user-defined priority.
	// * Random - selects a group randomly.
	// If not specified, `[Priority, LeastWaste]` is the default.
	// Maximum of 3 expanders can be specified.
	// +kubebuilder:validation:MaxItems=3
	// +kubebuilder:validation:MinItems=1
	//
	// +optional
	Expanders []ExpanderString `json:"expanders,omitempty"`

	// kubeClientQPS sets the "--kube-client-qps" flag on cluster-autoscaler.
	// Controls the maximum queries-per-second the autoscaler may send to the
	// kube-apiserver. Valid values are -1 through 1000.
	// When set to -1, client-side rate limiting is disabled.
	// When set to 0, the flag is passed but client-go applies its default QPS of 5.
	// When omitted, HyperShift sets the flag to 200. An explicit value overrides this default.
	//
	// +kubebuilder:validation:Minimum=-1
	// +kubebuilder:validation:Maximum=1000
	// +optional
	KubeClientQPS *int32 `json:"kubeClientQPS,omitempty"`

	// kubeClientBurst sets the "--kube-client-burst" flag on cluster-autoscaler.
	// Controls the maximum burst of queries to the kube-apiserver.
	// Valid values are 1 through 2000.
	// When omitted, HyperShift sets the flag to 300. An explicit value overrides this default.
	//
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=2000
	// +optional
	KubeClientBurst int32 `json:"kubeClientBurst,omitempty"`

	// resourceLimits bounds the aggregate CPU, memory, and GPU resources across all
	// guest-cluster nodes. Each limit has both a maximum and a minimum, so this field
	// affects both scale-up and scale-down: the autoscaler blocks scale-up of any NodePool
	// once a configured maximum would be exceeded, and it does not scale down below a
	// configured minimum. maxNodesTotal and each configured resourceLimits maximum are
	// independent, cluster-wide ceilings that apply in addition to each NodePool's own
	// autoScaling.max; the core or memory budget is shared across NodePools, not a
	// separate allowance for each one.
	//
	// When scaling is ScaleUpAndScaleDown and any minimum here is greater than 0,
	// scaleDown.delayAfterDeleteSeconds must be explicitly set to at least 60 seconds.
	//
	// When omitted, no additional resource limits are applied beyond maxNodesTotal and
	// NodePool bounds.
	//
	// +optional
	// +openshift:enable:FeatureGate=HostedClusterAutoscalerConfiguration
	ResourceLimits ResourceLimits `json:"resourceLimits,omitzero"`

	// scaleUp configures the behavior of the Cluster Autoscaler scale up operation.
	// At least one field must be set when scaleUp is specified.
	//
	// +optional
	// +openshift:enable:FeatureGate=HostedClusterAutoscalerConfiguration
	ScaleUp ScaleUpConfig `json:"scaleUp,omitzero"`

	// logLevel sets the log verbosity of the hosted cluster's autoscaler. This is a top-level field,
	// independent of scaling, scaleDown, and scaleUp: it changes only the autoscaler container's own log
	// output, not scaling policy, the control plane operator's logs, or guest control-plane logs.
	// Valid values are Normal, Debug, Trace and TraceAll.
	// When set to Normal, standard operational log messages are produced for auditing and common operations.
	// When set to Debug, more verbose logging is enabled for diagnosing problems.
	// When set to Trace, very verbose logging is enabled including function-level tracing.
	// When set to TraceAll, the most verbose logging is used, which can cause significant performance
	// impact and produce large volumes of logs.
	// When omitted, this defaults to Debug.
	//
	// +optional
	// +openshift:enable:FeatureGate=HostedClusterAutoscalerConfiguration
	LogLevel LogLevel `json:"logLevel,omitempty"`
}

// EtcdManagementType is a enum specifying the strategy for managing the cluster's etcd instance
// +kubebuilder:validation:Enum=Managed;Unmanaged
type EtcdManagementType string

const (
	// Managed means HyperShift should provision and operator the etcd cluster
	// automatically.
	Managed EtcdManagementType = "Managed"

	// Unmanaged means HyperShift will not provision or manage the etcd cluster,
	// and the user is responsible for doing so.
	Unmanaged EtcdManagementType = "Unmanaged"
)

// EtcdSpec specifies configuration for a control plane etcd cluster.
// +kubebuilder:validation:XValidation:rule="self.managementType == 'Managed' ? has(self.managed) : !has(self.managed)",message="Only managed configuration must be set when managementType is Managed"
// +kubebuilder:validation:XValidation:rule="self.managementType == 'Unmanaged' ? has(self.unmanaged) : !has(self.unmanaged)",message="Only unmanaged configuration must be set when managementType is Unmanaged"
type EtcdSpec struct {
	// managementType defines how the etcd cluster is managed.
	// This can be either Managed or Unmanaged.
	// This field is immutable.
	// +unionDiscriminator
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="managementType is immutable"
	// +required
	// +immutable
	ManagementType EtcdManagementType `json:"managementType"`

	// managed specifies the behavior of an etcd cluster managed by HyperShift.
	//
	// +optional
	// +immutable
	Managed *ManagedEtcdSpec `json:"managed,omitempty"`

	// unmanaged specifies configuration which enables the control plane to
	// integrate with an externally managed etcd cluster.
	//
	// +optional
	// +immutable
	Unmanaged *UnmanagedEtcdSpec `json:"unmanaged,omitempty"`
}

// ManagedEtcdSpec specifies the behavior of an etcd cluster managed by
// HyperShift.
// +openshift:validation:FeatureGateAwareXValidation:featureGate=EtcdSharding,rule="has(oldSelf.shards) == has(self.shards)",message="shards cannot be added or removed after creation"
// +openshift:validation:FeatureGateAwareXValidation:featureGate=EtcdSharding,rule="!has(self.shards) || (has(self.storage.restoreSnapshotURL) ? self.shards.all(s, has(s.restoreSnapshotURL) || (has(s.storage) ? s.storage.type == 'EmptyDir' : self.storage.type == 'EmptyDir')) : self.shards.all(s, !has(s.restoreSnapshotURL)))",message="when shards are configured, restoreSnapshotURL must be set on every persistent shard (or none of them): an incomplete restore mapping is rejected so a control plane cannot boot with partial data"
type ManagedEtcdSpec struct {
	// storage specifies how etcd data is persisted.
	// +required
	// +kubebuilder:validation:XValidation:rule="has(self.restoreSnapshotURL) == has(oldSelf.restoreSnapshotURL)",message="restoreSnapshotURL cannot be added or removed after creation"
	Storage ManagedEtcdStorageSpec `json:"storage"`

	// backup defines the backup configuration for managed etcd, including
	// optional KMS key settings for artifact encryption in cloud storage.
	// This configuration is only used when an HCPEtcdBackup CR exists.
	// +optional
	// +openshift:enable:FeatureGate=HCPEtcdBackup
	Backup HCPEtcdBackupConfig `json:"backup,omitzero"`

	// scheduling specifies scheduling constraints for the default etcd shard pods.
	// +optional
	// +openshift:enable:FeatureGate=EtcdSharding
	Scheduling EtcdShardSchedulingSpec `json:"scheduling,omitzero"`

	// shards defines additional etcd shards for resource-level routing.
	// The existing storage and scheduling fields above configure
	// the default shard (catch-all for all resources not explicitly
	// routed). Entries in this list define non-default shards,
	// each deployed as an independent StatefulSet and ControlPlaneComponent.
	// Minimum 1, maximum 10 entries. Resources must not overlap across
	// shards. Immutable after creation: shards cannot be added, removed,
	// or reordered.
	//
	// +optional
	// +openshift:enable:FeatureGate=EtcdSharding
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:XValidation:rule="self.all(s1, self.all(s2, s1.name == s2.name || !s1.resources.exists(r, s2.resources.exists(q, r.apiGroup == q.apiGroup && r.resource == q.resource))))",message="resources must not overlap across shards"
	// +kubebuilder:validation:XValidation:rule="self.size() == oldSelf.size()",message="shards cannot be added or removed after creation"
	// +kubebuilder:validation:XValidation:rule="oldSelf.all(old, self.exists(cur, cur.name == old.name))",message="existing shards cannot be replaced"
	Shards []ManagedEtcdShardSpec `json:"shards,omitempty"`
}

// ManagedEtcdStorageType is a storage type for an etcd cluster.
//
// +kubebuilder:validation:Enum=PersistentVolume
type ManagedEtcdStorageType string

const (
	// PersistentVolumeEtcdStorage uses PersistentVolumes for etcd storage.
	PersistentVolumeEtcdStorage ManagedEtcdStorageType = "PersistentVolume"
)

var DefaultPersistentVolumeEtcdStorageSize resource.Quantity = resource.MustParse("8Gi")

// ManagedEtcdStorageSpec describes the storage configuration for etcd data.
type ManagedEtcdStorageSpec struct {
	// type is the kind of persistent storage implementation to use for etcd.
	// Only PersistentVolume is supported at the moment.
	// +immutable
	// +required
	// +unionDiscriminator
	Type ManagedEtcdStorageType `json:"type"`

	// persistentVolume is the configuration for PersistentVolume etcd storage.
	// With this implementation, a PersistentVolume will be allocated for every
	// etcd member (either 1 or 3 depending on the HostedCluster control plane
	// availability configuration).
	//
	// +optional
	PersistentVolume *PersistentVolumeEtcdStorageSpec `json:"persistentVolume,omitempty"`

	// restoreSnapshotURL allows an optional URL to be provided where
	// an etcd snapshot can be downloaded, for example a pre-signed URL
	// referencing a storage service.
	// This snapshot will be restored on initial startup, only when the etcd PV
	// is empty.
	// The URL must use the https scheme: s3:// URLs must be presigned to https
	// before being injected (the OADP plugin does this automatically), because
	// the restore init container fetches the snapshot with curl.
	//
	// +optional
	// +immutable
	// +listType=set
	// +kubebuilder:validation:MaxItems=1
	// +kubebuilder:validation:items:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="self.size() <= 1", message="RestoreSnapshotURL shouldn't contain more than 1 entry"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="restoreSnapshotURL is immutable"
	// +kubebuilder:validation:XValidation:rule="self.size() == 0 || self[0].matches('^https://[^/]+')", message="restoreSnapshotURL must be a valid URL with scheme https and a non-empty authority"
	RestoreSnapshotURL []string `json:"restoreSnapshotURL,omitempty"`
}

// PersistentVolumeEtcdStorageSpec is the configuration for PersistentVolume
// etcd storage.
type PersistentVolumeEtcdStorageSpec struct {
	// storageClassName is the StorageClass of the data volume for each etcd member.
	// See https://kubernetes.io/docs/concepts/storage/persistent-volumes#class-1.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="storageClassName is immutable"
	// +optional
	// +immutable
	// +kubebuilder:validation:MaxLength=255
	// TODO(alberto): This shouldn't really be a pointer. There's no real different semantic for nil and empty string. Revisit all pointer vs non-pointer choices.
	StorageClassName *string `json:"storageClassName,omitempty"`

	// size is the minimum size of the data volume for each etcd member.
	// Default is 8Gi.
	// This field is immutable
	// +optional
	// +kubebuilder:default="8Gi"
	// +immutable
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="Etcd PV storage size is immutable"
	Size *resource.Quantity `json:"size,omitempty"`
}

// UnmanagedEtcdSpec specifies configuration which enables the control plane to
// integrate with an externally managed etcd cluster.
// +openshift:validation:FeatureGateAwareXValidation:featureGate=EtcdSharding,rule="has(oldSelf.shards) == has(self.shards)",message="shards cannot be added or removed after creation"
type UnmanagedEtcdSpec struct {
	// endpoint is the full etcd cluster client endpoint HTTPS URL. For example:
	//
	//     https://etcd-client:2379
	//
	// The tls field is required to authenticate to and verify the etcd endpoint.
	//
	// +kubebuilder:validation:Pattern=`^https://`
	// +kubebuilder:validation:MaxLength=255
	// +required
	Endpoint string `json:"endpoint"`

	// tls specifies the required TLS configuration for the HTTPS etcd client endpoint.
	// +required
	TLS EtcdTLSConfig `json:"tls"`

	// shards defines additional etcd shards for resource-level routing.
	// The top-level endpoint and tls fields define the default shard
	// (the catch-all for all resources not explicitly routed). Entries
	// in this list define non-default shards, each with its own endpoint
	// and TLS configuration.
	// Minimum 1, maximum 10 entries. Resources must not overlap across
	// shards. Immutable after creation: shards cannot be added, removed,
	// or reordered.
	// +optional
	// +openshift:enable:FeatureGate=EtcdSharding
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:XValidation:rule="self.all(s1, self.all(s2, s1.name == s2.name || !s1.resources.exists(r, s2.resources.exists(q, r.apiGroup == q.apiGroup && r.resource == q.resource))))",message="resources must not overlap across shards"
	// +kubebuilder:validation:XValidation:rule="self.size() == oldSelf.size()",message="shards cannot be added or removed after creation"
	// +kubebuilder:validation:XValidation:rule="oldSelf.all(old, self.exists(cur, cur.name == old.name))",message="existing shards cannot be replaced"
	Shards []UnmanagedEtcdShardSpec `json:"shards,omitempty"`
}

// EtcdTLSConfig specifies TLS configuration for HTTPS etcd client endpoints.
type EtcdTLSConfig struct {
	// clientSecret refers to a secret for client mTLS authentication with the etcd cluster.
	// The secret must contain all three of the following key/value pairs:
	//
	//     etcd-client-ca.crt: CA bundle used to verify the etcd server certificate
	//     etcd-client.crt: Client certificate used to authenticate to etcd
	//     etcd-client.key: Private key for the client certificate
	// +required
	ClientSecret corev1.LocalObjectReference `json:"clientSecret"`
}

// EtcdShardResource identifies a Kubernetes resource type to be routed to an
// etcd shard. It is used to build the KAS --etcd-servers-overrides flag.
// The combination of apiGroup and resource uniquely identifies a resource type.
//
// Routing only takes effect for resource types compiled into the
// kube-apiserver binary (built-in types such as events, pods, or
// coordination.k8s.io/leases). This is a kube-apiserver limitation:
// --etcd-servers-overrides does not apply to other resource types. In
// particular, resources backed by CustomResourceDefinitions and resources
// served by aggregated API servers (such as the openshift.io groups served
// by openshift-apiserver and oauth-apiserver) are NOT routed: entries for
// such resources are accepted but have no effect, and their data remains in
// the default shard while the configured shard stays empty.
type EtcdShardResource struct {
	// apiGroup is the API group of the resource (e.g., "coordination.k8s.io"
	// for leases). An empty string designates the core API group (e.g.,
	// events, pods, configmaps). For core-group resources, specify
	// apiGroup: "" explicitly (e.g., {apiGroup: "", resource: "events"}).
	// When non-empty, must be at most 253 characters in length and consist
	// of only lowercase alphanumeric characters, hyphens and periods. Each
	// period separated segment must start and end with an alphanumeric
	// character.
	// +required
	// +kubebuilder:validation:MinLength=0
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == '' || self.matches('^[a-z0-9]([a-z0-9-]*[a-z0-9])?([.][a-z0-9]([a-z0-9-]*[a-z0-9])?)*$')",message="apiGroup must be a valid DNS subdomain (lowercase alphanumeric, hyphens, dots)"
	APIGroup *string `json:"apiGroup,omitempty"`

	// resource is the plural resource name (e.g., "events", "leases",
	// "configmaps"). Must be a valid DNS label (RFC 1123): lowercase
	// alphanumeric characters or hyphens, starting and ending with an
	// alphanumeric character, max 63 characters.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([a-z0-9-]*[a-z0-9])?$')",message="resource must be a valid DNS label (lowercase alphanumeric, hyphens)"
	Resource string `json:"resource,omitempty"`
}

// ManagedEtcdShardSpec defines the configuration for a single etcd shard
// within a managed etcd deployment.
// +kubebuilder:validation:XValidation:rule="has(oldSelf.storage) == has(self.storage)",message="storage cannot be added or removed after creation"
// +kubebuilder:validation:XValidation:rule="!has(self.restoreSnapshotURL) || !has(self.storage) || self.storage.type != 'EmptyDir'",message="restoreSnapshotURL is not supported for EmptyDir shards"
// +kubebuilder:validation:XValidation:rule="has(oldSelf.restoreSnapshotURL) == has(self.restoreSnapshotURL)",message="restoreSnapshotURL cannot be added or removed after creation"
type ManagedEtcdShardSpec struct {
	// name is a unique identifier for this shard. It is used to derive
	// resource names (e.g., StatefulSet "etcd-{name}", Service
	// "etcd-client-{name}"), and it is the identity reported for the shard in
	// HCPEtcdBackup.status.shardSnapshots (the default shard is reported as
	// "default" instead).
	// Must be a valid DNS1123 label (lowercase alphanumeric with hyphens,
	// starting and ending with an alphanumeric character), max 48 characters.
	// Must not be "default", which is reserved for the default shard.
	// Immutable once set.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=48
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="name must be a valid DNS1123 label: lowercase alphanumeric with hyphens, starting and ending with an alphanumeric character"
	// +kubebuilder:validation:XValidation:rule="self != 'default'",message="name 'default' is reserved for the default shard"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="name is immutable"
	Name string `json:"name,omitempty"`

	// resources is the list of Kubernetes resource types routed to this
	// shard. Each entry identifies a resource by its API group and plural
	// resource name. For example, events in the core group would be
	// {apiGroup: "", resource: "events"}, and leases in the coordination group would be
	// {apiGroup: "coordination.k8s.io", resource: "leases"}.
	// Only resource types built into the kube-apiserver are routed; entries
	// for CRD-backed or aggregated API resources have no effect (see
	// EtcdShardResource).
	// Minimum 1, maximum 20 entries. Immutable once set.
	// +required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=20
	// +listType=map
	// +listMapKey=apiGroup
	// +listMapKey=resource
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="resources are immutable"
	Resources []EtcdShardResource `json:"resources,omitempty"`

	// storage configures the storage backend for this shard.
	// If not specified, the shard inherits PersistentVolume storage from
	// the parent ManagedEtcdSpec.Storage. Immutable once set.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="storage is immutable"
	Storage ManagedEtcdShardStorageSpec `json:"storage,omitzero"`

	// replicas is the number of etcd replicas for this shard. Must be 1 or 3.
	// Immutable once set.
	// +required
	// +kubebuilder:validation:Enum=1;3
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="replicas is immutable"
	Replicas int32 `json:"replicas,omitempty"`

	// scheduling configures per-shard pod placement constraints. These
	// constraints are merged with the framework's control plane node
	// isolation settings (nodeSelector, tolerations, topology spread).
	// +optional
	Scheduling EtcdShardSchedulingSpec `json:"scheduling,omitzero"`

	// restoreSnapshotURL allows an optional URL to be provided where an etcd
	// snapshot for this shard can be downloaded. This snapshot will be restored
	// on initial startup, only when the shard's PV is empty.
	// When set, it must be between 1 and 2048 characters, matching the maximum
	// length of a snapshot URL recorded in HCPEtcdBackup status (presigned URLs
	// with signature query parameters can be long).
	// When omitted, the shard starts with an empty data directory and no
	// snapshot is restored.
	// It must be a URL with scheme https: s3:// URLs must be presigned to
	// https before being injected (the OADP plugin does this automatically),
	// because the restore init container fetches the snapshot with curl.
	// It is not allowed when storage.type is EmptyDir, because EmptyDir shards
	// are ephemeral and a restored snapshot would be lost on pod restart.
	// It cannot be added or removed after creation.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="restoreSnapshotURL is immutable"
	// +kubebuilder:validation:XValidation:rule="self.matches('^https://[^/]+')",message="restoreSnapshotURL must be a valid URL with scheme https and a non-empty authority"
	RestoreSnapshotURL string `json:"restoreSnapshotURL,omitempty"`
}

// ManagedEtcdShardStorageType defines the type of storage for an etcd shard.
// +kubebuilder:validation:Enum=PersistentVolume;EmptyDir
type ManagedEtcdShardStorageType string

const (
	// PersistentVolumeEtcdShardStorage uses PersistentVolumes for shard storage.
	PersistentVolumeEtcdShardStorage ManagedEtcdShardStorageType = "PersistentVolume"
	// EmptyDirEtcdShardStorage uses memory-backed EmptyDir for shard storage.
	EmptyDirEtcdShardStorage ManagedEtcdShardStorageType = "EmptyDir"
)

// ManagedEtcdShardStorageSpec configures storage for a single etcd shard.
// +kubebuilder:validation:XValidation:rule="self.type == 'PersistentVolume' ? true : !has(self.persistentVolume)",message="persistentVolume is forbidden when type is not PersistentVolume"
type ManagedEtcdShardStorageSpec struct {
	// type is the kind of storage backend to use for this shard.
	// Valid values are PersistentVolume and EmptyDir.
	// When set to PersistentVolume, a PersistentVolumeClaim is created for
	// each etcd replica via the StatefulSet volumeClaimTemplates. The
	// optional persistentVolume field can override the StorageClass for
	// this shard; when persistentVolume is omitted, the shard inherits
	// the StorageClass and size from the parent spec.etcd.managed.storage
	// configuration.
	// When set to EmptyDir, the shard uses memory-backed ephemeral
	// storage (tmpfs). Data is lost when the pod restarts. This is
	// suitable for shards holding expendable, high-churn data such as
	// events or leases.
	// +required
	// +unionDiscriminator
	Type ManagedEtcdShardStorageType `json:"type,omitempty"`

	// persistentVolume configures PVC-based storage for this shard.
	// Only valid when type is PersistentVolume.
	// When omitted and type is PersistentVolume, the shard inherits the
	// StorageClass and volume size from the parent
	// spec.etcd.managed.storage.persistentVolume configuration.
	// +optional
	PersistentVolume ManagedEtcdShardPersistentVolumeSpec `json:"persistentVolume,omitzero"`
}

// ManagedEtcdShardPersistentVolumeSpec configures PVC storage for an etcd shard.
// +kubebuilder:validation:MinProperties=1
type ManagedEtcdShardPersistentVolumeSpec struct {
	// storageClassName overrides the StorageClass for this shard's PVCs.
	// If not specified, the parent ManagedEtcdSpec's storageClassName is used.
	// Must be a valid DNS1123 subdomain (lowercase alphanumeric, hyphens, or
	// dots, starting and ending with an alphanumeric character), max 253
	// characters.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$')",message="storageClassName must be a valid DNS1123 subdomain"
	StorageClassName string `json:"storageClassName,omitempty"`
}

// EtcdShardSchedulingSpec configures pod placement for a single etcd shard.
// +kubebuilder:validation:MinProperties=1
type EtcdShardSchedulingSpec struct {
	// nodeSelector constrains this shard's pods to nodes matching the
	// specified labels, in addition to the framework's control plane node
	// selector. Keys and values must be valid Kubernetes label key/value
	// pairs. Maximum 16 entries.
	// +optional
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=16
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// tolerations allows this shard's pods to schedule on nodes with
	// matching taints, in addition to the framework's control plane
	// tolerations. Maximum 16 entries.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
}

// UnmanagedEtcdShardSpec defines the configuration for a single etcd shard
// within an unmanaged (externally operated) etcd deployment.
type UnmanagedEtcdShardSpec struct {
	// name is a unique identifier for this shard.
	// Must be a valid DNS1123 label (lowercase alphanumeric with hyphens,
	// starting and ending with an alphanumeric character), max 48 characters.
	// Immutable once set.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=48
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="name must be a valid DNS1123 label: lowercase alphanumeric with hyphens, starting and ending with an alphanumeric character"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="name is immutable"
	Name string `json:"name,omitempty"`

	// resources is the list of Kubernetes resource types routed to this
	// shard. Uses the same format as ManagedEtcdShardSpec.Resources.
	// Only resource types built into the kube-apiserver are routed; entries
	// for CRD-backed or aggregated API resources have no effect (see
	// EtcdShardResource).
	// Minimum 1, maximum 20 entries. Immutable once set.
	// +required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=20
	// +listType=map
	// +listMapKey=apiGroup
	// +listMapKey=resource
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="resources are immutable"
	Resources []EtcdShardResource `json:"resources,omitempty"`

	// endpoint is the full etcd client endpoint URL for this shard.
	// Must be a valid HTTPS URL, max 267 characters. Immutable once set.
	// All shards must share the same CA and client certificate as the
	// top-level UnmanagedEtcdSpec.TLS, because kube-apiserver uses a
	// single --etcd-cafile/--etcd-certfile/--etcd-keyfile for all etcd
	// connections; --etcd-servers-overrides only overrides server URLs.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=267
	// +kubebuilder:validation:XValidation:rule="isURL(self) && url(self).getScheme() == 'https'",message="endpoint must be a valid HTTPS URL"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="endpoint is immutable"
	Endpoint string `json:"endpoint,omitempty"`
}

// SecretEncryptionType defines the type of kube secret encryption being used.
// +kubebuilder:validation:Enum=kms;aescbc
type SecretEncryptionType string

const (
	// KMS integrates with a cloud provider's key management service to do secret encryption
	KMS SecretEncryptionType = "kms"
	// AESCBC uses AES-CBC with PKCS#7 padding to do secret encryption
	AESCBC SecretEncryptionType = "aescbc"
)

// SecretEncryptionSpec contains metadata about the kubernetes secret encryption strategy being used for the
// cluster when applicable.
type SecretEncryptionSpec struct {
	// type defines the type of kube secret encryption being used
	// +unionDiscriminator
	// +required
	Type SecretEncryptionType `json:"type"`

	// kms defines metadata about the kms secret encryption strategy
	// +optional
	KMS *KMSSpec `json:"kms,omitempty"`

	// aescbc defines metadata about the AESCBC secret encryption strategy
	// +optional
	AESCBC *AESCBCSpec `json:"aescbc,omitempty"`
}

// KMSProvider defines the supported KMS providers
// +kubebuilder:validation:Enum=IBMCloud;AWS;Azure
type KMSProvider string

const (
	IBMCloud KMSProvider = "IBMCloud"
	AWS      KMSProvider = "AWS"
	AZURE    KMSProvider = "Azure"
)

// KMSSpec defines metadata about the kms secret encryption strategy
type KMSSpec struct {
	// provider defines the KMS provider
	// +unionDiscriminator
	// +required
	Provider KMSProvider `json:"provider"`
	// ibmcloud defines metadata for the IBM Cloud KMS encryption strategy
	// +optional
	IBMCloud *IBMCloudKMSSpec `json:"ibmcloud,omitempty"`
	// aws defines metadata about the configuration of the AWS KMS Secret Encryption provider
	// +optional
	AWS *AWSKMSSpec `json:"aws,omitempty"`
	// azure defines metadata about the configuration of the Azure KMS Secret Encryption provider using Azure key vault
	// +optional
	Azure *AzureKMSSpec `json:"azure,omitempty"`
}

// AESCBCSpec defines metadata about the AESCBC secret encryption strategy
type AESCBCSpec struct {
	// activeKey defines the active key used to encrypt new secrets
	// +required
	ActiveKey corev1.LocalObjectReference `json:"activeKey"`
	// backupKey defines the old key during the rotation process so previously created
	// secrets can continue to be decrypted until they are all re-encrypted with the active key.
	//
	// Deprecated: This field will be ignored when status.secretEncryption.activeKey is set.
	// The system automatically manages the previous key via the status field.
	// +optional
	BackupKey *corev1.LocalObjectReference `json:"backupKey,omitempty"`
}

// SecretEncryptionProvider identifies the encryption provider recorded in status.
// This is a separate type from KMSProvider because the KMSProvider enum does not include AESCBC.
type SecretEncryptionProvider string

const (
	SecretEncryptionProviderAzure    SecretEncryptionProvider = "Azure"
	SecretEncryptionProviderAWS      SecretEncryptionProvider = "AWS"
	SecretEncryptionProviderIBMCloud SecretEncryptionProvider = "IBMCloud"
	SecretEncryptionProviderAESCBC   SecretEncryptionProvider = "AESCBC"
)

// SecretEncryptionStatus tracks the state of secret encryption key rotation and re-encryption.
// +k8s:deepcopy-gen=true
// +kubebuilder:validation:MinProperties=1
type SecretEncryptionStatus struct {
	// activeKey is the encryption key specification that all etcd data is confirmed encrypted with.
	// Updated after successful re-encryption.
	// +optional
	ActiveKey SecretEncryptionKeyStatus `json:"activeKey,omitzero"`
	// targetKey is the key being rolled out during an active rotation. Snapshot from
	// spec.secretEncryption's active key when the rotation starts. The CPO uses this
	// (not the current spec) during the rotation, so mid-rotation spec changes are
	// safely queued until the current rotation completes. Cleared when rotation completes.
	// +optional
	TargetKey SecretEncryptionKeyStatus `json:"targetKey,omitzero"`
	// history contains a list of key rotations applied to this cluster. The newest
	// entry is first in the list. Entries have state Completed when re-encryption
	// has finished. The current rotation phase is always history[0].state when
	// history[0] is not Completed or Interrupted.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=5
	History []EncryptionMigrationHistory `json:"history,omitempty"`
}

// SecretEncryptionKeyStatus records the active key identity using the same types as the spec.
// +kubebuilder:validation:XValidation:rule="self.provider == 'Azure' ? has(self.azure) : !has(self.azure)",message="azure is required when provider is Azure, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="self.provider == 'AWS' ? has(self.aws) : !has(self.aws)",message="aws is required when provider is AWS, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="self.provider == 'IBMCloud' ? has(self.ibmCloud) : !has(self.ibmCloud)",message="ibmCloud is required when provider is IBMCloud, and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="self.provider == 'AESCBC' ? has(self.aescbc) : !has(self.aescbc)",message="aescbc is required when provider is AESCBC, and forbidden otherwise"
// +union
type SecretEncryptionKeyStatus struct {
	// provider identifies the encryption provider.
	// +required
	// +unionDiscriminator
	// +kubebuilder:validation:Enum=Azure;AWS;IBMCloud;AESCBC
	Provider SecretEncryptionProvider `json:"provider,omitempty"`
	// azure holds the Azure KMS key identity fields.
	// +optional
	// +unionMember
	Azure AzureKMSKey `json:"azure,omitzero"`
	// aws holds the AWS KMS key identity fields.
	// +optional
	// +unionMember
	AWS AWSKMSKeyEntry `json:"aws,omitzero"`
	// ibmCloud holds the IBM Cloud KMS key identity fields.
	// +optional
	// +unionMember
	IBMCloud IBMCloudKMSKeyEntry `json:"ibmCloud,omitzero"`
	// aescbc holds a reference to the AESCBC key secret.
	// +optional
	// +unionMember
	AESCBC AESCBCKeyStatus `json:"aescbc,omitzero"`
}

// AESCBCKeyStatus contains a reference to the AESCBC key secret and a SHA-256 hash
// of its contents for fingerprinting.
type AESCBCKeyStatus struct {
	// secret is a reference to the secret containing the AESCBC key.
	// +required
	Secret SecretReference `json:"secret,omitzero"`
	// dataHash is the hex-encoded SHA-256 hash of the secret's "key" data field
	// at the time re-encryption completed.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	DataHash string `json:"dataHash,omitempty"`
}

// EncryptionKeyReference identifies an encryption key by its provider and fingerprint.
type EncryptionKeyReference struct {
	// provider identifies the encryption provider.
	// +required
	// +kubebuilder:validation:Enum=Azure;AWS;IBMCloud;AESCBC
	Provider SecretEncryptionProvider `json:"provider,omitempty"`
	// fingerprint is the hex-encoded SHA-256 hash of the key's identity fields.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Fingerprint string `json:"fingerprint,omitempty"`
}

// EncryptionMigrationState tracks the lifecycle of a key rotation.
// +kubebuilder:validation:Enum=ReadOnlyDeploy;WritePromote;Migrating;Completed;Interrupted
type EncryptionMigrationState string

const (
	// EncryptionMigrationStateReadOnlyDeploy means the new key is being deployed as a read-only
	// provider. The old key remains the write provider.
	EncryptionMigrationStateReadOnlyDeploy EncryptionMigrationState = "ReadOnlyDeploy"
	// EncryptionMigrationStateWritePromote means the new key is being promoted to write provider.
	// The old key becomes read-only.
	EncryptionMigrationStateWritePromote EncryptionMigrationState = "WritePromote"
	// EncryptionMigrationStateMigrating means all KAS replicas have converged on the new write
	// provider and re-encryption (StorageVersionMigration) is in progress.
	EncryptionMigrationStateMigrating EncryptionMigrationState = "Migrating"
	// EncryptionMigrationStateCompleted means all data was successfully re-encrypted with the target key.
	EncryptionMigrationStateCompleted EncryptionMigrationState = "Completed"
	// EncryptionMigrationStateInterrupted means the rotation was abandoned before data was encrypted
	// with the target key (e.g., targetKey replaced during ReadOnlyDeploy).
	EncryptionMigrationStateInterrupted EncryptionMigrationState = "Interrupted"
)

// EncryptionMigrationHistory records a key rotation, including in-progress rotations.
// +k8s:deepcopy-gen=true
type EncryptionMigrationHistory struct {
	// from is the key that data was migrated from (the previous active key).
	// +required
	From EncryptionKeyReference `json:"from,omitzero"`
	// to is the key that data was migrated to (the target key).
	// +required
	To EncryptionKeyReference `json:"to,omitzero"`
	// state tracks the current phase of this rotation.
	// +required
	State EncryptionMigrationState `json:"state,omitempty"`
	// startedTime is when the rotation was initiated.
	// +required
	StartedTime metav1.Time `json:"startedTime,omitzero"`
	// completionTime is when the rotation finished. Not set while the rotation is in progress.
	// +optional
	CompletionTime metav1.Time `json:"completionTime,omitzero"`
}

type PayloadArchType string

const (
	AMD64   PayloadArchType = "AMD64"
	PPC64LE PayloadArchType = "PPC64LE"
	S390X   PayloadArchType = "S390X"
	ARM64   PayloadArchType = "ARM64"
	Multi   PayloadArchType = "Multi"
)

// ToPayloadArch converts a string to payloadArch.
func ToPayloadArch(arch string) PayloadArchType {
	switch arch {
	case "amd64", string(AMD64):
		return AMD64
	case "arm64", string(ARM64):
		return ARM64
	case "ppc64le", string(PPC64LE):
		return PPC64LE
	case "s390x", string(S390X):
		return S390X
	case "multi", string(Multi):
		return Multi
	default:
		return ""
	}
}

// HostedClusterStatus is the latest observed status of a HostedCluster.
type HostedClusterStatus struct {
	// conditions represents the latest available observations of a control
	// plane's current state.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +kubebuilder:validation:MaxItems=100
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// controlPlaneVersion tracks the rollout status of the control plane
	// components running on the management cluster, independently from
	// the data-plane version reported in the version field.
	// +optional
	ControlPlaneVersion ControlPlaneVersionStatus `json:"controlPlaneVersion,omitzero"`

	// version is the status of the release version applied to the
	// HostedCluster.
	// +optional
	Version *ClusterVersionStatus `json:"version,omitempty"`

	// kubeconfig is a reference to the secret containing the default kubeconfig
	// for the cluster.
	// +optional
	KubeConfig *corev1.LocalObjectReference `json:"kubeconfig,omitempty"`

	// customKubeconfig is a local secret reference to the external custom kubeconfig.
	// Once the hypershift operator sets this status field, it will generate a secret with the specified name containing a kubeconfig within the `HostedCluster` namespace.
	// +optional
	CustomKubeconfig *corev1.LocalObjectReference `json:"customKubeconfig,omitempty"`

	// kubeadminPassword is a reference to the secret that contains the initial
	// kubeadmin user password for the guest cluster.
	// +optional
	KubeadminPassword *corev1.LocalObjectReference `json:"kubeadminPassword,omitempty"`

	// ignitionEndpoint is the endpoint injected in the ign config userdata.
	// It exposes the config for instances to become kubernetes nodes.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	IgnitionEndpoint string `json:"ignitionEndpoint,omitempty"`

	// controlPlaneEndpoint contains the endpoint information by which
	// external clients can access the control plane. This is populated
	// after the infrastructure is ready.
	// +optional
	ControlPlaneEndpoint APIEndpoint `json:"controlPlaneEndpoint,omitempty"`

	// oauthCallbackURLTemplate contains a template for the URL to use as a callback
	// for identity providers. The [identity-provider-name] placeholder must be replaced
	// with the name of an identity provider defined on the HostedCluster.
	// This is populated after the infrastructure is ready.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	OAuthCallbackURLTemplate string `json:"oauthCallbackURLTemplate,omitempty"`

	// payloadArch represents the CPU architecture type of the HostedCluster.Spec.Release.Image. The valid values are:
	// Multi, ARM64, AMD64, S390X, or PPC64LE.
	// +kubebuilder:validation:Enum=Multi;ARM64;AMD64;PPC64LE;S390X
	// +optional
	PayloadArch PayloadArchType `json:"payloadArch,omitempty"`

	// platform contains platform-specific status of the HostedCluster
	// +optional
	Platform *PlatformStatus `json:"platform,omitempty"`

	// autoNode contains the observed state of the autoNode (Karpenter) provisioner.
	// +optional
	AutoNode AutoNodeStatus `json:"autoNode,omitzero"`

	// configuration contains the cluster configuration status of the HostedCluster
	// +optional
	Configuration *ConfigurationStatus `json:"configuration,omitempty"`

	// lastSuccessfulEtcdBackupURL is the cloud storage URL of the most recent
	// successful etcd backup snapshot. Persisted here because HCPEtcdBackup CRs
	// are ephemeral and may be deleted by retention policies.
	// +openshift:enable:FeatureGate=HCPEtcdBackup
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="self.matches('^(https|s3)://[^/]+')",message="lastSuccessfulEtcdBackupURL must be a valid URL with scheme https or s3 and a non-empty authority"
	LastSuccessfulEtcdBackupURL string `json:"lastSuccessfulEtcdBackupURL,omitempty"`

	// lastSuccessfulEtcdShardBackupURLs is the versioned per-shard snapshot
	// URL mapping (mapping format v1) from the most recent successful etcd
	// backup: one entry per persistent shard, keyed by the public shard
	// identity ("default" for the default shard, or the
	// ManagedEtcdShardSpec.name for named shards). This is the multi-shard
	// equivalent of lastSuccessfulEtcdBackupURL and, like it, is persisted on
	// the HostedCluster because HCPEtcdBackup CRs are ephemeral and may be
	// deleted by retention policies. Restores must validate the mapping
	// against spec.etcd.managed.shards and fail when a persistent shard has
	// no entry (see MissingPersistentShards).
	// +openshift:enable:FeatureGate=HCPEtcdBackup
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=11
	LastSuccessfulEtcdShardBackupURLs []HCPEtcdShardSnapshot `json:"lastSuccessfulEtcdShardBackupURLs,omitempty"`

	// secretEncryption tracks the state of secret encryption key rotation and re-encryption.
	// +optional
	SecretEncryption SecretEncryptionStatus `json:"secretEncryption,omitzero"`

	// installation tracks the progress of initial cluster provisioning.
	// When omitted, the HyperShift operator has not yet computed installation
	// progress for this cluster (for example, while an older HyperShift operator
	// that does not populate this field is still running).
	// +optional
	Installation InstallationStatus `json:"installation,omitzero"`
}

// AutoNodeStatus contains the observed state of the AutoNode provisioner.
// +kubebuilder:validation:MinProperties=1
type AutoNodeStatus struct {
	// nodeCount is the number of nodes fully provisioned by Karpenter.
	// These are node objects that exist in the cluster and carry the karpenter.sh/nodepool label.
	// +kubebuilder:validation:Minimum=0
	// +optional
	NodeCount *int32 `json:"nodeCount,omitempty"`

	// nodeClaimCount is the total number of NodeClaims managed by Karpenter.
	// This represents what Karpenter intends to provision, whether or not the node object exists yet.
	// +kubebuilder:validation:Minimum=0
	// +optional
	NodeClaimCount *int32 `json:"nodeClaimCount,omitempty"`

	// vcpus is the total number of virtual CPUs across all Karpenter-managed nodes
	// that have registered and reported capacity. This is the sum of CPU capacity
	// from each NodeClaim whose corresponding node exists (status.nodeName is set).
	// This value is 0 when no Karpenter nodes are provisioned.
	// Used by the metrics collector for billing aggregation.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000000
	// +optional
	VCPUs *int32 `json:"vcpus,omitempty"`
}

// PlatformStatus contains platform-specific status
type PlatformStatus struct {
	// aws contains platform-specific status for AWS
	// +optional
	AWS *AWSPlatformStatus `json:"aws,omitempty"`
}

// ClusterVersionStatus reports the status of the cluster versioning,
// including any upgrades that are in progress. The current field will
// be set to whichever version the cluster is reconciling to, and the
// conditions array will report whether the update succeeded, is in
// progress, or is failing.
// +k8s:deepcopy-gen=true
type ClusterVersionStatus struct {
	// desired is the version that the cluster is reconciling towards.
	// If the cluster is not yet fully initialized desired will be set
	// with the information available, which may be an image or a tag.
	// +required
	Desired configv1.Release `json:"desired"`

	// history contains a list of the most recent versions applied to the cluster.
	// This value may be empty during cluster startup, and then will be updated
	// when a new update is being applied. The newest update is first in the
	// list and it is ordered by recency. Updates in the history have state
	// Completed if the rollout completed - if an update was failing or halfway
	// applied the state will be Partial. Only a limited amount of update history
	// is preserved.
	//
	// +optional
	History []configv1.UpdateHistory `json:"history,omitempty"`

	// observedGeneration reports which version of the spec is being synced.
	// If this value is not equal to metadata.generation, then the desired
	// and conditions fields may represent a previous version.
	// +required
	ObservedGeneration int64 `json:"observedGeneration"`

	// availableUpdates contains updates recommended for this
	// cluster. Updates which appear in conditionalUpdates but not in
	// availableUpdates may expose this cluster to known issues. This list
	// may be empty if no updates are recommended, if the update service
	// is unavailable, or if an invalid channel has been specified.
	// +nullable
	// +required
	// +kubebuilder:validation:MaxItems=100
	AvailableUpdates []configv1.Release `json:"availableUpdates"`

	// conditionalUpdates contains the list of updates that may be
	// recommended for this cluster if it meets specific required
	// conditions. Consumers interested in the set of updates that are
	// actually recommended for this cluster should use
	// availableUpdates. This list may be empty if no updates are
	// recommended, if the update service is unavailable, or if an empty
	// or invalid channel has been specified.
	// +listType=atomic
	// +optional
	// +kubebuilder:validation:MaxItems=100
	ConditionalUpdates []configv1.ConditionalUpdate `json:"conditionalUpdates,omitempty"`
}

// ConfigurationStatus contains the status of HostedCluster configuration
type ConfigurationStatus struct {
	// authentication contains the observed authentication configuration status from the hosted cluster.
	// This field reflects the current state of the cluster authentication including OAuth metadata,
	// OIDC client status, and other authentication-related configurations.
	// +optional
	Authentication configv1.AuthenticationStatus `json:"authentication,omitempty"`
}

// ClusterConfiguration specifies configuration for individual OCP components in the
// cluster, represented as embedded resources that correspond to the openshift
// configuration API.
//
// The API for individual configuration items is at:
// https://docs.openshift.com/container-platform/4.7/rest_api/config_apis/config-apis-index.html
type ClusterConfiguration struct {
	// apiServer holds configuration (like serving certificates, client CA and CORS domains)
	// shared by all API servers in the system, among them especially kube-apiserver
	// and openshift-apiserver.
	// +optional
	APIServer *configv1.APIServerSpec `json:"apiServer,omitempty"`

	// authentication specifies cluster-wide settings for authentication (like OAuth and
	// webhook token authenticators).
	// Note: the serviceAccountIssuer field within this configuration is ignored; the
	// HostedCluster's spec.issuerURL is always used as the service account issuer instead.
	// +optional
	Authentication *configv1.AuthenticationSpec `json:"authentication,omitempty"`

	// featureGate holds cluster-wide information about feature gates.
	// +optional
	FeatureGate *configv1.FeatureGateSpec `json:"featureGate,omitempty"`

	// image governs policies related to imagestream imports and runtime configuration
	// for external registries. It allows cluster admins to configure which registries
	// OpenShift is allowed to import images from, extra CA trust bundles for external
	// registries, and policies to block or allow registry hostnames.
	// When exposing OpenShift's image registry to the public, this also lets cluster
	// admins specify the external hostname.
	// This input will be part of every payload generated by the controllers for any NodePool of the HostedCluster.
	// Changing this value will trigger a rollout for all existing NodePools in the cluster.
	//
	// +rollout
	// +optional
	Image *configv1.ImageSpec `json:"image,omitempty"`

	// ingress holds cluster-wide information about ingress, including the default ingress domain
	// used for routes.
	// +optional
	Ingress *configv1.IngressSpec `json:"ingress,omitempty"`

	// network holds cluster-wide information about the network. It is used to configure the desired network configuration, such as: IP address pools for services/pod IPs, network plugin, etc.
	// Please view network.spec for an explanation on what applies when configuring this resource.
	// TODO (csrwng): Add validation here to exclude changes that conflict with networking settings in the HostedCluster.Spec.Networking field.
	// +optional
	Network *configv1.NetworkSpec `json:"network,omitempty"`

	// oauth holds cluster-wide information about OAuth.
	// It is used to configure the integrated OAuth server.
	// This configuration is only honored when the top level Authentication config has type set to IntegratedOAuth.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!has(self.tokenConfig) || !has(self.tokenConfig.accessTokenInactivityTimeout) || duration(self.tokenConfig.accessTokenInactivityTimeout).getSeconds() >= 300", message="spec.configuration.oauth.tokenConfig.accessTokenInactivityTimeout minimum acceptable token timeout value is 300 seconds"
	OAuth *configv1.OAuthSpec `json:"oauth,omitempty"`

	// operatorhub specifies the configuration for the Operator Lifecycle Manager in the HostedCluster. This is only configured at deployment time but the controller are not reconcilling over it.
	// The OperatorHub configuration will be constantly reconciled if catalog placement is management, but only on cluster creation otherwise.
	//
	// +optional
	OperatorHub *configv1.OperatorHubSpec `json:"operatorhub,omitempty"`

	// scheduler holds cluster-wide config information to run the Kubernetes Scheduler
	// and influence its placement decisions. The canonical name for this config is `cluster`.
	// +optional
	Scheduler *configv1.SchedulerSpec `json:"scheduler,omitempty"`

	// proxy holds cluster-wide information on how to configure default proxies for the cluster.
	// This affects traffic flowing from the hosted cluster data plane.
	// The controllers will generate a machineConfig with the proxy config for the cluster.
	// This MachineConfig will be part of every payload generated by the controllers for any NodePool of the HostedCluster.
	// Changing this value will trigger a rollout for all existing NodePools in the cluster.
	// +rollout
	// +optional
	Proxy *configv1.ProxySpec `json:"proxy,omitempty"`

	// pki specifies the cluster's PKI policy for internally-generated certificates.
	// When omitted, each operator's built-in defaults apply.
	// +optional
	// +openshift:enable:FeatureGate=ConfigurablePKI
	PKI *hyperconfigv1alpha1.PKISpec `json:"pki,omitempty"`
}

// OperatorConfiguration specifies configuration for individual OCP operators in the cluster.
type OperatorConfiguration struct {
	// clusterVersionOperator specifies the configuration for the Cluster Version Operator in the hosted cluster.
	//
	// +optional
	// +openshift:enable:FeatureGate=ClusterVersionOperatorConfiguration
	ClusterVersionOperator *ClusterVersionOperatorSpec `json:"clusterVersionOperator,omitempty"`

	// clusterNetworkOperator specifies the configuration for the Cluster Network Operator in the hosted cluster.
	//
	// +optional
	ClusterNetworkOperator *ClusterNetworkOperatorSpec `json:"clusterNetworkOperator,omitempty"`

	// ingressOperator specifies the configuration for the Ingress Operator in the hosted cluster.
	// This allows configuring how the default ingress controller endpoints are published.
	//
	// +optional
	IngressOperator *IngressOperatorSpec `json:"ingressOperator,omitempty"`

	// kubeAPIServer configures the kube-apiserver component.
	// Setting the logLevel field triggers a rolling restart of the component.
	// When omitted, this means the user has no opinion and the platform
	// chooses a reasonable default, which is subject to change over time.
	// The current default log level is Normal.
	// +optional
	// +openshift:enable:FeatureGate=HCPUserFacingOperatorLogs
	// +openshift:enable:FeatureGate=KubeAPIServerEventTTL
	KubeAPIServer KubeAPIServerOperatorSpec `json:"kubeAPIServer,omitzero"`

	// etcd configures the etcd component.
	// Setting the logLevel field triggers a rolling restart of the component.
	// Note: etcd supports fewer log levels than klog-based components,
	// etcd supports only Normal and Debug log levels.
	// When omitted, this means the user has no opinion and the platform
	// chooses a reasonable default, which is subject to change over time.
	// The current default log level is Normal.
	// +optional
	// +openshift:enable:FeatureGate=HCPUserFacingOperatorLogs
	Etcd EtcdOperatorSpec `json:"etcd,omitzero"`

	// kubeControllerManager configures the kube-controller-manager component.
	// Setting the logLevel field triggers a rolling restart of the component.
	// When omitted, this means the user has no opinion and the platform
	// chooses a reasonable default, which is subject to change over time.
	// The current default log level is Normal.
	// +optional
	// +openshift:enable:FeatureGate=HCPUserFacingOperatorLogs
	KubeControllerManager KubeControllerManagerOperatorSpec `json:"kubeControllerManager,omitzero"`

	// kubeScheduler configures the kube-scheduler component.
	// Setting the logLevel field triggers a rolling restart of the component.
	// When omitted, this means the user has no opinion and the platform
	// chooses a reasonable default, which is subject to change over time.
	// The current default log level is Normal.
	// +optional
	// +openshift:enable:FeatureGate=HCPUserFacingOperatorLogs
	KubeScheduler KubeSchedulerOperatorSpec `json:"kubeScheduler,omitzero"`

	// openShiftControllerManager configures the openshift-controller-manager component.
	// Setting the logLevel field triggers a rolling restart of the component.
	// When omitted, this means the user has no opinion and the platform
	// chooses a reasonable default, which is subject to change over time.
	// The current default log level is Normal.
	// +optional
	// +openshift:enable:FeatureGate=HCPUserFacingOperatorLogs
	OpenShiftControllerManager OpenShiftControllerManagerOperatorSpec `json:"openShiftControllerManager,omitzero"`

	// openShiftAPIServer configures the openshift-apiserver component.
	// Setting the logLevel field triggers a rolling restart of the component.
	// When omitted, this means the user has no opinion and the platform
	// chooses a reasonable default, which is subject to change over time.
	// The current default log level is Normal.
	// +optional
	// +openshift:enable:FeatureGate=HCPUserFacingOperatorLogs
	OpenShiftAPIServer OpenShiftAPIServerOperatorSpec `json:"openShiftAPIServer,omitzero"`

	// openShiftOAuthAPIServer configures the openshift-oauth-apiserver component.
	// Setting the logLevel field triggers a rolling restart of the component.
	// When omitted, this means the user has no opinion and the platform
	// chooses a reasonable default, which is subject to change over time.
	// The current default log level is Normal.
	// +optional
	// +openshift:enable:FeatureGate=HCPUserFacingOperatorLogs
	OpenShiftOAuthAPIServer OpenShiftOAuthAPIServerOperatorSpec `json:"openShiftOAuthAPIServer,omitzero"`

	// oauthServer configures the oauth-server component.
	// Setting the logLevel field triggers a rolling restart of the component.
	// When omitted, this means the user has no opinion and the platform
	// chooses a reasonable default, which is subject to change over time.
	// The current default log level is Normal.
	// +optional
	// +openshift:enable:FeatureGate=HCPUserFacingOperatorLogs
	OAuthServer OAuthServerOperatorSpec `json:"oauthServer,omitzero"`

	// csiDriverOperator configures the CSI drivers of the hosted cluster.
	// Settings are grouped by platform.
	//
	// When omitted, the CSI drivers use their default configuration.
	//
	// +optional
	CSIDriverOperator CSIDriverOperatorSpec `json:"csiDriverOperator,omitzero"`
}

// +genclient

// HostedCluster is the primary representation of a HyperShift cluster and encapsulates
// the control plane and common data plane configuration. Creating a HostedCluster
// results in a fully functional OpenShift control plane with no attached nodes.
// To support workloads (e.g. pods), a HostedCluster may have one or more associated
// NodePool resources.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=hostedclusters,shortName=hc;hcs,scope=Namespaced
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Version",type="string",JSONPath=".status.version.history[?(@.state==\"Completed\")].version",description="Version"
// +kubebuilder:printcolumn:name="CP Version",type="string",JSONPath=".status.controlPlaneVersion.history[?(@.state==\"Completed\")].version",description="Control Plane Version"
// +kubebuilder:printcolumn:name="KubeConfig",type="string",JSONPath=".status.kubeconfig.name",description="KubeConfig Secret"
// +kubebuilder:printcolumn:name="Progress",type="string",JSONPath=".status.version.history[?(@.state!=\"\")].state",description="Progress"
// +kubebuilder:printcolumn:name="Available",type="string",JSONPath=".status.conditions[?(@.type==\"Available\")].status",description="Available"
// +kubebuilder:printcolumn:name="Progressing",type="string",JSONPath=".status.conditions[?(@.type==\"Progressing\")].status",description="Progressing"
// +kubebuilder:printcolumn:name="Message",type="string",JSONPath=".status.conditions[?(@.type==\"Available\")].message",description="Message"
// +kubebuilder:printcolumn:name="CP Progress",type="string",JSONPath=".status.controlPlaneVersion.history[0].state",description="Control Plane Progress",priority=1
// +kubebuilder:printcolumn:name="DP Progress",type="string",JSONPath=".status.version.history[0].state",description="Data Plane Progress",priority=1
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.spec) || !has(oldSelf.spec.infraID) || (has(self.spec) && has(self.spec.infraID))",message="infraID cannot be removed once set"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.spec) || !has(oldSelf.spec.clusterID) || (has(self.spec) && has(self.spec.clusterID))",message="clusterID cannot be removed once set"
type HostedCluster struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the metadata for the HostedCluster.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the desired behavior of the HostedCluster.
	// +optional
	Spec HostedClusterSpec `json:"spec,omitempty"`

	// status is the latest observed status of the HostedCluster.
	// +optional
	Status HostedClusterStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// HostedClusterList contains a list of HostedCluster
type HostedClusterList struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the metadata for the HostedClusterList.
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`
	// items is a list of HostedCluster.
	// +kubebuilder:validation:MaxItems=100
	// +optional
	Items []HostedCluster `json:"items"`
}
