package assets

import (
	"bytes"
	"embed"
	_ "embed"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	cmdutil "github.com/openshift/hypershift/cmd/util"
	controlplaneoperatoroverrides "github.com/openshift/hypershift/hypershift-operator/controlplaneoperator-overrides"
	capicrdmigrator "github.com/openshift/hypershift/support/capi-crdmigrator"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/images"
	karpenterutil "github.com/openshift/hypershift/support/karpenter"
	"github.com/openshift/hypershift/support/metrics"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/proxy"
	"github.com/openshift/hypershift/support/rhobsmonitoring"
	"github.com/openshift/hypershift/support/supportedversion"

	configv1 "github.com/openshift/api/config/v1"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"

	"github.com/google/uuid"
	prometheusoperatorv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	cdicore "kubevirt.io/containerized-data-importer-api/pkg/apis/core"
)

const (
	// HypershiftOperatorPriortyClass is the priority class for the HO
	HypershiftOperatorPriortyClass = "hypershift-operator"

	// EtcdPriorityClass is for etcd pods.
	EtcdPriorityClass = "hypershift-etcd"

	// APICriticalPriorityClass is for pods that are required for API calls and
	// resource admission to succeed. This includes pods like kube-apiserver,
	// aggregated API servers, and webhooks.
	APICriticalPriorityClass = "hypershift-api-critical"

	// DefaultPriorityClass is for pods in the Hypershift control plane that are
	// not API critical but still need elevated priority.
	DefaultPriorityClass = "hypershift-control-plane"

	// PullSecretName is the name for the Secret containing a user's pull secret
	PullSecretName = "pull-secret"

	// DefaultExternalDNSInterval is the default polling interval for external-dns
	DefaultExternalDNSInterval = "1m"

	// DefaultExternalDNSMinEventSyncInterval is the minimum time between event-triggered external-dns syncs.
	DefaultExternalDNSMinEventSyncInterval = "5s"

	// DefaultExternalDNSAWSZonesCacheDuration is the default cache duration for AWS Route53 zones list
	DefaultExternalDNSAWSZonesCacheDuration = "1h"
)

var (
	// allowPrivilegeEscalation is used to set the status of the
	// privilegeEscalation on SeccompProfile
	allowPrivilegeEscalation = false

	// readOnlyRootFilesystem is used to set the container security
	// context to mount the root filesystem as read-only.
	readOnlyRootFilesystem = true

	// privileged is used to set the container security
	// context to run container as unprivileged.
	privileged = false
)

type HyperShiftNamespace struct {
	Name                       string
	EnableOCPClusterMonitoring bool
}

func (o HyperShiftNamespace) Build() *corev1.Namespace {
	namespace := &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Namespace",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: o.Name,
		},
	}

	// Add component label for workload discovery
	namespace.Labels = map[string]string{
		"hypershift.openshift.io/component": "operator",
	}
	if o.EnableOCPClusterMonitoring {
		namespace.Labels["openshift.io/cluster-monitoring"] = "true"
	}

	// Enable observability operator monitoring
	metrics.EnableOBOMonitoring(namespace)

	return namespace
}

const (
	awsCredsSecretName            = "hypershift-operator-aws-credentials"
	azureCredsSecretName          = "hypershift-operator-azure-credentials"
	oidcProviderS3CredsSecretName = "hypershift-operator-oidc-provider-s3-credentials"
	scaleFromZeroCredsSecretName  = "hypershift-operator-scale-from-zero-credentials"
	externaDNSCredsSecretName     = "external-dns-credentials"

	HypershiftOperatorName = "operator"

	// ControlPlaneReleasePullSecretNameEnvVar is the environment variable that
	// tells the hypershift-operator which Secret, in its own namespace, holds the
	// additional credentials for resolving a private control plane release image.
	// When it is unset the operator uses its default Secret name.
	ControlPlaneReleasePullSecretNameEnvVar = "CONTROL_PLANE_RELEASE_PULL_SECRET_NAME"

	HypershiftOperatorHealthProbePort     = 8081
	ExternalDNSDeploymentName             = "external-dns"
	HyperShiftInstallCLIVersionAnnotation = "hypershift.openshift.io/install-cli-version"
)

type HyperShiftOperatorCredentialsSecret struct {
	Namespace  *corev1.Namespace
	CredsBytes []byte
	CredsKey   string
}

func (o HyperShiftOperatorCredentialsSecret) Build() *corev1.Secret {
	secret := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      awsCredsSecretName,
			Namespace: o.Namespace.Name,
		},
		Data: map[string][]byte{
			o.CredsKey: o.CredsBytes,
		},
	}
	return secret
}

type HyperShiftOperatorAzureCredentialsSecret struct {
	Namespace  *corev1.Namespace
	CredsBytes []byte
	CredsKey   string
}

func (o HyperShiftOperatorAzureCredentialsSecret) Build() *corev1.Secret {
	secret := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      azureCredsSecretName,
			Namespace: o.Namespace.Name,
		},
		Data: map[string][]byte{
			o.CredsKey: o.CredsBytes,
		},
	}
	return secret
}

type HyperShiftOperatorOIDCProviderS3Secret struct {
	Namespace                      *corev1.Namespace
	OIDCStorageProviderS3CredBytes []byte
	CredsKey                       string
}

func (o HyperShiftOperatorOIDCProviderS3Secret) Build() *corev1.Secret {
	secret := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      oidcProviderS3CredsSecretName,
			Namespace: o.Namespace.Name,
		},
		Data: map[string][]byte{
			o.CredsKey: o.OIDCStorageProviderS3CredBytes,
		},
	}
	return secret
}

type ScaleFromZeroCredentialsSecret struct {
	Namespace  *corev1.Namespace
	CredsBytes []byte
	CredsKey   string
	Provider   string
}

func (o ScaleFromZeroCredentialsSecret) Build() *corev1.Secret {
	secret := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      scaleFromZeroCredsSecretName,
			Namespace: o.Namespace.Name,
		},
		Data: map[string][]byte{
			o.CredsKey: o.CredsBytes,
		},
	}
	return secret
}

type ExternalDNSCredsSecret struct {
	Namespace  *corev1.Namespace
	CredsBytes []byte
}

func (o ExternalDNSCredsSecret) Build() *corev1.Secret {
	secret := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      externaDNSCredsSecretName,
			Namespace: o.Namespace.Name,
		},
		Data: map[string][]byte{
			"credentials": o.CredsBytes,
		},
	}
	return secret
}

type ExternalDNSProvider string

const (
	AWSExternalDNSProvider   ExternalDNSProvider = "aws"
	AzureExternalDNSProvider ExternalDNSProvider = "azure"
	GCPExternalDNSProvider   ExternalDNSProvider = "google"
)

// UsesCRDSource reports whether external-dns for this provider runs with
// --source=crd (reading DNSEndpoint CRs) and therefore needs the DNSEndpoint
// CRD installed. Today only google delegates NS records via DNSEndpoint;
// add providers here as they adopt --source=crd.
func (p ExternalDNSProvider) UsesCRDSource() bool {
	return p == GCPExternalDNSProvider || p == AWSExternalDNSProvider
}

type ExternalDNSDeployment struct {
	Namespace             *corev1.Namespace
	Image                 string
	ServiceAccount        *corev1.ServiceAccount
	Provider              ExternalDNSProvider
	DomainFilter          string
	CredentialsSecret     *corev1.Secret
	TxtOwnerId            string
	Proxy                 *configv1.Proxy
	GoogleProject         string
	Interval              string
	AWSZonesCacheDuration string
	UseWebIdentity        bool
}

func (o ExternalDNSDeployment) Build() *appsv1.Deployment {
	replicas := int32(1)
	txtOwnerId := o.TxtOwnerId
	if txtOwnerId == "" {
		txtOwnerId = uuid.NewString()
	}
	interval := o.Interval
	if interval == "" {
		interval = DefaultExternalDNSInterval
	}
	awsZonesCacheDuration := o.AWSZonesCacheDuration
	if awsZonesCacheDuration == "" {
		awsZonesCacheDuration = DefaultExternalDNSAWSZonesCacheDuration
	}
	deployment := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Deployment",
			APIVersion: appsv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      ExternalDNSDeploymentName,
			Namespace: o.Namespace.Name,
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"name": ExternalDNSDeploymentName,
				},
			},
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"name":                    ExternalDNSDeploymentName,
						"app":                     ExternalDNSDeploymentName,
						hyperv1.OperatorComponent: ExternalDNSDeploymentName,
					},
				},
				Spec: corev1.PodSpec{
					PriorityClassName:  HypershiftOperatorPriortyClass,
					ServiceAccountName: o.ServiceAccount.Name,
					Containers: []corev1.Container{
						{
							Name:            "external-dns",
							Image:           o.Image,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Command:         []string{"/external-dns"},
							Args: []string{
								"--source=service",
								"--source=openshift-route",
								fmt.Sprintf("--domain-filter=%s", o.DomainFilter),
								fmt.Sprintf("--provider=%s", o.Provider),
								"--registry=txt",
								"--txt-suffix=-external-dns",
								fmt.Sprintf("--txt-owner-id=%s", txtOwnerId),
								fmt.Sprintf("--label-filter=%s!=%s", hyperv1.RouteVisibilityLabel, hyperv1.RouteVisibilityPrivate),
								fmt.Sprintf("--interval=%s", interval),
								"--txt-cache-interval=1h",
								"--events",
								fmt.Sprintf("--min-event-sync-interval=%s", DefaultExternalDNSMinEventSyncInterval),
							},
							Ports: []corev1.ContainerPort{{Name: "metrics", ContainerPort: 7979}},
							LivenessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									HTTPGet: &corev1.HTTPGetAction{
										Path:   "/healthz",
										Port:   intstr.FromInt(7979),
										Scheme: corev1.URISchemeHTTP,
									},
								},
								InitialDelaySeconds: 60,
								PeriodSeconds:       60,
								SuccessThreshold:    1,
								FailureThreshold:    5,
								TimeoutSeconds:      5,
							},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: resource.MustParse("20Mi"),
									corev1.ResourceCPU:    resource.MustParse("5m"),
								},
							},
							SecurityContext: &corev1.SecurityContext{
								ReadOnlyRootFilesystem: &readOnlyRootFilesystem,
								Privileged:             &privileged,
							},
							TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
						},
					},
					ImagePullSecrets: []corev1.LocalObjectReference{
						{
							Name: PullSecretName,
						},
					},
				},
			},
		},
	}

	// Add credentials volume and mount only if credentials secret is provided
	// For GCP with Workload Identity, no credentials secret is needed
	if o.CredentialsSecret != nil {
		deployment.Spec.Template.Spec.Containers[0].VolumeMounts = append(
			deployment.Spec.Template.Spec.Containers[0].VolumeMounts,
			corev1.VolumeMount{
				Name:      "credentials",
				MountPath: "/etc/provider",
			},
		)
		deployment.Spec.Template.Spec.Volumes = append(
			deployment.Spec.Template.Spec.Volumes,
			corev1.Volume{
				Name: "credentials",
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: o.CredentialsSecret.Name,
					},
				},
			},
		)
	}

	// Add platform specific settings
	switch o.Provider {
	case AWSExternalDNSProvider:
		deployment.Spec.Template.Spec.Containers[0].Env = append(deployment.Spec.Template.Spec.Containers[0].Env,
			corev1.EnvVar{
				Name:  "AWS_SHARED_CREDENTIALS_FILE",
				Value: "/etc/provider/credentials",
			},
			corev1.EnvVar{
				Name: "AWS_REGION",
				// external-dns only makes route53 requests which is a global service,
				// thus we can assume us-east-1 without having to request it on the command line
				Value: "us-east-1",
			})
		if o.UseWebIdentity {
			deployment.Spec.Template.Spec.Containers[0].Env = append(
				deployment.Spec.Template.Spec.Containers[0].Env,
				corev1.EnvVar{Name: "AWS_SDK_LOAD_CONFIG", Value: "1"},
			)
			deployment.Spec.Template.Spec.Containers[0].VolumeMounts = append(
				deployment.Spec.Template.Spec.Containers[0].VolumeMounts,
				corev1.VolumeMount{
					Name:      "token",
					MountPath: "/var/run/secrets/openshift/serviceaccount",
				},
			)
			deployment.Spec.Template.Spec.Volumes = append(
				deployment.Spec.Template.Spec.Volumes,
				corev1.Volume{
					Name: "token",
					VolumeSource: corev1.VolumeSource{
						Projected: &corev1.ProjectedVolumeSource{
							Sources: []corev1.VolumeProjection{
								{
									ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
										Audience: "openshift",
										Path:     "token",
									},
								},
							},
						},
					},
				},
			)
		}
		deployment.Spec.Template.Spec.Containers[0].Args = append(
			deployment.Spec.Template.Spec.Containers[0].Args,
			"--aws-zone-type=public",
			"--aws-batch-change-interval=10s",
			fmt.Sprintf("--aws-zones-cache-duration=%s", awsZonesCacheDuration),
		)
		// --source=crd and NS record management are added by the shared
		// UsesCRDSource() block below.
	case AzureExternalDNSProvider:
		// Increase the Azure SDK retry count from the default of 3 to handle transient
		// 429 (Too Many Requests) responses from the Azure DNS API with exponential backoff.
		// See: https://github.com/kubernetes-sigs/external-dns/blob/master/docs/tutorials/azure.md#throttling
		deployment.Spec.Template.Spec.Containers[0].Env = append(deployment.Spec.Template.Spec.Containers[0].Env,
			corev1.EnvVar{
				Name:  "AZURE_SDK_MAX_RETRIES",
				Value: "5",
			})
		deployment.Spec.Template.Spec.Containers[0].Args = append(
			deployment.Spec.Template.Spec.Containers[0].Args,
			"--azure-config-file=/etc/provider/credentials",
		)
	case GCPExternalDNSProvider:
		if len(o.GoogleProject) > 0 {
			deployment.Spec.Template.Spec.Containers[0].Args = append(
				deployment.Spec.Template.Spec.Containers[0].Args,
				fmt.Sprintf("--google-project=%s", o.GoogleProject),
			)
		}
	}

	// Add CRD source for providers that need DNSEndpoint CR support
	if o.Provider.UsesCRDSource() {
		// Add DNSEndpoint CRD source for ingress zone delegation.
		// This allows external-dns to process DNSEndpoint resources created by
		// the control-plane-operator for NS record delegation to hosted clusters.
		deployment.Spec.Template.Spec.Containers[0].Args = append(
			deployment.Spec.Template.Spec.Containers[0].Args,
			"--source=crd",
			// Enable NS record management for zone delegation (required opt-in)
			// External-dns only manages A, AAAA, CNAME by default
			"--managed-record-types=A",
			"--managed-record-types=AAAA",
			"--managed-record-types=CNAME",
			"--managed-record-types=NS",
		)
	}

	// Add proxy settings if cluster has a proxy
	if o.Proxy != nil {
		proxy.SetEnvVarsTo(&deployment.Spec.Template.Spec.Containers[0].Env, o.Proxy.Status.HTTPProxy, o.Proxy.Status.HTTPSProxy, o.Proxy.Status.NoProxy)
	}

	return deployment
}

type MonitoringDashboardTemplate struct {
	Namespace string
}

//go:embed dashboard-template/monitoring-dashboard-template.json
var monitoringDashboardTemplate string

func (o MonitoringDashboardTemplate) Build() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "monitoring-dashboard-template",
			Namespace: o.Namespace,
		},
		Data: map[string]string{
			"template": monitoringDashboardTemplate,
		},
	}
}

type TechPreviewFeatureGateConfig struct {
	Namespace          string
	TechPreviewEnabled string
}

func (o TechPreviewFeatureGateConfig) Build() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "feature-gate",
			Namespace: o.Namespace,
		},
		Data: map[string]string{
			"TechPreviewEnabled": o.TechPreviewEnabled,
		},
	}
}

type HyperShiftOperatorDeployment struct {
	AdditionalTrustBundle                   *corev1.ConfigMap
	OpenShiftTrustBundle                    *corev1.ConfigMap
	Namespace                               *corev1.Namespace
	OperatorImage                           string
	Images                                  map[string]string
	ServiceAccount                          *corev1.ServiceAccount
	Replicas                                int32
	EnableOCPClusterMonitoring              bool
	EnableCIDebugOutput                     bool
	EnableWebhook                           bool
	EnableValidatingWebhook                 bool
	PrivatePlatform                         string
	AWSPrivateSecret                        *corev1.Secret
	AWSPrivateSecretKey                     string
	AWSPrivateRegion                        string
	AzurePrivateSecret                      *corev1.Secret
	AzurePrivateSecretKey                   string
	AzurePLSManagedIdentityClientID         string
	AzurePLSSubscriptionID                  string
	AzurePLSResourceGroup                   string
	GCPProject                              string
	GCPRegion                               string
	OIDCBucketName                          string
	OIDCBucketRegion                        string
	OIDCStorageProviderS3Secret             *corev1.Secret
	OIDCStorageProviderS3SecretKey          string
	MetricsSet                              metrics.MetricsSet
	IncludeVersion                          bool
	UWMTelemetry                            bool
	RHOBSMonitoring                         bool
	EnableGMPMonitoring                     bool
	CVOPrometheusURL                        string
	MonitoringDashboards                    bool
	CertRotationScale                       time.Duration
	EnableCVOManagementClusterMetricsAccess bool
	EnableDedicatedRequestServingIsolation  bool
	ManagedService                          string
	EnableSizeTagging                       bool
	EnableEtcdRecovery                      bool
	EnableCPOOverrides                      bool
	EnableKarpenterOperator                 bool
	AdditionalOperatorEnvVars               map[string]string
	AROHCPKeyVaultUsersClientID             string
	TechPreviewNoUpgrade                    bool
	RegistryOverrides                       string
	PlatformsInstalled                      string
	ControlPlaneReleasePullSecretName       string
	ImagePullPolicy                         string
	EnableAuditLogPersistence               bool
	ScaleFromZeroSecret                     *corev1.Secret
	ScaleFromZeroSecretKey                  string
	ScaleFromZeroProvider                   string
	CAPIStorageVersion                      string
	HCPEgressBlockCIDRs                     []string
}

func (o HyperShiftOperatorDeployment) Build() *appsv1.Deployment {
	args := o.buildArgs()
	envVars := o.buildEnvVars()
	var volumeMounts []corev1.VolumeMount
	var initVolumeMounts []corev1.VolumeMount
	var volumes []corev1.Volume

	o.addWebhookResources(&args, &volumeMounts, &volumes)
	o.addOIDCResources(&args, &volumeMounts, &volumes)
	o.addScaleFromZeroResources(&args, &volumeMounts, &volumes)

	if o.UWMTelemetry {
		args = append(args, "--enable-uwm-telemetry-remote-write")
	}

	image := o.resolveImage()
	o.addImageTagEnvVars(&envVars)
	o.addPrivatePlatformResources(&envVars, &volumeMounts, &volumes)

	deployment := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Deployment",
			APIVersion: appsv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      HypershiftOperatorName,
			Namespace: o.Namespace.Name,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &o.Replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"name": HypershiftOperatorName,
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"name":                    HypershiftOperatorName,
						hyperv1.OperatorComponent: HypershiftOperatorName,
						"app":                     HypershiftOperatorName,
					},
				},
				Spec: corev1.PodSpec{
					Affinity: &corev1.Affinity{
						PodAntiAffinity: &corev1.PodAntiAffinity{
							PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{
								{
									PodAffinityTerm: corev1.PodAffinityTerm{
										LabelSelector: &metav1.LabelSelector{
											MatchExpressions: []metav1.LabelSelectorRequirement{
												{
													Key:      "name",
													Operator: metav1.LabelSelectorOpIn,
													Values:   []string{HypershiftOperatorName},
												},
											},
										},
										TopologyKey: "kubernetes.io/hostname",
									},
									Weight: 10,
								},
							},
						},
					},
					PriorityClassName:  HypershiftOperatorPriortyClass,
					ServiceAccountName: o.ServiceAccount.Name,
					InitContainers: []corev1.Container{
						{
							Name:            "init-environment",
							Image:           image,
							ImagePullPolicy: corev1.PullPolicy(o.ImagePullPolicy),
							Command:         []string{"/usr/bin/hypershift-operator"},
							Args:            []string{"init"},
							SecurityContext: &corev1.SecurityContext{
								RunAsUser:              ptr.To[int64](1000),
								ReadOnlyRootFilesystem: &readOnlyRootFilesystem,
								Privileged:             &privileged,
							},
							TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
							VolumeMounts:             initVolumeMounts,
						},
					},
					Containers: []corev1.Container{
						{
							Name: HypershiftOperatorName,
							// needed since hypershift operator runs with anyuuid scc
							SecurityContext: &corev1.SecurityContext{
								AllowPrivilegeEscalation: &allowPrivilegeEscalation,
								Capabilities: &corev1.Capabilities{
									Drop: []corev1.Capability{
										"ALL",
									},
								},
								RunAsUser: ptr.To[int64](1000),
								SeccompProfile: &corev1.SeccompProfile{
									Type: corev1.SeccompProfileTypeRuntimeDefault,
								},
								ReadOnlyRootFilesystem: &readOnlyRootFilesystem,
								Privileged:             &privileged,
							},
							Image:           image,
							ImagePullPolicy: corev1.PullPolicy(o.ImagePullPolicy),
							Env:             envVars,
							Command:         []string{"/usr/bin/hypershift-operator"},
							Args:            args,
							LivenessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									HTTPGet: &corev1.HTTPGetAction{
										Path:   "/healthz",
										Port:   intstr.FromInt(HypershiftOperatorHealthProbePort),
										Scheme: corev1.URISchemeHTTP,
									},
								},
								InitialDelaySeconds: int32(60),
								PeriodSeconds:       int32(60),
								SuccessThreshold:    int32(1),
								FailureThreshold:    int32(5),
								TimeoutSeconds:      int32(5),
							},
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									HTTPGet: &corev1.HTTPGetAction{
										Path:   "/readyz",
										Port:   intstr.FromInt(HypershiftOperatorHealthProbePort),
										Scheme: corev1.URISchemeHTTP,
									},
								},
								InitialDelaySeconds: int32(15),
								PeriodSeconds:       int32(60),
								SuccessThreshold:    int32(1),
								FailureThreshold:    int32(3),
								TimeoutSeconds:      int32(5),
							},
							Ports: []corev1.ContainerPort{
								{
									Name:          "metrics",
									ContainerPort: 9000,
									Protocol:      corev1.ProtocolTCP,
								},
								{
									Name:          "manager",
									ContainerPort: 9443,
									Protocol:      corev1.ProtocolTCP,
								},
								{
									Name:          "health",
									ContainerPort: HypershiftOperatorHealthProbePort,
									Protocol:      corev1.ProtocolTCP,
								},
							},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceMemory: resource.MustParse("150Mi"),
									corev1.ResourceCPU:    resource.MustParse("10m"),
								},
							},
							TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
							VolumeMounts:             volumeMounts,
						},
					},
					Volumes: volumes,
				},
			},
		},
	}

	// Azure Workload Identity requires this pod label for the webhook to inject
	// federated tokens (AZURE_CLIENT_ID, AZURE_TENANT_ID, AZURE_FEDERATED_TOKEN_FILE).
	if o.AzurePLSManagedIdentityClientID != "" {
		deployment.Spec.Template.Labels["azure.workload.identity/use"] = "true"
	}

	if o.IncludeVersion {
		deployment.Annotations = map[string]string{
			HyperShiftInstallCLIVersionAnnotation: supportedversion.String(),
		}
	}

	if o.AdditionalTrustBundle != nil {
		// Add trusted-ca mount with optional configmap
		podspec.DeploymentAddTrustBundleVolume(&corev1.LocalObjectReference{Name: o.AdditionalTrustBundle.Name}, deployment)
	}

	if o.OpenShiftTrustBundle != nil {
		deployment.Spec.Template.Spec.InitContainers[0].VolumeMounts = append(deployment.Spec.Template.Spec.InitContainers[0].VolumeMounts, corev1.VolumeMount{
			Name:      "openshift-config-managed-trusted-ca-bundle",
			MountPath: "/var/run/ca-trust",
			ReadOnly:  true,
		})
		deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, corev1.Volume{
			Name: "openshift-config-managed-trusted-ca-bundle",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: o.OpenShiftTrustBundle.Name},
					Items:                []corev1.KeyToPath{{Key: "ca-bundle.crt", Path: "tls-ca-bundle.pem"}},
					Optional:             ptr.To(true),
				},
			},
		})

		deployment.Spec.Template.Spec.Containers[0].VolumeMounts = append(deployment.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      "trusted-ca-bundle",
			MountPath: "/etc/pki/ca-trust/extracted/pem",
			ReadOnly:  true,
		})
		deployment.Spec.Template.Spec.InitContainers[0].VolumeMounts = append(deployment.Spec.Template.Spec.InitContainers[0].VolumeMounts, corev1.VolumeMount{
			Name:      "trusted-ca-bundle",
			MountPath: "/trust-bundle",
		})
		deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, corev1.Volume{
			Name: "trusted-ca-bundle",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		})
	}

	return deployment
}

func (o HyperShiftOperatorDeployment) buildArgs() []string {
	args := []string{
		"run",
		"--namespace=$(MY_NAMESPACE)",
		"--pod-name=$(MY_NAME)",
		"--metrics-addr=:9000",
		fmt.Sprintf("--enable-dedicated-request-serving-isolation=%t", o.EnableDedicatedRequestServingIsolation),
		fmt.Sprintf("--enable-ocp-cluster-monitoring=%t", o.EnableOCPClusterMonitoring),
		fmt.Sprintf("--enable-ci-debug-output=%t", o.EnableCIDebugOutput),
		fmt.Sprintf("--private-platform=%s", o.PrivatePlatform),
	}
	for _, cidr := range o.HCPEgressBlockCIDRs {
		args = append(args, fmt.Sprintf("--hcp-egress-block-cidrs=%s", cidr))
	}
	if o.RegistryOverrides != "" {
		args = append(args, fmt.Sprintf("--registry-overrides=%s", o.RegistryOverrides))
	}
	if o.EnableGMPMonitoring {
		args = append(args, "--enable-gmp-monitoring")
	}
	return args
}

func (o HyperShiftOperatorDeployment) buildEnvVars() []corev1.EnvVar {
	envVars := []corev1.EnvVar{
		{
			Name: "MY_NAMESPACE",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.namespace",
				},
			},
		},
		{
			Name: "MY_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					FieldPath: "metadata.name",
				},
			},
		},
		metrics.MetricsSetToEnv(o.MetricsSet),
		{
			Name:  "CERT_ROTATION_SCALE",
			Value: o.CertRotationScale.String(),
		},
		{
			Name:  "KUBE_FEATURE_WatchListClient",
			Value: "false",
		},
	}

	// Added before the additional variables, which skip a name already present, so
	// that the dedicated flag takes precedence over --additional-operator-env-vars
	// and the variable is not rendered twice.
	if o.ControlPlaneReleasePullSecretName != "" {
		envVars = append(envVars, corev1.EnvVar{Name: ControlPlaneReleasePullSecretNameEnvVar, Value: o.ControlPlaneReleasePullSecretName})
	}

	for key, value := range o.AdditionalOperatorEnvVars {
		trimmedKey := strings.TrimSpace(key)
		trimmedValue := strings.TrimSpace(value)
		if trimmedKey != "" &&
			trimmedValue != "" &&
			!slices.ContainsFunc(envVars, func(e corev1.EnvVar) bool {
				return e.Name == trimmedKey
			}) {
			envVars = append(envVars, corev1.EnvVar{
				Name:  trimmedKey,
				Value: trimmedValue,
			})
		}
	}

	if o.TechPreviewNoUpgrade {
		envVars = append(envVars, corev1.EnvVar{Name: "HYPERSHIFT_FEATURESET", Value: string(configv1.TechPreviewNoUpgrade)})
	}
	if o.EnableAuditLogPersistence {
		envVars = append(envVars, corev1.EnvVar{Name: "ENABLE_AUDIT_LOG_PERSISTENCE", Value: "true"})
	}
	if o.EnableCVOManagementClusterMetricsAccess {
		envVars = append(envVars, corev1.EnvVar{Name: config.EnableCVOManagementClusterMetricsAccessEnvVar, Value: "1"})
	}
	if len(o.ManagedService) > 0 {
		envVars = append(envVars, corev1.EnvVar{Name: "MANAGED_SERVICE", Value: o.ManagedService})
	}
	if len(o.AROHCPKeyVaultUsersClientID) > 0 {
		envVars = append(envVars, corev1.EnvVar{Name: config.AROHCPKeyVaultManagedIdentityClientID, Value: o.AROHCPKeyVaultUsersClientID})
	}
	if o.EnableSizeTagging {
		envVars = append(envVars, corev1.EnvVar{Name: "ENABLE_SIZE_TAGGING", Value: "1"})
	}
	if o.EnableEtcdRecovery {
		envVars = append(envVars, corev1.EnvVar{Name: config.EnableEtcdRecoveryEnvVar, Value: "1"})
	}
	if o.EnableCPOOverrides {
		envVars = append(envVars, corev1.EnvVar{Name: controlplaneoperatoroverrides.CPOOverridesEnvVar, Value: "1"})
	}
	if o.EnableKarpenterOperator {
		envVars = append(envVars, corev1.EnvVar{Name: karpenterutil.EnableStandaloneKarpenterOperatorEnvVar, Value: "1"})
	}
	if len(o.CAPIStorageVersion) > 0 {
		envVars = append(envVars, corev1.EnvVar{Name: capicrdmigrator.CAPIStorageVersionEnvVar, Value: o.CAPIStorageVersion})
	}
	if len(o.PlatformsInstalled) > 0 {
		envVars = append(envVars, corev1.EnvVar{Name: "PLATFORMS_INSTALLED", Value: o.PlatformsInstalled})
	}
	if o.RHOBSMonitoring {
		envVars = append(envVars, corev1.EnvVar{Name: rhobsmonitoring.EnvironmentVariable, Value: "1"})
	}
	if o.CVOPrometheusURL != "" {
		envVars = append(envVars, corev1.EnvVar{Name: config.CVOPrometheusURLEnvVar, Value: o.CVOPrometheusURL})
	}
	if o.MonitoringDashboards {
		envVars = append(envVars, corev1.EnvVar{Name: "MONITORING_DASHBOARDS", Value: "1"})
	}
	return envVars
}

func (o HyperShiftOperatorDeployment) addWebhookResources(args *[]string, volumeMounts *[]corev1.VolumeMount, volumes *[]corev1.Volume) {
	if !o.EnableWebhook {
		return
	}
	*volumeMounts = append(*volumeMounts, corev1.VolumeMount{
		Name:      "serving-cert",
		MountPath: "/var/run/secrets/serving-cert",
	})
	*volumes = append(*volumes, corev1.Volume{
		Name: "serving-cert",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: "manager-serving-cert",
				Optional:   ptr.To(true),
			},
		},
	})
	*args = append(*args, "--cert-dir=/var/run/secrets/serving-cert")
	if o.EnableValidatingWebhook {
		*args = append(*args, "--enable-validating-webhook=true")
	}
}

func (o HyperShiftOperatorDeployment) addOIDCResources(args *[]string, volumeMounts *[]corev1.VolumeMount, volumes *[]corev1.Volume) {
	if len(o.OIDCBucketName) == 0 || len(o.OIDCBucketRegion) == 0 || len(o.OIDCStorageProviderS3SecretKey) == 0 ||
		o.OIDCStorageProviderS3Secret == nil || len(o.OIDCStorageProviderS3Secret.Name) == 0 {
		return
	}
	*args = append(
		*args,
		"--oidc-storage-provider-s3-bucket-name="+o.OIDCBucketName,
		"--oidc-storage-provider-s3-region="+o.OIDCBucketRegion,
		"--oidc-storage-provider-s3-credentials=/etc/oidc-storage-provider-s3-creds/"+o.OIDCStorageProviderS3SecretKey,
	)
	*volumeMounts = append(*volumeMounts, corev1.VolumeMount{
		Name:      "oidc-storage-provider-s3-creds",
		MountPath: "/etc/oidc-storage-provider-s3-creds",
	})
	*volumes = append(*volumes, corev1.Volume{
		Name: "oidc-storage-provider-s3-creds",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: o.OIDCStorageProviderS3Secret.Name,
			},
		},
	})
}

func (o HyperShiftOperatorDeployment) addScaleFromZeroResources(args *[]string, volumeMounts *[]corev1.VolumeMount, volumes *[]corev1.Volume) {
	if o.ScaleFromZeroSecret == nil || len(o.ScaleFromZeroSecret.Name) == 0 || len(o.ScaleFromZeroSecretKey) == 0 || len(o.ScaleFromZeroProvider) == 0 {
		return
	}
	*args = append(
		*args,
		"--scale-from-zero-provider="+o.ScaleFromZeroProvider,
		"--scale-from-zero-creds=/etc/scale-from-zero-creds/"+o.ScaleFromZeroSecretKey,
	)
	*volumeMounts = append(*volumeMounts, corev1.VolumeMount{
		Name:      "scale-from-zero-creds",
		MountPath: "/etc/scale-from-zero-creds",
		ReadOnly:  true,
	})
	*volumes = append(*volumes, corev1.Volume{
		Name: "scale-from-zero-creds",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: o.ScaleFromZeroSecret.Name,
			},
		},
	})
}

func (o HyperShiftOperatorDeployment) resolveImage() string {
	image := o.OperatorImage
	if mapImage, ok := o.Images["hypershift-operator"]; ok {
		image = mapImage
	}
	return image
}

func (o HyperShiftOperatorDeployment) addImageTagEnvVars(envVars *[]corev1.EnvVar) {
	tagMapping := images.TagMapping()
	for tag, ref := range o.Images {
		if envVar, exists := tagMapping[tag]; exists {
			*envVars = append(*envVars, corev1.EnvVar{
				Name:  envVar,
				Value: ref,
			})
		}
	}
}

func (o HyperShiftOperatorDeployment) addPrivatePlatformResources(envVars *[]corev1.EnvVar, volumeMounts *[]corev1.VolumeMount, volumes *[]corev1.Volume) {
	privatePlatformType := hyperv1.PlatformType(o.PrivatePlatform)
	if privatePlatformType == hyperv1.NonePlatform {
		return
	}
	switch privatePlatformType {
	case hyperv1.AWSPlatform:
		*volumes = append(*volumes, corev1.Volume{
			Name: "credentials",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: o.AWSPrivateSecret.Name,
				},
			},
		})
		*volumeMounts = append(*volumeMounts, corev1.VolumeMount{
			Name:      "credentials",
			MountPath: "/etc/provider",
		})
		*envVars = append(
			*envVars,
			corev1.EnvVar{Name: "AWS_SHARED_CREDENTIALS_FILE", Value: "/etc/provider/" + o.AWSPrivateSecretKey},
			corev1.EnvVar{Name: "AWS_REGION", Value: o.AWSPrivateRegion},
			corev1.EnvVar{Name: "AWS_SDK_LOAD_CONFIG", Value: "1"},
		)
		*volumeMounts = append(*volumeMounts, corev1.VolumeMount{
			Name:      "token",
			MountPath: "/var/run/secrets/openshift/serviceaccount",
		})
		*volumes = append(*volumes, corev1.Volume{
			Name: "token",
			VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{
					Sources: []corev1.VolumeProjection{
						{
							ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
								Audience: "openshift",
								Path:     "token",
							},
						},
					},
				},
			},
		})
	case hyperv1.AzurePlatform:
		o.addAzurePlatformResources(envVars, volumeMounts, volumes)
	case hyperv1.GCPPlatform:
		if o.GCPProject != "" {
			*envVars = append(*envVars, corev1.EnvVar{Name: "GCP_PROJECT", Value: o.GCPProject})
		}
		if o.GCPRegion != "" {
			*envVars = append(*envVars, corev1.EnvVar{Name: "GCP_REGION", Value: o.GCPRegion})
		}
	}
}

func (o HyperShiftOperatorDeployment) addAzurePlatformResources(envVars *[]corev1.EnvVar, volumeMounts *[]corev1.VolumeMount, volumes *[]corev1.Volume) {
	if o.AzurePLSResourceGroup != "" {
		*envVars = append(*envVars, corev1.EnvVar{Name: "AZURE_RESOURCE_GROUP", Value: o.AzurePLSResourceGroup})
	}
	// Workload identity mode: the SA annotation triggers Azure AD Workload Identity
	// webhook to inject federated tokens. Set the client ID as an env var so the
	// HO platform controller can construct credentials.
	if o.AzurePLSManagedIdentityClientID != "" {
		*envVars = append(*envVars, corev1.EnvVar{Name: "AZURE_PLS_CLIENT_ID", Value: o.AzurePLSManagedIdentityClientID})
		if o.AzurePLSSubscriptionID != "" {
			*envVars = append(*envVars, corev1.EnvVar{Name: "AZURE_SUBSCRIPTION_ID", Value: o.AzurePLSSubscriptionID})
		}
	} else if o.AzurePrivateSecret != nil && len(o.AzurePrivateSecret.Name) > 0 && len(o.AzurePrivateSecretKey) > 0 {
		*volumes = append(*volumes, corev1.Volume{
			Name: "azure-credentials",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: o.AzurePrivateSecret.Name,
				},
			},
		})
		*volumeMounts = append(*volumeMounts, corev1.VolumeMount{
			Name:      "azure-credentials",
			MountPath: "/etc/azure-provider",
			ReadOnly:  true,
		})
		*envVars = append(*envVars, corev1.EnvVar{
			Name:  "AZURE_CREDENTIALS_FILE",
			Value: "/etc/azure-provider/" + o.AzurePrivateSecretKey,
		})
	}
}

type HyperShiftOperatorService struct {
	Namespace *corev1.Namespace
}

func (o HyperShiftOperatorService) Build() *corev1.Service {
	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace.Name,
			Name:      HypershiftOperatorName,
			Labels: map[string]string{
				"name": HypershiftOperatorName,
			},
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeClusterIP,
			Selector: map[string]string{
				"name": HypershiftOperatorName,
			},
			Ports: []corev1.ServicePort{
				{
					Name:       "metrics",
					Protocol:   corev1.ProtocolTCP,
					Port:       9393,
					TargetPort: intstr.FromString("metrics"),
				},
				{
					Name:       "manager",
					Protocol:   corev1.ProtocolTCP,
					Port:       443,
					TargetPort: intstr.FromString("manager"),
				},
			},
		},
	}
}

type HyperShiftOperatorPodDisruptionBudget struct {
	Namespace *corev1.Namespace
}

func (o HyperShiftOperatorPodDisruptionBudget) Build() *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PodDisruptionBudget",
			APIVersion: policyv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace.Name,
			Name:      HypershiftOperatorName,
			Labels: map[string]string{
				"name": HypershiftOperatorName,
			},
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"name": HypershiftOperatorName,
				},
			},
			// Allow one operator pod to be evicted during voluntary disruptions
			// (e.g. node drains). With the default 2 replicas, this still keeps
			// one pod available, while avoiding a drain deadlock with 1 replica.
			MaxUnavailable:             ptr.To(intstr.FromInt32(1)),
			UnhealthyPodEvictionPolicy: ptr.To(policyv1.AlwaysAllow),
		},
	}
}

type ExternalDNSServiceAccount struct {
	Namespace *corev1.Namespace
}

func (o ExternalDNSServiceAccount) Build() *corev1.ServiceAccount {
	sa := &corev1.ServiceAccount{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ServiceAccount",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace.Name,
			Name:      "external-dns",
		},
	}
	return sa
}

type ExternalDNSClusterRole struct{}

func (o ExternalDNSClusterRole) Build() *rbacv1.ClusterRole {
	role := &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ClusterRole",
			APIVersion: rbacv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "external-dns",
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"route.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{""},
				Resources: []string{
					"endpoints",
					"services",
					"nodes",
					"pods",
				},
				Verbs: []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"externaldns.k8s.io"},
				Resources: []string{"dnsendpoints"},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"externaldns.k8s.io"},
				Resources: []string{"dnsendpoints/status"},
				Verbs:     []string{"get", "update", "patch"},
			},
		},
	}
	return role
}

type ExternalDNSClusterRoleBinding struct {
	ClusterRole    *rbacv1.ClusterRole
	ServiceAccount *corev1.ServiceAccount
}

func (o ExternalDNSClusterRoleBinding) Build() *rbacv1.ClusterRoleBinding {
	binding := &rbacv1.ClusterRoleBinding{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ClusterRoleBinding",
			APIVersion: rbacv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "external-dns",
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     o.ClusterRole.Name,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      o.ServiceAccount.Name,
				Namespace: o.ServiceAccount.Namespace,
			},
		},
	}
	return binding
}

type ExternalDNSPodMonitor struct {
	Namespace *corev1.Namespace
}

func (o ExternalDNSPodMonitor) Build() *prometheusoperatorv1.PodMonitor {
	return &prometheusoperatorv1.PodMonitor{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PodMonitor",
			APIVersion: prometheusoperatorv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace.Name,
			Name:      ExternalDNSDeploymentName,
		},
		Spec: prometheusoperatorv1.PodMonitorSpec{
			JobLabel: "component",
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"name": ExternalDNSDeploymentName,
				},
			},
			PodMetricsEndpoints: []prometheusoperatorv1.PodMetricsEndpoint{
				{
					Port:     ptr.To("metrics"),
					Interval: "30s",
				},
			},
		},
	}
}

type HyperShiftOperatorServiceAccount struct {
	Namespace *corev1.Namespace
}

func (o HyperShiftOperatorServiceAccount) Build() *corev1.ServiceAccount {
	sa := &corev1.ServiceAccount{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ServiceAccount",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace.Name,
			Name:      HypershiftOperatorName,
		},
	}
	return sa
}

type HyperShiftOperatorClusterRole struct {
	EnableCVOManagementClusterMetricsAccess bool
	RHOBSMonitoring                         bool
	ManagedService                          string
	EnableAuditLogPersistence               bool
}

func (o HyperShiftOperatorClusterRole) Build() *rbacv1.ClusterRole {
	role := &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ClusterRole",
			APIVersion: rbacv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "hypershift-operator",
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"hypershift.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"certificates.hypershift.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"scheduling.hypershift.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"auditlogpersistence.hypershift.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"config.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"apiextensions.k8s.io"},
				Resources: []string{"customresourcedefinitions", "customresourcedefinitions/status"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"batch"},
				Resources: []string{"cronjobs", "jobs"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"coordination.k8s.io"},
				Resources: []string{
					"leases",
				},
				Verbs: []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"networking.k8s.io"},
				Resources: []string{"networkpolicies"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{
					"bootstrap.cluster.x-k8s.io",
					"controlplane.cluster.x-k8s.io",
					"infrastructure.cluster.x-k8s.io",
					"machines.cluster.x-k8s.io",
					"exp.infrastructure.cluster.x-k8s.io",
					"addons.cluster.x-k8s.io",
					"exp.cluster.x-k8s.io",
					"cluster.x-k8s.io",
					"monitoring.coreos.com",
					"monitoring.rhobs",
				},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"policy"},
				Resources: []string{"poddisruptionbudgets"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"operator.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"route.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"image.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"security.openshift.io"},
				Resources: []string{"securitycontextconstraints"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"rbac.authorization.k8s.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs: []string{
					"get",
					"list",
					"watch",
					"create",
					"update",
					"patch",
					"delete",
					"deletecollection",
				},
			},
			{
				APIGroups: []string{""},
				Resources: []string{
					"events",
					"configmaps",
					"configmaps/finalizers",
					"persistentvolumeclaims",
					"pods",
					"pods/log",
					"secrets",
					"nodes",
					"namespaces",
					"serviceaccounts",
					"services",
					"endpoints",
				},
				Verbs: []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{""},
				Resources: []string{
					"persistentvolumes",
				},
				Verbs: []string{
					"get",
				},
			},
			{
				APIGroups: []string{"apps"},
				Resources: []string{"deployments", "replicasets", "statefulsets"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"etcd.database.coreos.com"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"machine.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"monitoring.coreos.com", "monitoring.rhobs"},
				Resources: []string{"podmonitors"},
				Verbs:     []string{"get", "list", "watch", "create", "update"},
			},
			{
				APIGroups: []string{"capi-provider.agent-install.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"operator.openshift.io"},
				Resources: []string{"ingresscontrollers"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"kubevirt.io"},
				Resources: []string{"virtualmachineinstances", "virtualmachines", "virtualmachines/finalizers"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{ // This allows hypershift operator to grant VMIM creation to the capi-provider.
				APIGroups: []string{"kubevirt.io"},
				Resources: []string{"virtualmachineinstancemigrations"},
				Verbs:     []string{"create"},
			},
			{
				APIGroups: []string{cdicore.GroupName},
				Resources: []string{"datavolumes"},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"ipam.cluster.x-k8s.io"},
				Resources: []string{"ipaddressclaims", "ipaddressclaims/status"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"ipam.cluster.x-k8s.io"},
				Resources: []string{"ipaddresses", "ipaddresses/status"},
				Verbs:     []string{"create", "delete", "get", "list", "update", "watch"},
			},
			// This allows hypershift operator to grant RBAC permissions for ORC to the capi-provider.
			// We use a wildcard since ORC has a lot of resources.
			{
				APIGroups: []string{"openstack.k-orc.cloud"},
				Resources: []string{"*"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{ // This allows the kubevirt csi driver to hotplug volumes to KubeVirt VMs.
				APIGroups: []string{"subresources.kubevirt.io"},
				Resources: []string{
					"virtualmachineinstances/addvolume",
					"virtualmachineinstances/removevolume",
					"virtualmachines/addvolume",
					"virtualmachines/removevolume",
				},
				Verbs: []string{"update"},
			},
			{ // This allows the kubevirt csi driver to mirror guest PVCs to the mgmt/infra cluster
				APIGroups: []string{"cdi.kubevirt.io"},
				Resources: []string{"datavolumes"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{ // This allows hypershift operator to grant RBAC permissions for agents, clusterDeployments and agentClusterInstalls to the capi-provider-agent
				APIGroups: []string{"agent-install.openshift.io"},
				Resources: []string{"agents"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{ // This allows hypershift operator to grant RBAC permissions for kubevirt-csi to create/delete volumesnapshots.
				APIGroups: []string{"snapshot.storage.k8s.io"},
				Resources: []string{"volumesnapshots"},
				Verbs:     []string{"get", "create", "delete"},
			},
			{
				APIGroups: []string{"extensions.hive.openshift.io"},
				Resources: []string{"agentclusterinstalls"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"hive.openshift.io"},
				Resources: []string{"clusterdeployments"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"discovery.k8s.io"},
				Resources: []string{
					"endpointslices",
					"endpointslices/restricted",
				},
				Verbs: []string{rbacv1.VerbAll},
			},
			{
				APIGroups:     []string{"admissionregistration.k8s.io"},
				Resources:     []string{"validatingwebhookconfigurations"},
				Verbs:         []string{"delete"},
				ResourceNames: []string{hyperv1.GroupVersion.Group},
			},
			{
				APIGroups: []string{"admissionregistration.k8s.io"},
				Resources: []string{"mutatingwebhookconfigurations", "validatingwebhookconfigurations"},
				Verbs:     []string{"get", "list", "watch", "update"},
			},
			{
				APIGroups: []string{"certificates.k8s.io"},
				Resources: []string{"certificatesigningrequests"},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"certificates.k8s.io"},
				Resources: []string{"certificatesigningrequests/status"},
				Verbs:     []string{"patch"},
			},
			{
				APIGroups: []string{"certificates.k8s.io"},
				Resources: []string{"certificatesigningrequests/approval"},
				Verbs:     []string{"update"},
			},
			{
				APIGroups: []string{"certificates.k8s.io"},
				Resources: []string{"signers"},
				Verbs:     []string{"approve"},
				// we can't specify a signer domain with ResourceNames (or even *): https://github.com/kubernetes/kubernetes/issues/122154
			},
			{
				APIGroups: []string{"certificates.k8s.io"},
				Resources: []string{"signers"},
				Verbs:     []string{"sign"},
				// we can't specify a signer domain with ResourceNames (or even *): https://github.com/kubernetes/kubernetes/issues/122154
			},
			{
				APIGroups: []string{"autoscaling.k8s.io"},
				Resources: []string{"verticalpodautoscalers"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			{
				APIGroups: []string{"admissionregistration.k8s.io"},
				Resources: []string{"validatingadmissionpolicies", "validatingadmissionpolicybindings"},
				Verbs:     []string{rbacv1.VerbAll},
			},
			// This allows hypershift operator to grant RBAC permissions for DNSEndpoints to the control-plane-operator.
			{
				APIGroups: []string{"externaldns.k8s.io"},
				Resources: []string{"dnsendpoints"},
				Verbs:     []string{"create", "get", "update", "delete"},
			},
			// This allows hypershift operator to grant the control-plane-operator the virtual
			// permission that the Cluster Observability Operator requires, in addition to native RBAC,
			// to create, update and delete monitoring.rhobs ServiceMonitors.
			{
				APIGroups: []string{"authorization.observability.openshift.io"},
				Resources: []string{"servicemonitors"},
				Verbs:     []string{"create", "update", "delete"},
			},
		},
	}
	if o.EnableCVOManagementClusterMetricsAccess || o.RHOBSMonitoring {
		role.Rules = append(role.Rules,
			rbacv1.PolicyRule{
				APIGroups: []string{"metrics.k8s.io"},
				Resources: []string{"pods"},
				Verbs:     []string{"get"},
			})
	}

	if o.ManagedService == hyperv1.AroHCP {
		role.Rules = append(role.Rules,
			rbacv1.PolicyRule{
				APIGroups: []string{"secrets-store.csi.x-k8s.io"},
				Resources: []string{"secretproviderclasses"},
				Verbs: []string{
					"get",
					"list",
					"create",
					"update",
					"watch",
				},
			})
	}

	// Add audit log persistence RBAC if enabled
	if o.EnableAuditLogPersistence {
		role.Rules = append(
			role.Rules,
			rbacv1.PolicyRule{
				APIGroups: []string{""},
				Resources: []string{"persistentvolumeclaims"},
				Verbs:     []string{"create", "update", "get", "list", "watch"},
			},
			rbacv1.PolicyRule{
				APIGroups: []string{""},
				Resources: []string{"pods"},
				Verbs:     []string{"get", "list", "watch", "update"},
			},
			rbacv1.PolicyRule{
				APIGroups: []string{"apps"},
				Resources: []string{"replicasets"},
				Verbs:     []string{"get", "list", "watch"},
			},
			rbacv1.PolicyRule{
				APIGroups: []string{""},
				Resources: []string{"configmaps"},
				Verbs:     []string{"get", "list", "watch"},
			},
			rbacv1.PolicyRule{
				APIGroups: []string{"snapshot.storage.k8s.io"},
				Resources: []string{"volumesnapshots"},
				Verbs:     []string{"get", "list", "watch", "create", "delete"},
			},
		)
	}

	return role
}

type HyperShiftOperatorClusterRoleBinding struct {
	ClusterRole    *rbacv1.ClusterRole
	ServiceAccount *corev1.ServiceAccount
}

func (o HyperShiftOperatorClusterRoleBinding) Build() *rbacv1.ClusterRoleBinding {
	binding := &rbacv1.ClusterRoleBinding{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ClusterRoleBinding",
			APIVersion: rbacv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "hypershift-operator",
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     o.ClusterRole.Name,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      o.ServiceAccount.Name,
				Namespace: o.ServiceAccount.Namespace,
			},
		},
	}
	return binding
}

type HyperShiftOperatorRole struct {
	Namespace *corev1.Namespace
}

func (o HyperShiftOperatorRole) Build() *rbacv1.Role {
	role := &rbacv1.Role{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Role",
			APIVersion: rbacv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace.Name,
			Name:      "hypershift-operator",
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"coordination.k8s.io"},
				Resources: []string{
					"leases",
				},
				Verbs: []string{rbacv1.VerbAll},
			},
		},
	}
	return role
}

type HyperShiftOperatorRoleBinding struct {
	Role           *rbacv1.Role
	ServiceAccount *corev1.ServiceAccount
}

func (o HyperShiftOperatorRoleBinding) Build() *rbacv1.RoleBinding {
	binding := &rbacv1.RoleBinding{
		TypeMeta: metav1.TypeMeta{
			Kind:       "RoleBinding",
			APIVersion: rbacv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.ServiceAccount.Namespace,
			Name:      "hypershift-operator",
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "Role",
			Name:     o.Role.Name,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      o.ServiceAccount.Name,
				Namespace: o.ServiceAccount.Namespace,
			},
		},
	}
	return binding
}

func HyperShiftControlPlanePriorityClass() *schedulingv1.PriorityClass {
	return &schedulingv1.PriorityClass{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PriorityClass",
			APIVersion: schedulingv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: DefaultPriorityClass,
		},
		Value:            100000000,
		GlobalDefault:    false,
		Description:      "This priority class should be used for hypershift control plane pods not critical to serving the API.",
		PreemptionPolicy: ptr.To(corev1.PreemptNever),
	}
}

func HyperShiftAPICriticalPriorityClass() *schedulingv1.PriorityClass {
	return &schedulingv1.PriorityClass{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PriorityClass",
			APIVersion: schedulingv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: APICriticalPriorityClass,
		},
		Value:            100001000,
		GlobalDefault:    false,
		Description:      "This priority class should be used for hypershift control plane pods critical to serving the API.",
		PreemptionPolicy: ptr.To(corev1.PreemptNever),
	}
}

func HyperShiftEtcdPriorityClass() *schedulingv1.PriorityClass {
	return &schedulingv1.PriorityClass{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PriorityClass",
			APIVersion: schedulingv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: EtcdPriorityClass,
		},
		Value:            100002000,
		GlobalDefault:    false,
		Description:      "This priority class should be used for hypershift etcd pods.",
		PreemptionPolicy: ptr.To(corev1.PreemptNever),
	}
}

func HypershiftOperatorPriorityClass() *schedulingv1.PriorityClass {
	return &schedulingv1.PriorityClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: HypershiftOperatorPriortyClass,
		},
		Value:         100003000,
		GlobalDefault: false,
		Description:   "This priority class is used for hypershift operator pods",
	}
}

type HyperShiftPrometheusRole struct {
	Namespace *corev1.Namespace
}

func (o HyperShiftPrometheusRole) Build() *rbacv1.Role {
	role := &rbacv1.Role{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Role",
			APIVersion: rbacv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace.Name,
			Name:      "prometheus",
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{""},
				Resources: []string{
					"services",
					"endpoints",
					"pods",
				},
				Verbs: []string{"get", "list", "watch"},
			},
		},
	}
	return role
}

type HyperShiftOperatorPrometheusRoleBinding struct {
	Namespace                  *corev1.Namespace
	Role                       *rbacv1.Role
	EnableOCPClusterMonitoring bool
}

func (o HyperShiftOperatorPrometheusRoleBinding) Build() *rbacv1.RoleBinding {
	subject := rbacv1.Subject{
		Kind:      "ServiceAccount",
		Name:      "prometheus-user-workload",
		Namespace: "openshift-user-workload-monitoring",
	}
	if o.EnableOCPClusterMonitoring {
		subject.Name = "prometheus-k8s"
		subject.Namespace = "openshift-monitoring"
	}
	binding := &rbacv1.RoleBinding{
		TypeMeta: metav1.TypeMeta{
			Kind:       "RoleBinding",
			APIVersion: rbacv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace.Name,
			Name:      "prometheus",
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "Role",
			Name:     o.Role.Name,
		},
		Subjects: []rbacv1.Subject{subject},
	}
	return binding
}

type HyperShiftServiceMonitor struct {
	Namespace *corev1.Namespace
}

func (o HyperShiftServiceMonitor) Build() *prometheusoperatorv1.ServiceMonitor {
	return &prometheusoperatorv1.ServiceMonitor{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ServiceMonitor",
			APIVersion: prometheusoperatorv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace.Name,
			Name:      HypershiftOperatorName,
		},
		Spec: prometheusoperatorv1.ServiceMonitorSpec{
			JobLabel: "component",
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"name": HypershiftOperatorName,
				},
			},
			Endpoints: []prometheusoperatorv1.Endpoint{
				{
					Interval: "30s",
					Port:     "metrics",
				},
			},
		},
	}
}

type HypershiftRecordingRule struct {
	Namespace *corev1.Namespace
}

func (r HypershiftRecordingRule) Build() *prometheusoperatorv1.PrometheusRule {
	rule := &prometheusoperatorv1.PrometheusRule{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PrometheusRule",
			APIVersion: prometheusoperatorv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: r.Namespace.Name,
			Name:      "metrics",
		},
	}

	rule.Spec = prometheusRuleSpec()
	return rule
}

type HypershiftAlertingRule struct {
	Namespace *corev1.Namespace
}

func (r HypershiftAlertingRule) Build() *prometheusoperatorv1.PrometheusRule {
	rule := &prometheusoperatorv1.PrometheusRule{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PrometheusRule",
			APIVersion: prometheusoperatorv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: r.Namespace.Name,
			Name:      "alerts",
		},
	}

	rule.Spec = prometheusRuleSpec()
	return rule
}

type HyperShiftClientClusterRole struct{}

func (o HyperShiftClientClusterRole) Build() *rbacv1.ClusterRole {
	role := &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ClusterRole",
			APIVersion: rbacv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "hypershift-client",
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"hypershift.openshift.io"},
				Resources: []string{"hostedclusters", "nodepools"},
				Verbs:     []string{rbacv1.VerbAll},
			},
		},
	}
	return role
}

type HyperShiftClientServiceAccount struct {
	Namespace *corev1.Namespace
}

func (o HyperShiftClientServiceAccount) Build() *corev1.ServiceAccount {
	sa := &corev1.ServiceAccount{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ServiceAccount",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace.Name,
			Name:      "hypershift-client",
		},
	}
	return sa
}

type HyperShiftClientClusterRoleBinding struct {
	ClusterRole    *rbacv1.ClusterRole
	ServiceAccount *corev1.ServiceAccount
	GroupName      string
}

func (o HyperShiftClientClusterRoleBinding) Build() *rbacv1.ClusterRoleBinding {
	binding := &rbacv1.ClusterRoleBinding{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ClusterRoleBinding",
			APIVersion: rbacv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "hypershift-client",
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     o.ClusterRole.Name,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      o.ServiceAccount.Name,
				Namespace: o.ServiceAccount.Namespace,
			},
			{
				Kind:     "Group",
				APIGroup: "rbac.authorization.k8s.io",
				Name:     o.GroupName,
			},
		},
	}
	return binding
}

type HyperShiftReaderClusterRole struct{}

func (o HyperShiftReaderClusterRole) Build() *rbacv1.ClusterRole {
	role := &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ClusterRole",
			APIVersion: rbacv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "hypershift-readers",
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"hypershift.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"config.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"apiextensions.k8s.io"},
				Resources: []string{"customresourcedefinitions"},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"networking.k8s.io"},
				Resources: []string{"networkpolicies"},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{
					"bootstrap.cluster.x-k8s.io",
					"controlplane.cluster.x-k8s.io",
					"infrastructure.cluster.x-k8s.io",
					"machines.cluster.x-k8s.io",
					"exp.infrastructure.cluster.x-k8s.io",
					"addons.cluster.x-k8s.io",
					"exp.cluster.x-k8s.io",
					"cluster.x-k8s.io",
				},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"operator.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"route.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"security.openshift.io"},
				Resources: []string{"securitycontextconstraints"},
				Verbs:     []string{"get", "list", "watch", "use"},
			},
			{
				APIGroups: []string{"rbac.authorization.k8s.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{""},
				Resources: []string{
					"events",
					"configmaps",
					"pods",
					"pods/log",
					"nodes",
					"namespaces",
					"serviceaccounts",
					"services",
				},
				Verbs: []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"apps"},
				Resources: []string{"deployments"},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"etcd.database.coreos.com"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"machine.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"monitoring.coreos.com", "monitoring.rhobs"},
				Resources: []string{"podmonitors"},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"capi-provider.agent-install.openshift.io"},
				Resources: []string{rbacv1.ResourceAll},
				Verbs:     []string{"get", "list", "watch"},
			},
		},
	}
	return role
}

type HyperShiftReaderClusterRoleBinding struct {
	ClusterRole *rbacv1.ClusterRole
	GroupName   string
}

func (o HyperShiftReaderClusterRoleBinding) Build() *rbacv1.ClusterRoleBinding {
	binding := &rbacv1.ClusterRoleBinding{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ClusterRoleBinding",
			APIVersion: rbacv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "hypershift-readers",
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "ClusterRole",
			Name:     o.ClusterRole.Name,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:     "Group",
				APIGroup: "rbac.authorization.k8s.io",
				Name:     o.GroupName,
			},
		},
	}
	return binding
}

type HyperShiftMutatingWebhookConfiguration struct {
	Namespace                 *corev1.Namespace
	EnableAuditLogPersistence bool
}

const (
	controlPlaneNamespaceLabel = "hypershift.openshift.io/hosted-control-plane"
)

func (o HyperShiftMutatingWebhookConfiguration) Build() *admissionregistrationv1.MutatingWebhookConfiguration {
	scope := admissionregistrationv1.NamespacedScope
	hcPath := "/mutate-hypershift-openshift-io-v1beta1-hostedcluster"
	npPath := "/mutate-hypershift-openshift-io-v1beta1-nodepool"
	sideEffects := admissionregistrationv1.SideEffectClassNone
	timeout := int32(15)
	mutatingWebhookConfiguration := &admissionregistrationv1.MutatingWebhookConfiguration{
		TypeMeta: metav1.TypeMeta{
			Kind:       "MutatingWebhookConfiguration",
			APIVersion: admissionregistrationv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace.Name,
			Name:      hyperv1.GroupVersion.Group,
		},
		Webhooks: []admissionregistrationv1.MutatingWebhook{
			{
				Name: "hostedclusters.hypershift.openshift.io",
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{
							admissionregistrationv1.Create,
						},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{"hypershift.openshift.io"},
							APIVersions: []string{"v1beta1"},
							Resources:   []string{"hostedclusters"},
							Scope:       &scope,
						},
					},
				},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					CABundle: nil,
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: "hypershift",
						Name:      "operator",
						Path:      &hcPath,
					},
				},
				SideEffects:             &sideEffects,
				AdmissionReviewVersions: []string{"v1"},
				TimeoutSeconds:          &timeout,
			},
			{
				Name: "nodepools.hypershift.openshift.io",
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{
							admissionregistrationv1.Create,
						},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{"hypershift.openshift.io"},
							APIVersions: []string{"v1beta1"},
							Resources:   []string{"nodepools"},
							Scope:       &scope,
						},
					},
				},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					CABundle: nil,
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: "hypershift",
						Name:      "operator",
						Path:      &npPath,
					},
				},
				SideEffects:             &sideEffects,
				AdmissionReviewVersions: []string{"v1"},
				TimeoutSeconds:          &timeout,
			},
		},
	}

	// Add audit log persistence webhooks if enabled
	if o.EnableAuditLogPersistence {
		podPath := "/mutate-kas-audit-logs"
		configMapPath := "/mutate-kas-audit-log-config"
		namespaceSelector := metav1.LabelSelector{
			MatchLabels: map[string]string{
				controlPlaneNamespaceLabel: "true",
			},
		}

		mutatingWebhookConfiguration.Webhooks = append(
			mutatingWebhookConfiguration.Webhooks,
			admissionregistrationv1.MutatingWebhook{
				Name: "pods.auditlogpersistence.hypershift.openshift.io",
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{
							admissionregistrationv1.Create,
						},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"pods"},
							Scope:       &scope,
						},
					},
				},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					CABundle: nil,
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: "hypershift",
						Name:      "operator",
						Path:      &podPath,
					},
				},
				SideEffects:             &sideEffects,
				AdmissionReviewVersions: []string{"v1"},
				TimeoutSeconds:          &timeout,
				NamespaceSelector:       &namespaceSelector,
				FailurePolicy:           ptr.To(admissionregistrationv1.Ignore),
			},
			admissionregistrationv1.MutatingWebhook{
				Name: "configmaps.auditlogpersistence.hypershift.openshift.io",
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{
							admissionregistrationv1.Create,
							admissionregistrationv1.Update,
						},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"configmaps"},
							Scope:       &scope,
						},
					},
				},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					CABundle: nil,
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: "hypershift",
						Name:      "operator",
						Path:      &configMapPath,
					},
				},
				SideEffects:             &sideEffects,
				AdmissionReviewVersions: []string{"v1"},
				TimeoutSeconds:          &timeout,
				NamespaceSelector:       &namespaceSelector,
				FailurePolicy:           ptr.To(admissionregistrationv1.Ignore),
			},
		)
	}

	return mutatingWebhookConfiguration
}

type HyperShiftValidatingWebhookConfiguration struct {
	Namespace string
}

func (o HyperShiftValidatingWebhookConfiguration) Build() *admissionregistrationv1.ValidatingWebhookConfiguration {
	scope := admissionregistrationv1.NamespacedScope
	hcPath := "/validate-hypershift-openshift-io-v1beta1-hostedcluster"
	npPath := "/validate-hypershift-openshift-io-v1beta1-nodepool"
	sideEffects := admissionregistrationv1.SideEffectClassNone
	timeout := int32(15)

	return &admissionregistrationv1.ValidatingWebhookConfiguration{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ValidatingWebhookConfiguration",
			APIVersion: admissionregistrationv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace,
			Name:      hyperv1.GroupVersion.Group,
		},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{
			{
				Name: "hostedclusters.hypershift.openshift.io",
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{
							admissionregistrationv1.Create,
							admissionregistrationv1.Update,
						},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{"hypershift.openshift.io"},
							APIVersions: []string{"v1beta1"},
							Resources:   []string{"hostedclusters"},
							Scope:       &scope,
						},
					},
				},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					CABundle: nil,
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: "hypershift",
						Name:      "operator",
						Path:      &hcPath,
					},
				},
				SideEffects:             &sideEffects,
				AdmissionReviewVersions: []string{"v1"},
				TimeoutSeconds:          &timeout,
				FailurePolicy:           ptr.To(admissionregistrationv1.Fail),
			},
			{
				Name: "nodepools.hypershift.openshift.io",
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{
							admissionregistrationv1.Create,
							admissionregistrationv1.Update,
						},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{"hypershift.openshift.io"},
							APIVersions: []string{"v1beta1"},
							Resources:   []string{"nodepools"},
							Scope:       &scope,
						},
					},
				},
				ClientConfig: admissionregistrationv1.WebhookClientConfig{
					CABundle: nil,
					Service: &admissionregistrationv1.ServiceReference{
						Namespace: "hypershift",
						Name:      "operator",
						Path:      &npPath,
					},
				},
				SideEffects:             &sideEffects,
				AdmissionReviewVersions: []string{"v1"},
				TimeoutSeconds:          &timeout,
				FailurePolicy:           ptr.To(admissionregistrationv1.Fail),
			},
		},
	}
}

type HyperShiftPullSecret struct {
	Namespace       string
	PullSecretBytes []byte
}

func (o HyperShiftPullSecret) Build() *corev1.Secret {
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace,
			Name:      PullSecretName,
			Labels:    map[string]string{cmdutil.DeleteWithClusterLabelName: "true"},
		},
		Data: map[string][]byte{
			".dockerconfigjson": o.PullSecretBytes,
		},
		Type: corev1.SecretTypeDockerConfigJson,
	}
}

// HyperShiftExtensionAPIServerAuthenticationReaderRoleBinding creates a RoleBinding in the
// kube-system namespace that grants service accounts read access to the
// extension-apiserver-authentication-reader Role.
//
// This RoleBinding provides access to the client CA bundle used to verify client certificates
// for authentication. HyperShift components that serve metrics endpoints need this information
// to properly authenticate requests.
//
// The subject is system:serviceaccounts because HyperShift instantiates multiple metrics-serving
// operators dynamically across many namespaces as hosted clusters are created. This is safe because
// the Role only grants read access to authentication configuration metadata, not write permissions.
// OpenShift clusters include this RoleBinding out of the box via cluster-kube-apiserver-operator.
type HyperShiftExtensionAPIServerAuthenticationReaderRoleBinding struct{}

func (o HyperShiftExtensionAPIServerAuthenticationReaderRoleBinding) Build() *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		TypeMeta: metav1.TypeMeta{
			Kind:       "RoleBinding",
			APIVersion: rbacv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hypershift:extension-apiserver-authentication-reader",
			Namespace: metav1.NamespaceSystem,
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "Role",
			Name:     "extension-apiserver-authentication-reader",
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:     "Group",
				APIGroup: rbacv1.GroupName,
				Name:     "system:serviceaccounts",
			},
		},
	}
}

//go:embed recordingrules/*
var recordingRules embed.FS

// prometheusRuleSpec is meant to return all prometheus rule groups in a PrometheusRuleSpec.
// At the moment we have only one.
func prometheusRuleSpec() prometheusoperatorv1.PrometheusRuleSpec {
	var spec prometheusoperatorv1.PrometheusRuleSpec
	err := fs.WalkDir(recordingRules, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			panic(err)
		}
		if filepath.Ext(path) != ".yaml" {
			return nil
		}
		spec = getPrometheusRuleSpec(recordingRules, path)
		return nil
	})
	if err != nil {
		panic(err)
	}

	return spec
}

// getPrometheusRuleSpec unmarshals a prometheusoperatorv1.PrometheusRuleSpec from file.
func getPrometheusRuleSpec(files embed.FS, file string) prometheusoperatorv1.PrometheusRuleSpec {
	var prometheusRuleSpec prometheusoperatorv1.PrometheusRuleSpec
	if err := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(getContents(files, file)), 100).Decode(&prometheusRuleSpec); err != nil {
		panic(err)
	}

	return prometheusRuleSpec
}

func getContents(fs embed.FS, file string) []byte {
	f, err := fs.Open(file)
	if err != nil {
		panic(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			panic(err)
		}
	}()
	b, err := io.ReadAll(f)
	if err != nil {
		panic(err)
	}
	return b
}
