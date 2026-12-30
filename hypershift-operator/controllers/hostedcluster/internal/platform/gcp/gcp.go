// Package gcp provides Google Cloud Platform support for HyperShift.
//
// This package implements the Platform interface to enable HyperShift
// to create and manage OpenShift control planes on Google Cloud Platform
// using Cluster API Provider GCP (CAPG) integration.
//
// The package provides a complete GCP platform implementation with:
//   - CAPG controller deployment with Workload Identity Federation
//   - GCPCluster infrastructure resource reconciliation
//   - Credential management through WIF (keyless authentication)
//   - RBAC policies for CAPI resource management
//   - VPC and Private Service Connect network configuration
//
// For more information about HyperShift platform implementations, see:
// https://github.com/openshift/hypershift/blob/main/docs/content/how-to/platforms.md
package gcp

import (
	"context"
	"fmt"
	"os"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/capabilities"
	"github.com/openshift/hypershift/support/conditions"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/gcputil"
	"github.com/openshift/hypershift/support/images"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/upsert"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/utils/ptr"

	capigcp "sigs.k8s.io/cluster-api-provider-gcp/api/v1beta1"
	gcpcapicore "sigs.k8s.io/cluster-api-provider-gcp/capicore/api/core/v1beta1"
	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/blang/semver"
)

// CredentialStatus represents the status of GCP credentials.
type CredentialStatus int

const (
	CredentialStatusValid   CredentialStatus = 0
	CredentialStatusInvalid CredentialStatus = 1
	CredentialStatusUnknown CredentialStatus = 2
)

// GCP implements the Platform interface for Google Cloud Platform.
//
// This implementation enables HostedCluster reconciliation for GCP platform
// with CAPG (Cluster API Provider GCP) integration. The struct provides
// implementations for all Platform interface methods to support CAPG controllers,
// credential management, and Workload Identity Federation preparation.
type GCP struct {
	utilitiesImage    string
	capiProviderImage string
	payloadVersion    *semver.Version
}

// New creates a new GCP platform instance.
//
// This function returns a new instance of the GCP platform implementation
// that can be used with the HyperShift platform factory. The returned
// platform provides CAPG integration for GCP hosted clusters with proper
// image management and credential handling.
//
// Parameters:
//   - utilitiesImage: Container image for utility containers (e.g., token minter sidecar)
//   - capiProviderImage: Container image for the CAPG controller
//   - payloadVersion: OpenShift payload version for feature compatibility
//
// Returns:
//   - *GCP: A new GCP platform instance ready for use with HyperShift controllers
//
// Example usage:
//
//	platform := gcp.New("utilities-image", "capg-image", semver.MustParse("4.17.0"))
//	// platform can now be used with HyperShift platform factory
func New(utilitiesImage string, capiProviderImage string, payloadVersion *semver.Version) *GCP {
	return &GCP{
		utilitiesImage:    utilitiesImage,
		capiProviderImage: capiProviderImage,
		payloadVersion:    payloadVersion,
	}
}

// ReconcileCAPIInfraCR creates and manages the GCPCluster CAPI infrastructure resource.
// This method follows the AWS pattern for CAPI infrastructure reconciliation
// and enables CAPG controllers to manage GCP resources for NodePool support.
func (p GCP) ReconcileCAPIInfraCR(ctx context.Context, c client.Client, createOrUpdate upsert.CreateOrUpdateFN,
	hcluster *hyperv1.HostedCluster,
	controlPlaneNamespace string, apiEndpoint hyperv1.APIEndpoint,
) (client.Object, error) {
	// Create GCPCluster object following AWS pattern
	gcpCluster := &capigcp.GCPCluster{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: controlPlaneNamespace,
			Name:      hcluster.Name,
		},
	}

	// Use createOrUpdate to reconcile the GCPCluster
	// Status.Ready is set inside reconcileGCPCluster following Azure pattern
	if _, err := createOrUpdate(ctx, c, gcpCluster, func() error {
		return p.reconcileGCPCluster(gcpCluster, hcluster, apiEndpoint)
	}); err != nil {
		return nil, fmt.Errorf("failed to reconcile GCPCluster: %w", err)
	}

	return gcpCluster, nil
}

// reconcileGCPCluster configures the GCPCluster resource following AWS patterns.
// This method sets up the cluster specification with GCP-specific settings.
func (p GCP) reconcileGCPCluster(gcpCluster *capigcp.GCPCluster, hcluster *hyperv1.HostedCluster, apiEndpoint hyperv1.APIEndpoint) error {
	// Mark as managed externally (following AWS pattern)
	if gcpCluster.Annotations == nil {
		gcpCluster.Annotations = make(map[string]string)
	}
	gcpCluster.Annotations[capiv1.ManagedByAnnotation] = "external"

	// Validate GCP platform configuration is present
	if hcluster.Spec.Platform.GCP == nil {
		return fmt.Errorf("GCP platform configuration is missing")
	}
	gcpSpec := hcluster.Spec.Platform.GCP

	// Set project and region (required fields)
	gcpCluster.Spec.Project = gcpSpec.Project
	gcpCluster.Spec.Region = gcpSpec.Region

	// Configure network settings if available.
	// We update individual fields rather than replacing the entire NetworkSpec/SubnetSpec
	// to preserve server-defaulted values (Mtu, Purpose, StackType) that CAPG sets
	// after creation. Overwriting them with zero values triggers the loop detector.
	if gcpSpec.NetworkConfig.Network.Name != "" {
		gcpCluster.Spec.Network.Name = ptr.To(string(gcpSpec.NetworkConfig.Network.Name))

		if gcpSpec.NetworkConfig.PrivateServiceConnectSubnet.Name != "" {
			if len(gcpCluster.Spec.Network.Subnets) == 0 {
				gcpCluster.Spec.Network.Subnets = []capigcp.SubnetSpec{{}}
			}
			gcpCluster.Spec.Network.Subnets[0].Name = string(gcpSpec.NetworkConfig.PrivateServiceConnectSubnet.Name)
			gcpCluster.Spec.Network.Subnets[0].Region = gcpSpec.Region
		}
	}

	// Add resource labels as additional labels
	if resourceLabels := gcputil.ResourceLabelsToMap(gcpSpec.ResourceLabels); len(resourceLabels) > 0 {
		if gcpCluster.Spec.AdditionalLabels == nil {
			gcpCluster.Spec.AdditionalLabels = make(map[string]string)
		}
		for key, value := range resourceLabels {
			gcpCluster.Spec.AdditionalLabels[key] = value
		}
	}

	// Add HyperShift-specific labels for resource identification
	if gcpCluster.Spec.AdditionalLabels == nil {
		gcpCluster.Spec.AdditionalLabels = make(map[string]string)
	}
	gcpCluster.Spec.AdditionalLabels[k8sutil.GCPLabelCluster] = hcluster.Name
	if hcluster.Spec.InfraID != "" {
		gcpCluster.Spec.AdditionalLabels[k8sutil.GCPLabelInfraID] = hcluster.Spec.InfraID
	}

	// Set control plane endpoint (following AWS pattern)
	gcpCluster.Spec.ControlPlaneEndpoint = gcpcapicore.APIEndpoint{
		Host: apiEndpoint.Host,
		Port: apiEndpoint.Port,
	}

	// Set Status.Ready = true following Azure pattern - CRITICAL for CAPI progression
	// This must be set within the mutation function to avoid resourceVersion conflicts
	gcpCluster.Status.Ready = true

	return nil
}

// CAPIProviderDeploymentSpec implements CAPG controller deployment specification.
// This method creates a deployment spec for the CAPG (Cluster API Provider GCP)
// controller with proper image handling, feature gates, and WIF preparation.
func (p GCP) CAPIProviderDeploymentSpec(hcluster *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane) (*appsv1.DeploymentSpec, error) {
	// Validate GCP platform configuration is present
	if hcluster.Spec.Platform.GCP == nil {
		return nil, fmt.Errorf("GCP platform configuration is missing")
	}

	// Image priority: annotation > env var > payload
	providerImage := p.capiProviderImage
	if envImage := os.Getenv(images.GCPCAPIProviderEnvVar); len(envImage) > 0 {
		providerImage = envImage
	}
	if override, ok := hcluster.Annotations[hyperv1.ClusterAPIGCPProviderImage]; ok {
		providerImage = override
	}

	// Validate image is available
	if providerImage == "" {
		return nil, fmt.Errorf("no GCP CAPI provider image specified")
	}

	// GCP-specific feature gates
	featureGates := []string{
		"MachinePool=false", // Disable for Phase 1
	}

	args := []string{
		"--namespace=$(MY_NAMESPACE)",
		"--leader-elect=true",
		fmt.Sprintf("--feature-gates=%s", strings.Join(featureGates, ",")),
		"--v=2",
	}
	if hcp != nil && p.payloadVersion != nil && (p.payloadVersion.Major >= 5 || (p.payloadVersion.Major == 4 && p.payloadVersion.Minor >= 23)) {
		tlsArgs, err := config.TLSArgs(hcp.Spec.Configuration.GetTLSSecurityProfile())
		if err != nil {
			return nil, err
		}
		if len(tlsArgs) > 0 {
			args = append(args, tlsArgs...)
		}
	}

	containers := []corev1.Container{
		{
			Name:            "manager",
			Image:           providerImage,
			ImagePullPolicy: corev1.PullIfNotPresent, // AWS/Azure pattern
			Args:            args,
			Env: []corev1.EnvVar{
				{Name: "MY_NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}},
				{Name: "GOOGLE_APPLICATION_CREDENTIALS", Value: "/home/.gcp/application_default_credentials.json"},
				{Name: "GOOGLE_CLOUD_PROJECT", Value: hcluster.Spec.Platform.GCP.Project},
			},
			VolumeMounts: []corev1.VolumeMount{
				{
					Name:      "credentials",
					MountPath: "/home/.gcp",
					ReadOnly:  true,
				},
				{
					Name:      "capi-webhooks-tls",
					ReadOnly:  true,
					MountPath: "/tmp/k8s-webhook-server/serving-certs",
				},
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("10m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: ptr.To(false),
				Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				RunAsNonRoot:             ptr.To(true),
			},
		},
	}

	return &appsv1.DeploymentSpec{
		Replicas: ptr.To[int32](1),
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				TerminationGracePeriodSeconds: ptr.To[int64](10), // AWS/Azure pattern
				Containers:                    containers,
				Volumes:                       p.buildVolumes(hcluster),
				ServiceAccountName:            "capi-gcp-controller-manager",
				SecurityContext: &corev1.PodSecurityContext{
					RunAsNonRoot: ptr.To(true),
					SeccompProfile: &corev1.SeccompProfile{
						Type: corev1.SeccompProfileTypeRuntimeDefault,
					},
				},
			},
		},
	}, nil
}

// buildVolumes creates all volumes needed for CAPG deployment including
// credentials and webhook certificates.
func (p GCP) buildVolumes(_ *hyperv1.HostedCluster) []corev1.Volume {
	defaultMode := int32(0o640)
	return []corev1.Volume{
		{
			Name: "capi-webhooks-tls",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					DefaultMode: &defaultMode,
					SecretName:  "capi-webhooks-tls",
				},
			},
		},
		{
			Name: "credentials",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: "node-management-creds",
				},
			},
		},
	}
}

func (p GCP) ReconcileCredentials(ctx context.Context, c client.Client, createOrUpdate upsert.CreateOrUpdateFN,
	hcluster *hyperv1.HostedCluster,
	controlPlaneNamespace string,
) error {
	if hcluster.Spec.Platform.GCP == nil {
		return fmt.Errorf("GCP platform configuration is missing")
	}

	if err := validateWorkloadIdentityConfiguration(hcluster); err != nil {
		return fmt.Errorf("invalid workload identity configuration: %w", err)
	}

	var errs []error
	syncSecret := func(secret *corev1.Secret, serviceAccountEmail string) error {
		credentials, err := gcputil.BuildWorkloadIdentityCredentials(hcluster.Spec.Platform.GCP.WorkloadIdentity, serviceAccountEmail)
		if err != nil {
			return fmt.Errorf("failed to build cloud credentials secret %s/%s: %w", secret.Namespace, secret.Name, err)
		}
		if _, err := createOrUpdate(ctx, c, secret, func() error {
			secret.Data = map[string][]byte{"application_default_credentials.json": []byte(credentials)}
			secret.Type = corev1.SecretTypeOpaque
			return nil
		}); err != nil {
			return fmt.Errorf("failed to reconcile GCP cloud credential secret %s/%s: %w", secret.Namespace, secret.Name, err)
		}
		return nil
	}

	// Create credential secrets for all configured service accounts
	// Use a slice instead of a map to support shared service accounts where multiple Secrets may use the same email.
	credentialSecrets := []struct {
		email  hyperv1.GCPServiceAccountEmail
		secret *corev1.Secret
	}{
		{hcluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsEmails.NodePool, NodePoolManagementCredsSecret(controlPlaneNamespace)},
		{hcluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsEmails.ControlPlane, ControlPlaneOperatorCredsSecret(controlPlaneNamespace)},
		{hcluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsEmails.CloudController, CloudControllerCredsSecret(controlPlaneNamespace)},
		{hcluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsEmails.Storage, GCPPDCloudCredentialsSecret(controlPlaneNamespace)},
		{hcluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsEmails.ImageRegistry, ImageRegistryCredsSecret(controlPlaneNamespace)},
		{hcluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsEmails.Network, CNCCCredsSecret(controlPlaneNamespace)},
	}

	for _, item := range credentialSecrets {
		if err := syncSecret(item.secret, string(item.email)); err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("failed to reconcile GCP credentials: %v", errs)
	}

	p.reconcileIngressCredentialsCondition(hcluster)
	return nil
}

// reconcileIngressCredentialsCondition maintains the non-blocking
// IngressCredentialsFound condition in memory on the HostedCluster. It reaches
// the API server through the unconditional status update of the
// PlatformOIDCAndCSI step (reconcilePlatformSpecific ->
// reconcileOIDCDocumentsWithStatus), which runs after PlatformCredentials on
// every reconcile; the PlatformCredentials status write itself only happens
// when PlatformCredentialsFound flips. The ingress service account is optional
// at the API level and enforced at creation time by the CLI only; clusters
// created without it (e.g. via direct YAML) keep reconciling (the guest
// ingress operator simply runs without cloud credentials and cannot publish
// *.apps records), with the reason surfaced here instead of failing the
// critical PlatformCredentials step. The condition's inputs (capabilities,
// workload identity) are immutable, so it never changes after it is first set.
func (p GCP) reconcileIngressCredentialsCondition(hcluster *hyperv1.HostedCluster) {
	condition := metav1.Condition{
		Type:               string(hyperv1.IngressCredentialsFound),
		Status:             metav1.ConditionTrue,
		Reason:             hyperv1.AsExpectedReason,
		Message:            "Ingress credentials are configured",
		ObservedGeneration: hcluster.Generation,
	}

	switch {
	case !capabilities.IsIngressCapabilityEnabled(hcluster.Spec.Capabilities):
		condition.Message = "The Ingress capability is disabled; no ingress credentials are required"
	case hcluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsEmails.Ingress == "":
		condition.Status = metav1.ConditionFalse
		condition.Reason = hyperv1.IngressServiceAccountNotFoundReason
		condition.Message = "The Ingress capability is enabled but spec.platform.gcp.workloadIdentity.serviceAccountsEmails.ingress is not set; the guest ingress operator runs without Cloud DNS credentials and *.apps records are not published. The field is immutable and can only be set at creation time."
	}

	meta.SetStatusCondition(&hcluster.Status.Conditions, condition)
}

// NodePoolManagementCredsSecret returns the secret containing Workload Identity Federation credentials
// for NodePool management, which is also used by CAPG following the AWS pattern.
func NodePoolManagementCredsSecret(controlPlaneNamespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: controlPlaneNamespace,
			Name:      "node-management-creds",
		},
	}
}

// ControlPlaneOperatorCredsSecret returns the secret containing Workload Identity Federation credentials
// for the control plane operator.
func ControlPlaneOperatorCredsSecret(controlPlaneNamespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: controlPlaneNamespace,
			Name:      "control-plane-operator-creds",
		},
	}
}

// CloudControllerCredsSecret returns the secret containing Workload Identity Federation credentials
// for the GCP Cloud Controller Manager.
func CloudControllerCredsSecret(controlPlaneNamespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: controlPlaneNamespace,
			Name:      "cloud-controller-manager-creds",
		},
	}
}

// GCPPDCloudCredentialsSecret returns the secret containing Workload Identity Federation credentials
// for the GCP PD CSI Driver Operator to manage Persistent Disk storage operations.
func GCPPDCloudCredentialsSecret(controlPlaneNamespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: controlPlaneNamespace,
			Name:      "gcp-pd-cloud-credentials",
		},
	}
}

// ImageRegistryCredsSecret returns the secret containing Workload Identity Federation credentials
// for the Image Registry Operator.
func ImageRegistryCredsSecret(controlPlaneNamespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: controlPlaneNamespace,
			Name:      "image-registry-creds",
		},
	}
}

// CNCCCredsSecret returns the secret containing Workload Identity Federation credentials
// for the Cloud Network Config Controller to manage cloud-level network configurations.
// The secret name is hardcoded in the CNO managed template:
// https://github.com/openshift/cluster-network-operator/blob/bc5af87/bindata/cloud-network-config-controller/managed/controller.yaml#L253
func CNCCCredsSecret(controlPlaneNamespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: controlPlaneNamespace,
			Name:      "cloud-network-config-controller-creds",
		},
	}
}

// ReconcileSecretEncryption is a no-op
// TODO: Implement GCP KMS secret encryption integration.
func (p GCP) ReconcileSecretEncryption(ctx context.Context, c client.Client, createOrUpdate upsert.CreateOrUpdateFN,
	hcluster *hyperv1.HostedCluster,
	controlPlaneNamespace string,
) error {
	// TODO: Implement GCP KMS secret encryption
	return nil
}

// CAPIProviderPolicyRules returns RBAC policy rules required for CAPG controllers.
// Following the AWS and Azure pattern, we return nil to use standard CAPI RBAC permissions.
// GCP-specific permissions are handled through Workload Identity Federation.
func (p GCP) CAPIProviderPolicyRules() []rbacv1.PolicyRule {
	return nil
}

// DeleteCredentials is a no-op
// TODO: Implement GCP workload identity credential cleanup.
func (p GCP) DeleteCredentials(ctx context.Context, c client.Client, hcluster *hyperv1.HostedCluster, controlPlaneNamespace string) error {
	// TODO: Implement GCP credential cleanup
	return nil
}

// GetCredentialStatus returns the GCP credential status (valid/invalid/unknown).
// Only runtime authentication failures from a supported control plane version
// classify credentials as invalid and authorize orphan machine cleanup.
func GetCredentialStatus(hc *hyperv1.HostedCluster) CredentialStatus {
	if supported, _ := conditions.SupportsGCPRuntimeCredentialValidation(hc.Status.ControlPlaneVersion.Desired.Version); !supported {
		return CredentialStatusUnknown
	}
	validWIF := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.ValidGCPWorkloadIdentity))
	validCredentials := meta.FindStatusCondition(hc.Status.Conditions, string(hyperv1.ValidGCPCredentials))
	for _, condition := range []*metav1.Condition{validWIF, validCredentials} {
		if condition != nil && condition.Status == metav1.ConditionFalse && condition.Reason == hyperv1.InvalidIdentityProvider {
			return CredentialStatusInvalid
		}
	}
	if validWIF != nil && validWIF.Status == metav1.ConditionTrue && validCredentials != nil && validCredentials.Status == metav1.ConditionTrue {
		return CredentialStatusValid
	}
	return CredentialStatusUnknown
}

// ComputeGCPCredentialConditions bubbles up ValidGCPWorkloadIdentity and
// ValidGCPCredentials from a supported HostedControlPlane to the HostedCluster.
// Unsupported or undetermined versions report Unknown, replacing legacy results.
// Returns whether any condition changed.
//
// For supported versions, runtime authentication failure is latched: if the HC
// already has a False condition with reason InvalidIdentityProvider and the HCP now
// reports Unknown (e.g. because KAS is gone during teardown), the existing
// False is kept so that DeleteOrphanedMachines continues to fire and teardown
// does not get stuck again.
func ComputeGCPCredentialConditions(hc *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane) bool {
	version := hc.Status.ControlPlaneVersion.Desired.Version
	if hcp != nil {
		version = hcp.Status.ControlPlaneVersion.Desired.Version
	}
	supported, known := conditions.SupportsGCPRuntimeCredentialValidation(version)
	var changed bool
	for _, condType := range []hyperv1.ConditionType{
		hyperv1.ValidGCPWorkloadIdentity,
		hyperv1.ValidGCPCredentials,
	} {
		var hcpCond *metav1.Condition
		if hcp != nil {
			hcpCond = meta.FindStatusCondition(hcp.Status.Conditions, string(condType))
		}

		var fresh metav1.Condition
		if !supported {
			fresh = metav1.Condition{
				Type:               string(condType),
				Status:             metav1.ConditionUnknown,
				Reason:             hyperv1.StatusUnknownReason,
				Message:            "The control plane version cannot be determined; runtime GCP credential validation availability is unknown",
				ObservedGeneration: hc.Generation,
			}
			if known {
				fresh.Reason = hyperv1.UnsupportedControlPlaneVersionReason
				fresh.Message = "Runtime GCP credential validation requires control plane version 5.1 or later"
			}
		} else if hcpCond == nil || hcpCond.Status == metav1.ConditionUnknown {
			// Latch: keep an existing False with reason InvalidIdentityProvider on
			// the HC rather than downgrading to Unknown. This prevents a KAS-unavailable
			// signal during teardown from clobbering a previously confirmed Invalid
			// state and silently stopping orphan machine cleanup.
			existing := meta.FindStatusCondition(hc.Status.Conditions, string(condType))
			if existing != nil && existing.Status == metav1.ConditionFalse && existing.Reason == hyperv1.InvalidIdentityProvider {
				continue // keep the latched Invalid; nothing to update
			}
			fresh = metav1.Condition{
				Type:               string(condType),
				Status:             metav1.ConditionUnknown,
				Reason:             hyperv1.StatusUnknownReason,
				ObservedGeneration: hc.Generation,
			}
		} else {
			fresh = *hcpCond
			fresh.ObservedGeneration = hc.Generation
		}

		if meta.SetStatusCondition(&hc.Status.Conditions, fresh) {
			changed = true
		}
	}
	return changed
}

// validateWorkloadIdentityConfiguration validates the Workload Identity Federation configuration.
// This ensures all required fields are present and properly formatted.
func validateWorkloadIdentityConfiguration(hcluster *hyperv1.HostedCluster) error {
	// Note: GCP platform configuration nil check is handled by caller
	wif := hcluster.Spec.Platform.GCP.WorkloadIdentity

	// Validate project number format
	if wif.ProjectNumber == "" {
		return fmt.Errorf("project number is required")
	}
	// Additional validation is handled by OpenAPI schema

	// Validate pool ID format
	if wif.PoolID == "" {
		return fmt.Errorf("pool ID is required")
	}

	// Validate provider ID format
	if wif.ProviderID == "" {
		return fmt.Errorf("provider ID is required")
	}

	// Validate service account reference
	if wif.ServiceAccountsEmails.NodePool == "" {
		return fmt.Errorf("node pool service account email is required")
	}

	if wif.ServiceAccountsEmails.ControlPlane == "" {
		return fmt.Errorf("control plane service account email is required")
	}

	if wif.ServiceAccountsEmails.CloudController == "" {
		return fmt.Errorf("cloud controller service account email is required")
	}

	if wif.ServiceAccountsEmails.Storage == "" {
		return fmt.Errorf("storage service account email is required")
	}

	if wif.ServiceAccountsEmails.ImageRegistry == "" {
		return fmt.Errorf("image registry service account email is required")
	}

	if wif.ServiceAccountsEmails.Network == "" {
		return fmt.Errorf("network service account email is required")
	}

	// Note: the ingress service account is deliberately not validated here.
	// It is capability-gated and enforced only at creation time by the CLI;
	// the API does not require it. Clusters created without it (via direct
	// YAML) may have the Ingress capability enabled; failing validation here
	// would block the critical PlatformCredentials step for those clusters
	// with a misleading error. The missing account is instead surfaced as a
	// non-blocking condition in ReconcileCredentials.

	return nil
}

func (GCP) DeleteOrphanedMachines(ctx context.Context, c client.Client, hc *hyperv1.HostedCluster, controlPlaneNamespace string) error {
	if GetCredentialStatus(hc) != CredentialStatusInvalid {
		return nil
	}
	gcpMachineList := capigcp.GCPMachineList{}
	if err := c.List(ctx, &gcpMachineList, client.InNamespace(controlPlaneNamespace)); err != nil {
		return fmt.Errorf("failed to list GCPMachines in %s: %w", controlPlaneNamespace, err)
	}
	logger := ctrl.LoggerFrom(ctx)
	var errs []error
	for i := range gcpMachineList.Items {
		gcpMachine := &gcpMachineList.Items[i]
		if gcpMachine.DeletionTimestamp.IsZero() {
			continue
		}
		if removed := controllerutil.RemoveFinalizer(gcpMachine, capigcp.MachineFinalizer); !removed {
			continue
		}
		if err := c.Update(ctx, gcpMachine); err != nil {
			errs = append(errs, fmt.Errorf("failed to remove finalizer from GCPMachine %s/%s: %w", gcpMachine.Namespace, gcpMachine.Name, err))
			continue
		}
		logger.Info("removed CAPG finalizer from orphaned gcpmachine due to invalid GCP credentials", "machine", client.ObjectKeyFromObject(gcpMachine))
	}
	return utilerrors.NewAggregate(errs)
}
