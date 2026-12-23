package pki

import (
	"errors"
	"fmt"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	hyperconfigv1alpha1 "github.com/openshift/hypershift/api/openshift/config/v1alpha1"

	configv1alpha1 "github.com/openshift/api/config/v1alpha1"
	"github.com/openshift/library-go/pkg/crypto"
	librarygopki "github.com/openshift/library-go/pkg/pki"
)

// Well-known names of the certificates and keys the control plane operator's
// pki package mints, for use as namedCertificates and namedKeys override names.
//
// The format follows the hosted control-plane naming scheme openshift/enhancements#2115
// proposes for HyperShift (that enhancement is provisional; its HyperShift naming
// section is an open question pending SME confirmation — see the enhancement):
//   - the "hypershift.openshift.io/" prefix marks HyperShift-managed certificates;
//   - a single "control-plane" component segment groups every certificate the
//     control plane operator mints ("hypershift.openshift.io/control-plane.<cert>");
//   - the certificate part identifies the certificate by its managing component
//     and role (for example "control-plane.kube-apiserver-server"), reusing the
//     standalone role vocabulary where one exists.
//
// A certificate's category (CA, server, client, peer) is metadata on the
// certificate, not part of the override name; it is reported via the
// pki.openshift.io/category annotation on the Secrets the CPO mints (the annotation
// is written by a later PR). Override names are validated for format only, and one
// name may cover multiple certificates (for example, the etcd shard certificates
// share "control-plane.etcd-server" and "control-plane.etcd-peer").
//
// The list is deliberately partial. It excludes:
//   - the "<component>-service-account-kubeconfig" client certificates (ingress-operator,
//     dns-operator, cloud-credential-operator, kubevirt-csi-controller) and the webhook
//     kubeconfigs (aws-pod-identity-webhook, azure-workload-identity-webhook,
//     gcp-workload-identity-federation-webhook), all minted through the shared
//     service-account kubeconfig path;
//   - CPOv2-component self-minted certificates (endpoint-resolver, metrics-proxy,
//     ignition-server, external-oidc-webhook, cluster-api, ...), which the pki package
//     does not mint;
//   - the control-plane-pki-operator's break-glass certificates (added by the consuming PR);
//   - non-certificate objects (ConfigMaps, trust bundles, the KAS secret encryption config,
//     the IBM Cloud KMS WDEK).
//
// Adding a missing name later is additive and safe when it matches this scheme.
//
// These names are stable once a cluster stores an override for one: renaming a constant, or the
// name it declares, breaks every stored override that references the name (an unknown name falls
// through to the category override and defaults, silently). They are therefore immutable once
// the first consumer merges — furthermore constrained to the shape the enhancement proposes, so
// the implementation can converge with #2115 rather than fork from it.
const (
	// CA signers, minted by the control plane operator's pki package via
	// reconcileSelfSignedCA (control-plane-operator/controllers/hostedcontrolplane/pki/ca.go
	// and konnectivity.go).
	RootCAName                       = "hypershift.openshift.io/control-plane.root-ca"                                      // manifests.RootCASecret
	EtcdSignerName                   = "hypershift.openshift.io/control-plane.etcd-ca"                                      // manifests.EtcdSignerSecret
	EtcdMetricsSignerName            = "hypershift.openshift.io/control-plane.etcd-metrics-ca"                              // manifests.EtcdMetricsSignerSecret
	AggregatorClientSignerName       = "hypershift.openshift.io/control-plane.kube-apiserver-aggregator-front-proxy-ca"     // manifests.AggregatorClientSigner
	KubeControlPlaneSignerName       = "hypershift.openshift.io/control-plane.kube-apiserver-control-plane-client-ca"       // manifests.KubeControlPlaneSigner
	KubeAPIServerToKubeletSignerName = "hypershift.openshift.io/control-plane.kube-apiserver-kubelet-client-ca"             // manifests.KubeAPIServerToKubeletSigner
	SystemAdminSignerName            = "hypershift.openshift.io/control-plane.admin-kubeconfig-ca"                          // manifests.SystemAdminSigner
	HCCOSignerName                   = "hypershift.openshift.io/control-plane.hosted-cluster-config-operator-client-ca"     // manifests.HCCOSigner
	KASBootstrapContainerSignerName  = "hypershift.openshift.io/control-plane.kube-apiserver-bootstrap-container-client-ca" // manifests.KASBootstrapContainerSigner
	CSRSignerCAName                  = "hypershift.openshift.io/control-plane.kube-controller-manager-cluster-signing-ca"   // manifests.CSRSignerCASecret
	// KonnectivitySignerName is deprecated: it signs nothing since the four dedicated signers
	// took over in #9098. The Secret is still created so certs issued before the migration keep
	// verifying through the konnectivity-ca-bundle. Overrides on this name have no effect.
	KonnectivitySignerName               = "hypershift.openshift.io/control-plane.konnectivity-legacy-ca"         // manifests.KonnectivitySignerSecret (deprecated)
	KonnectivityServerServingSignerName  = "hypershift.openshift.io/control-plane.konnectivity-server-ca"         // manifests.KonnectivityServerServingSignerSecret
	KonnectivityClusterServingSignerName = "hypershift.openshift.io/control-plane.konnectivity-cluster-server-ca" // manifests.KonnectivityClusterServingSignerSecret
	KonnectivityServerAuthSignerName     = "hypershift.openshift.io/control-plane.konnectivity-client-ca"         // manifests.KonnectivityServerAuthSignerSecret
	KonnectivityClientAuthSignerName     = "hypershift.openshift.io/control-plane.konnectivity-agent-client-ca"   // manifests.KonnectivityClientAuthSignerSecret

	// Leaf certificates signed by the signers above, minted via
	// reconcileSignedCert. Includes server, client and peer certificates; the
	// constructor next to each constant declares the Secret identity.
	EtcdClientName                                      = "hypershift.openshift.io/control-plane.etcd-client"                                     // manifests.EtcdClientSecret
	EtcdServerName                                      = "hypershift.openshift.io/control-plane.etcd-server"                                     // manifests.EtcdServerSecret
	EtcdPeerName                                        = "hypershift.openshift.io/control-plane.etcd-peer"                                       // manifests.EtcdPeerSecret
	EtcdMetricsClientName                               = "hypershift.openshift.io/control-plane.etcd-metrics-client"                             // manifests.EtcdMetricsClientSecret
	KASServerCertName                                   = "hypershift.openshift.io/control-plane.kube-apiserver-server"                           // manifests.KASServerCertSecret
	KASServerPrivateCertName                            = "hypershift.openshift.io/control-plane.kube-apiserver-private-server"                   // manifests.KASServerPrivateCertSecret
	KASKubeletClientCertName                            = "hypershift.openshift.io/control-plane.kube-apiserver-kubelet-client"                   // manifests.KASKubeletClientCertSecret
	KASAggregatorCertName                               = "hypershift.openshift.io/control-plane.kube-apiserver-aggregator-front-proxy-client"    // manifests.KASAggregatorCertSecret
	KASBootstrapContainerClientCertName                 = "hypershift.openshift.io/control-plane.kube-apiserver-bootstrap-container-client"       // manifests.KASBootstrapContainerClientCertSecret
	KASMachineBootstrapClientCertName                   = "hypershift.openshift.io/control-plane.kubelet-bootstrap-client"                        // manifests.KASMachineBootstrapClientCertSecret
	KubeSchedulerClientCertName                         = "hypershift.openshift.io/control-plane.kube-scheduler-client"                           // manifests.KubeSchedulerClientCertSecret
	KubeControllerManagerClientCertName                 = "hypershift.openshift.io/control-plane.kube-controller-manager-client"                  // manifests.KubeControllerManagerClientCertSecret
	SystemAdminClientCertName                           = "hypershift.openshift.io/control-plane.admin-kubeconfig-client"                         // manifests.SystemAdminClientCertSecret
	HCCOClientCertName                                  = "hypershift.openshift.io/control-plane.hosted-cluster-config-operator-client"           // manifests.HCCOClientCertSecret
	MetricsClientCertName                               = "hypershift.openshift.io/control-plane.metrics-client"                                  // manifests.MetricsClientCertSecret
	KCMServerCertName                                   = "hypershift.openshift.io/control-plane.kube-controller-manager-server"                  // manifests.KCMServerCertSecret
	SchedulerServerCertName                             = "hypershift.openshift.io/control-plane.kube-scheduler-server"                           // manifests.SchedulerServerCertSecret
	OpenShiftAPIServerCertName                          = "hypershift.openshift.io/control-plane.openshift-apiserver-server"                      // manifests.OpenShiftAPIServerCertSecret
	OpenShiftOAuthAPIServerCertName                     = "hypershift.openshift.io/control-plane.openshift-oauth-apiserver-server"                // manifests.OpenShiftOAuthAPIServerCertSecret
	OpenShiftAuthenticatorCertName                      = "hypershift.openshift.io/control-plane.openshift-authenticator-client"                  // manifests.OpenshiftAuthenticatorCertSecret
	OpenShiftControllerManagerCertName                  = "hypershift.openshift.io/control-plane.openshift-controller-manager-server"             // manifests.OpenShiftControllerManagerCertSecret
	OpenShiftRouteControllerManagerCertName             = "hypershift.openshift.io/control-plane.openshift-route-controller-manager-server"       // manifests.OpenShiftRouteControllerManagerCertSecret
	ClusterPolicyControllerCertName                     = "hypershift.openshift.io/control-plane.cluster-policy-controller-server"                // manifests.ClusterPolicyControllerCertSecret
	KonnectivityServerName                              = "hypershift.openshift.io/control-plane.konnectivity-server"                             // manifests.KonnectivityServerSecret
	KonnectivityClusterName                             = "hypershift.openshift.io/control-plane.konnectivity-cluster-server"                     // manifests.KonnectivityClusterSecret
	KonnectivityClientName                              = "hypershift.openshift.io/control-plane.konnectivity-client"                             // manifests.KonnectivityClientSecret
	KonnectivityAgentName                               = "hypershift.openshift.io/control-plane.konnectivity-agent-client"                       // manifests.KonnectivityAgentSecret
	IngressCertName                                     = "hypershift.openshift.io/control-plane.ingress-router-server"                           // manifests.IngressCert
	OpenShiftOAuthServerCertName                        = "hypershift.openshift.io/control-plane.openshift-oauth-server"                          // manifests.OpenShiftOAuthServerCert
	MachineConfigServerCertName                         = "hypershift.openshift.io/control-plane.machine-config-server"                           // manifests.MachineConfigServerCert
	IgnitionServerCertName                              = "hypershift.openshift.io/control-plane.ignition-server-internal"                        // manifests.IgnitionServerCertSecret
	ClusterNodeTuningOperatorServingCertName            = "hypershift.openshift.io/control-plane.cluster-node-tuning-operator-server"             // manifests.ClusterNodeTuningOperatorServingCertSecret
	OLMPackageServerCertName                            = "hypershift.openshift.io/control-plane.olm-packageserver-server"                        // manifests.OLMPackageServerCertSecret
	OLMOperatorServingCertName                          = "hypershift.openshift.io/control-plane.olm-operator-server"                             // manifests.OLMOperatorServingCertSecret
	OLMCatalogOperatorServingCertName                   = "hypershift.openshift.io/control-plane.olm-catalog-operator-server"                     // manifests.OLMCatalogOperatorServingCertSecret
	ClusterVersionOperatorServerCertName                = "hypershift.openshift.io/control-plane.cluster-version-operator-server"                 // manifests.ClusterVersionOperatorServerCertSecret
	ClusterStorageOperatorServingCertName               = "hypershift.openshift.io/control-plane.cluster-storage-operator-server"                 // manifests.ClusterStorageOperatorServingCert
	ImageRegistryOperatorServingCertName                = "hypershift.openshift.io/control-plane.cluster-image-registry-operator-server"          // manifests.ImageRegistryOperatorServingCert
	CSISnapshotControllerOperatorServingCertName        = "hypershift.openshift.io/control-plane.csi-snapshot-controller-operator-server"         // manifests.CSISnapshotControllerOperatorServingCert
	AWSPodIdentityWebhookServingCertName                = "hypershift.openshift.io/control-plane.aws-pod-identity-webhook-server"                 // manifests.AWSPodIdentityWebhookServingCert
	AzureWorkloadIdentityWebhookServingCertName         = "hypershift.openshift.io/control-plane.azure-workload-identity-webhook-server"          // manifests.AzureWorkloadIdentityWebhookServingCert
	GCPWorkloadIdentityFederationWebhookServingCertName = "hypershift.openshift.io/control-plane.gcp-workload-identity-federation-webhook-server" // manifests.GCPWorkloadIdentityFederationWebhookServingCert
	AWSEBSCsiDriverOperatorServingCertName              = "hypershift.openshift.io/control-plane.aws-ebs-csi-driver-operator-server"              // manifests.AWSEBSCsiDriverOperatorServingCert
	AWSEBSCsiDriverControllerMetricsServingCertName     = "hypershift.openshift.io/control-plane.aws-ebs-csi-driver-controller-metrics-server"    // manifests.AWSEBSCsiDriverControllerMetricsServingCert
	AzureDiskCSIDriverOperatorServingCertName           = "hypershift.openshift.io/control-plane.azure-disk-csi-driver-operator-server"           // manifests.AzureDiskCSIDriverOperatorServingCertSecret
	AzureDiskCsiDriverControllerMetricsServingCertName  = "hypershift.openshift.io/control-plane.azure-disk-csi-driver-controller-metrics-server" // manifests.AzureDiskCsiDriverControllerMetricsServingCert
	AzureFileCSIDriverOperatorServingCertName           = "hypershift.openshift.io/control-plane.azure-file-csi-driver-operator-server"           // manifests.AzureFileCSIDriverOperatorServingCertSecret
	AzureFileCsiDriverControllerMetricsServingCertName  = "hypershift.openshift.io/control-plane.azure-file-csi-driver-controller-metrics-server" // manifests.AzureFileCsiDriverControllerMetricsServingCert
	GCPPDCsiDriverOperatorServingCertName               = "hypershift.openshift.io/control-plane.gcp-pd-csi-driver-operator-server"               // manifests.GCPPDCsiDriverOperatorServingCert
	GCPPDCsiDriverControllerMetricsServingCertName      = "hypershift.openshift.io/control-plane.gcp-pd-csi-driver-controller-metrics-server"     // manifests.GCPPDCsiDriverControllerMetricsServingCert
	MultusAdmissionControllerServingCertName            = "hypershift.openshift.io/control-plane.multus-admission-controller-server"              // manifests.MultusAdmissionControllerServingCert
	NetworkNodeIdentityControllerServingCertName        = "hypershift.openshift.io/control-plane.network-node-identity-server"                    // manifests.NetworkNodeIdentityControllerServingCert
	OVNControlPlaneMetricsServingCertName               = "hypershift.openshift.io/control-plane.ovn-control-plane-metrics-server"                // manifests.OVNControlPlaneMetricsServingCert

	// Keys generated outside of any certificate (keys.namedKeys), not certificates.
	ServiceAccountSigningKeyName = "hypershift.openshift.io/control-plane.sa-signing-key" // manifests.ServiceAccountSigningKeySecret
)

// ToUpstreamPKISpec converts the HyperShift copy of PKISpec (api/openshift/config/v1alpha1)
// into the upstream PKISpec that library-go's pki package consumes
// (github.com/openshift/api/config/v1alpha1). The two types are generated from the same
// upstream declarations and serialize identically; this function is the typed bridge so
// callers do not depend on that fact at the call site.
//
// Every field is converted field by field, and slices are deep-copied, so the result never
// aliases the input. A nil input yields the zero upstream PKISpec.
//
//nolint:staticcheck // SA1019: the deprecated certificateManagement shape must be converted until upstream removes it
func ToUpstreamPKISpec(in *hyperconfigv1alpha1.PKISpec) configv1alpha1.PKISpec {
	if in == nil {
		return configv1alpha1.PKISpec{}
	}
	return configv1alpha1.PKISpec{
		Certificates:          toUpstreamPKICertificatePolicy(in.Certificates),
		Keys:                  toUpstreamPKIKeyPolicy(in.Keys),
		CertificateManagement: toUpstreamPKICertificateManagement(in.CertificateManagement),
	}
}

// ControlPlaneConfigProvider returns a ConfigProvider serving the certificate policy in
// the hosted control plane's spec.pki.managed.configuration.
//
// It returns nil, library-go's signal for "no PKI policy configured; use legacy behavior",
// when any of the following holds:
//   - hcp itself is nil, or hcp.Spec.PKI is not set (spec.pki is optional and feature-gated),
//   - hcp.Spec.PKI.ManagementType is Unmanaged (HyperShift PKI reconciliation is disabled
//     and certificate material is supplied externally), or
//   - the discriminator is Managed, or unset (which defaults to Managed), and
//     managed.configuration is not set.
//
// The caller owns the decision of whether a provider should be consulted at all; library-go's
// ConfigProvider contract treats a nil provider as "use legacy behavior" and a missing PKI
// resource as an error, never as a signal to fall back.
//
// The legacy hypershift.openshift.io/disable-pki-reconciliation annotation and the adoption
// record annotation ("hypershift.openshift.io/pki-management-type", recorded by the
// hypershift-operator when it first sees spec.pki) are deliberately not consulted here.
// Those decide whether HyperShift reconciles PKI material at all, which is controller-side
// gating; a provider only translates the configured policy into something library-go can
// resolve, and constructing one for a cluster whose material is unmanaged would report
// policy that will never be applied. Callers that must honor the resolved management mode
// (for example spec.pki.managementType overridden by the annotation or the record) decide
// that before building a provider.
//
// Note on the deprecated certificateManagement shape: library-go translates it in its compat
// layer, where Unmanaged and Default map to the built-in OpenShift default policy (ECDSA
// P-256 everywhere, CAs P-384), NOT to HyperShift's legacy RSA-2048 behavior the shape's
// description advertises. That behavior is pinned in the package tests; whether to reject
// the deprecated shape at the API layer is a follow-up decision.
func ControlPlaneConfigProvider(hcp *hyperv1.HostedControlPlane) librarygopki.ConfigProvider {
	if hcp == nil {
		return nil
	}
	spec := hcp.Spec.PKI
	if spec == nil {
		return nil
	}
	// An unset discriminator defaults to Managed (API defaulting). Any unknown value yields
	// nil — legacy behavior is the safe default when serving from an out-of-date CRD.
	switch spec.ManagementType {
	case hyperv1.ManagedPKI, "":
	case hyperv1.UnmanagedPKI:
		return nil
	default:
		return nil
	}
	if spec.Managed.Configuration == nil {
		return nil
	}
	return librarygopki.NewStaticConfigProvider(ToUpstreamPKISpec(spec.Managed.Configuration))
}

// ErrNoManagedPKIConfiguration reports that the hosted control plane has no managed PKI
// configuration: spec.pki is unset, managementType is Unmanaged (or unknown), or Managed
// without managed.configuration. Callers performing legacy work (for example the CPO pki
// package) can distinguish this with errors.Is and take the legacy path. Name derived
// from ControlPlaneConfigProvider's nil return, which library-go treats as "use legacy
// behavior".
var ErrNoManagedPKIConfiguration = errors.New("hosted control plane has no managed PKI configuration")

// ResolveCertificate resolves the key specification for a certificate category and well-known
// name from the hosted control plane's spec.pki.managed.configuration. category is one of
// library-go's certificate type constants (CertificateTypeCA, CertificateTypeServer,
// CertificateTypeClient, CertificateTypePeer); name is the certificate's well-known prefixed
// qualified name (for example RootCAName), matched exactly against namedCertificates entries.
//
// It is a thin wrapper over ControlPlaneConfigProvider intended for callers outside
// library-go's certrotation (for example the CPO pki package when it mints a certificate).
// If the resolved configuration aliases the provider's storage, treat it as read-only.
//
// Error contract:
//   - ErrNoManagedPKIConfiguration — the control plane has no managed configuration; this is
//     the normal state of every cluster without spec.pki. Callers may fall back to the
//     legacy path only for this sentinel.
//   - any other error — the policy could not be resolved (for example because certificates
//     defaults are invalid, or the named entry is invalid). Callers must treat it as fatal
//     for the certificate at hand, never downgrade it to a default.
func ResolveCertificate(hcp *hyperv1.HostedControlPlane, category librarygopki.CertificateType, name string) (*crypto.KeySpec, error) {
	// Validate the category before resolving: named overrides resolve without
	// consulting it, so an unknown category would silently produce a config.
	switch category {
	case librarygopki.CertificateTypeCA,
		librarygopki.CertificateTypeServer,
		librarygopki.CertificateTypeClient,
		librarygopki.CertificateTypePeer:
	default:
		return nil, fmt.Errorf("unknown certificate type %q", category)
	}
	provider := ControlPlaneConfigProvider(hcp)
	if provider == nil {
		return nil, ErrNoManagedPKIConfiguration
	}
	spec, err := provider.Config()
	if err != nil {
		return nil, err
	}
	resolved, err := librarygopki.ResolveCertificateConfig(spec.Certificates, category, name)
	if err != nil {
		return nil, err
	}
	return &resolved.Key, nil
}

func toUpstreamPKICertificatePolicy(in hyperconfigv1alpha1.PKICertificatePolicy) configv1alpha1.PKICertificatePolicy {
	out := configv1alpha1.PKICertificatePolicy{
		Defaults:           toUpstreamPKIDefaultCertificateConfig(in.Defaults),
		CACertificates:     toUpstreamPKICertificateConfig(in.CACertificates),
		ServerCertificates: toUpstreamPKICertificateConfig(in.ServerCertificates),
		ClientCertificates: toUpstreamPKICertificateConfig(in.ClientCertificates),
	}
	if in.NamedCertificates != nil {
		out.NamedCertificates = make([]configv1alpha1.PKINamedCertificateConfig, 0, len(in.NamedCertificates))
		for i := range in.NamedCertificates {
			out.NamedCertificates = append(out.NamedCertificates, toUpstreamPKINamedCertificateConfig(&in.NamedCertificates[i]))
		}
	}
	return out
}

func toUpstreamPKINamedCertificateConfig(in *hyperconfigv1alpha1.PKINamedCertificateConfig) configv1alpha1.PKINamedCertificateConfig {
	return configv1alpha1.PKINamedCertificateConfig{
		Name:                 in.Name,
		PKICertificateConfig: toUpstreamPKICertificateConfig(in.PKICertificateConfig),
	}
}

func toUpstreamPKIKeyPolicy(in hyperconfigv1alpha1.PKIKeyPolicy) configv1alpha1.PKIKeyPolicy {
	out := configv1alpha1.PKIKeyPolicy{}
	if in.NamedKeys != nil {
		out.NamedKeys = make([]configv1alpha1.PKINamedKeyConfig, 0, len(in.NamedKeys))
		for i := range in.NamedKeys {
			out.NamedKeys = append(out.NamedKeys, toUpstreamPKINamedKeyConfig(&in.NamedKeys[i]))
		}
	}
	return out
}

func toUpstreamPKINamedKeyConfig(in *hyperconfigv1alpha1.PKINamedKeyConfig) configv1alpha1.PKINamedKeyConfig {
	return configv1alpha1.PKINamedKeyConfig{
		Name: in.Name,
		Key:  toUpstreamPKIKeyConfig(in.Key),
	}
}

func toUpstreamPKIDefaultCertificateConfig(in hyperconfigv1alpha1.PKIDefaultCertificateConfig) configv1alpha1.PKIDefaultCertificateConfig {
	return configv1alpha1.PKIDefaultCertificateConfig{
		Key: toUpstreamPKIKeyConfig(in.Key),
	}
}

func toUpstreamPKICertificateConfig(in hyperconfigv1alpha1.PKICertificateConfig) configv1alpha1.PKICertificateConfig {
	return configv1alpha1.PKICertificateConfig{
		Key: toUpstreamPKIKeyConfig(in.Key),
	}
}

func toUpstreamPKIKeyConfig(in hyperconfigv1alpha1.PKIKeyConfig) configv1alpha1.PKIKeyConfig {
	return configv1alpha1.PKIKeyConfig{
		Algorithm: configv1alpha1.PKIKeyAlgorithm(in.Algorithm),
		RSA: configv1alpha1.PKIRSAKeyConfig{
			KeySize: in.RSA.KeySize,
		},
		ECDSA: configv1alpha1.PKIECDSAKeyConfig{
			Curve: configv1alpha1.PKIECDSACurve(in.ECDSA.Curve),
		},
	}
}

//nolint:staticcheck // SA1019: the deprecated certificateManagement shape must be converted until upstream removes it
func toUpstreamPKICertificateManagement(in hyperconfigv1alpha1.PKICertificateManagement) configv1alpha1.PKICertificateManagement {
	return configv1alpha1.PKICertificateManagement{
		Mode:   configv1alpha1.PKICertificateManagementMode(in.Mode),
		Custom: toUpstreamCustomPKIPolicy(in.Custom),
	}
}

//nolint:staticcheck // SA1019: the deprecated certificateManagement shape must be converted until upstream removes it
func toUpstreamCustomPKIPolicy(in hyperconfigv1alpha1.CustomPKIPolicy) configv1alpha1.CustomPKIPolicy {
	return configv1alpha1.CustomPKIPolicy{
		PKIProfile: toUpstreamPKIProfile(in.PKIProfile),
	}
}

//nolint:staticcheck // SA1019: the deprecated certificateManagement shape must be converted until upstream removes it
func toUpstreamPKIProfile(in hyperconfigv1alpha1.PKIProfile) configv1alpha1.PKIProfile {
	return configv1alpha1.PKIProfile{
		Defaults:            toUpstreamPKIDefaultCertificateConfig(in.Defaults),
		SignerCertificates:  toUpstreamPKICertificateConfig(in.SignerCertificates),
		ServingCertificates: toUpstreamPKICertificateConfig(in.ServingCertificates),
		ClientCertificates:  toUpstreamPKICertificateConfig(in.ClientCertificates),
	}
}
