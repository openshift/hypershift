package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/api/util/ipnet"
	"github.com/openshift/hypershift/cmd/log"
	"github.com/openshift/hypershift/cmd/util"
	hyperapi "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/globalconfig"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/infraid"
	"github.com/openshift/hypershift/support/releaseinfo/registryclient"
	"github.com/openshift/hypershift/support/supportedversion"
	hyperutil "github.com/openshift/hypershift/support/util"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	kubeclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/go-logr/logr"
	"github.com/spf13/pflag"
)

// ClientProvider is an alias for the management-cluster dependencies used by
// cluster create commands.
type ClientProvider = util.ClientProvider

// ResolveClientProvider returns the injected provider or the production
// provider when no dependency was supplied.
func ResolveClientProvider(clientProviders ...*ClientProvider) *ClientProvider {
	return util.ResolveClientProvider(clientProviders...)
}

type cachedClientProvider struct {
	provider      *ClientProvider
	kubeconfig    string
	client        crclient.Client
	clientErr     error
	kubeClient    kubeclient.Interface
	kubeClientErr error
}

func newCachedClientProvider(provider *ClientProvider, kubeconfig string) *ClientProvider {
	cached := &cachedClientProvider{provider: provider, kubeconfig: kubeconfig}
	result := &ClientProvider{}
	if provider != nil {
		*result = *provider
	}
	result.ControllerRuntimeClient = cached.controllerRuntimeClient
	result.KubernetesClientSet = cached.kubernetesClientSet
	return result
}

func (p *cachedClientProvider) controllerRuntimeClient(_ string) (crclient.Client, error) {
	if p.client != nil || p.clientErr != nil {
		return p.client, p.clientErr
	}
	if p.provider == nil || p.provider.ControllerRuntimeClient == nil {
		p.clientErr = errors.New("controller-runtime client provider is not configured")
		return nil, p.clientErr
	}
	p.client, p.clientErr = p.provider.ControllerRuntimeClientFor(p.kubeconfig)
	return p.client, p.clientErr
}

func (p *cachedClientProvider) kubernetesClientSet(_ string) (kubeclient.Interface, error) {
	if p.kubeClient != nil || p.kubeClientErr != nil {
		return p.kubeClient, p.kubeClientErr
	}
	if p.provider == nil || p.provider.KubernetesClientSet == nil {
		p.kubeClientErr = errors.New("typed Kubernetes client provider is not configured")
		return nil, p.kubeClientErr
	}
	p.kubeClient, p.kubeClientErr = p.provider.KubernetesClientSetFor(p.kubeconfig)
	return p.kubeClient, p.kubeClientErr
}

func DefaultOptions() *RawCreateOptions {
	return &RawCreateOptions{
		Namespace:                        "clusters",
		ControlPlaneAvailabilityPolicy:   string(hyperv1.SingleReplica),
		InfrastructureAvailabilityPolicy: string(hyperv1.SingleReplica),
		ServiceCIDR:                      []string{globalconfig.DefaultIPv4ServiceCIDR},
		ClusterCIDR:                      []string{globalconfig.DefaultIPv4ClusterCIDR},
		MachineCIDR:                      []string{},
		Log:                              log.Log,
		Arch:                             "amd64",
		OLMCatalogPlacement:              hyperv1.ManagementOLMCatalogPlacement,
		NetworkType:                      string(hyperv1.OVNKubernetes),
		FeatureSet:                       string(configv1.Default),
		EnableClusterCapabilities:        []string{},
		DisableClusterCapabilities:       []string{},
	}
}

// BindOptions binds options that should always be exposed to users in all CLIs
func BindOptions(opts *RawCreateOptions, flags *pflag.FlagSet) {
	bindCoreOptions(opts, flags)
}

func bindCoreOptions(opts *RawCreateOptions, flags *pflag.FlagSet) {
	flags.StringVar(&opts.Kubeconfig, "kubeconfig", opts.Kubeconfig, util.KubeconfigFlagHelp)
	flags.StringVar(&opts.Namespace, "namespace", opts.Namespace, "A namespace to contain the generated resources")
	flags.StringVar(&opts.Name, "name", opts.Name, "A name for the cluster")
	flags.StringVar(&opts.BaseDomain, "base-domain", opts.BaseDomain, "The ingress base domain for the cluster. If omitted for an HCP KubeVirt cluster, this defaults to the management cluster's apps domain.")
	flags.StringVar(&opts.BaseDomainPrefix, "base-domain-prefix", opts.BaseDomainPrefix, "The ingress base domain prefix for the cluster, defaults to cluster name. Use 'none' for an empty prefix")
	flags.StringVar(&opts.ExternalDNSDomain, "external-dns-domain", opts.ExternalDNSDomain, "Sets hostname to opinionated values in the specified domain for services with publishing type LoadBalancer or Route.")
	flags.StringVar(&opts.NetworkType, "network-type", opts.NetworkType, "Enum specifying the cluster SDN provider. Supports either Calico, OVNKubernetes, OpenShiftSDN or Other.")
	flags.StringVar(&opts.ReleaseImage, "release-image", opts.ReleaseImage, "The OCP release image for the cluster")
	flags.StringVar(&opts.PullSecretFile, "pull-secret", opts.PullSecretFile, "File path to a pull secret.")
	flags.StringVar(&opts.ControlPlaneAvailabilityPolicy, "control-plane-availability-policy", opts.ControlPlaneAvailabilityPolicy, "Availability policy for hosted cluster components. Supported options: SingleReplica, HighlyAvailable")
	flags.BoolVar(&opts.Render, "render", opts.Render, "Render output as YAML to stdout instead of applying. Note: secrets are not rendered by default, additionally use the --render-sensitive flag to render secrets")
	flags.StringVar(&opts.RenderInto, "render-into", opts.RenderInto, "Render output as YAML into this file instead of applying. If unset, YAML will be output to stdout.")
	flags.BoolVar(&opts.RenderSensitive, "render-sensitive", opts.RenderSensitive, "When used along --render it enables rendering of secrets in the output")
	flags.StringVar(&opts.SSHKeyFile, "ssh-key", opts.SSHKeyFile, "Path to an SSH key file")
	flags.StringVar(&opts.AdditionalTrustBundle, "additional-trust-bundle", opts.AdditionalTrustBundle, "Path to a file with user CA bundle")
	flags.StringVar(&opts.ImageContentSources, "image-content-sources", opts.ImageContentSources, "Path to a file with image content sources")
	flags.Int32Var(&opts.NodePoolReplicas, "node-pool-replicas", opts.NodePoolReplicas, "If 0 or greater, creates a nodepool with that many replicas; else if less than 0, does not create a nodepool.")
	flags.DurationVar(&opts.NodeDrainTimeout, "node-drain-timeout", opts.NodeDrainTimeout, "The NodeDrainTimeout on any created NodePools")
	flags.DurationVar(&opts.NodeVolumeDetachTimeout, "node-volume-detach-timeout", opts.NodeVolumeDetachTimeout, "The NodeVolumeDetachTimeout on any created NodePools")
	flags.StringArrayVar(&opts.Annotations, "annotations", opts.Annotations, "Annotations to apply to the hostedcluster (key=value). Can be specified multiple times.")
	flags.StringArrayVar(&opts.Labels, "labels", opts.Labels, "Labels to apply to the hostedcluster (key=value). Can be specified multiple times.")
	flags.BoolVar(&opts.FIPS, "fips", opts.FIPS, "Enables FIPS mode for nodes in the cluster")
	flags.BoolVar(&opts.AutoRepair, "auto-repair", opts.AutoRepair, "Enables machine autorepair with machine health checks")
	flags.StringVar(&opts.InfrastructureAvailabilityPolicy, "infra-availability-policy", opts.InfrastructureAvailabilityPolicy, "Availability policy for infrastructure services in guest cluster. Supported options: SingleReplica, HighlyAvailable")
	flags.BoolVar(&opts.GenerateSSH, "generate-ssh", opts.GenerateSSH, "If true, generate SSH keys")
	flags.StringVar(&opts.EtcdStorageClass, "etcd-storage-class", opts.EtcdStorageClass, "The persistent volume storage class for etcd data volumes")
	flags.StringVar(&opts.EtcdStorageSize, "etcd-storage-size", opts.EtcdStorageSize, "The storage size for etcd data volume. Example: 8Gi")
	flags.StringArrayVar(&opts.EtcdShards, "etcd-shard", opts.EtcdShards, etcdShardFlagHelp)
	flags.StringVar(&opts.InfraID, "infra-id", opts.InfraID, "Infrastructure ID to use for hosted cluster resources.")
	flags.StringArrayVar(&opts.ServiceCIDR, "service-cidr", opts.ServiceCIDR, "The CIDR of the service network. Can be specified multiple times.")
	flags.StringArrayVar(&opts.ClusterCIDR, "cluster-cidr", opts.ClusterCIDR, "The CIDR of the cluster network. Can be specified multiple times.")
	flags.StringArrayVar(&opts.MachineCIDR, "machine-cidr", opts.MachineCIDR, "The CIDR of the machine network. Can be specified multiple times.")
	flags.BoolVar(&opts.DefaultDual, "default-dual", opts.DefaultDual, "Defines the Service and Cluster CIDRs as dual-stack default values. Cannot be defined with service-cidr or cluster-cidr flag.")
	flags.StringToStringVar(&opts.NodeSelector, "node-selector", opts.NodeSelector, "A comma separated list of key=value to use as node selector for the Hosted Control Plane pods to stick to. E.g. role=cp,disk=fast")
	flags.StringToStringVar(&opts.PodsLabels, "pods-labels", opts.PodsLabels, "A comma separated list of key=value to use as labels for the Hosted Control Plane pods")
	flags.StringArrayVar(&opts.Tolerations, "toleration", opts.Tolerations, "A comma separated list of options for a toleration that will be applied to the hcp pods. Valid options are, key, value, operator, effect, tolerationSeconds. E.g. key=node-role.kubernetes.io/master,operator=Exists,effect=NoSchedule. Can be specified multiple times to add multiple tolerations")
	flags.BoolVar(&opts.Wait, "wait", opts.Wait, "If the create command should block until the cluster is up. Requires at least one node.")
	flags.DurationVar(&opts.Timeout, "timeout", opts.Timeout, "If the --wait flag is set, set the optional timeout to limit the waiting duration. The format is duration; e.g. 30s or 1h30m45s; 0 means no timeout; default = 0")
	flags.Var(&opts.NodeUpgradeType, "node-upgrade-type", "The NodePool upgrade strategy for how nodes should behave when upgraded. Supported options: Replace, InPlace")
	flags.Var(&opts.OLMCatalogPlacement, "olm-catalog-placement", "The OLM Catalog Placement for the HostedCluster. Supported options: Management, Guest")
	flags.BoolVar(&opts.OLMDisableDefaultSources, "olm-disable-default-sources", opts.OLMDisableDefaultSources, "Disables the OLM default catalog sources for the HostedCluster.")
	flags.StringVar(&opts.Arch, "arch", opts.Arch, "The default processor architecture for the NodePool (e.g. arm64, amd64)")
	flags.StringVar(&opts.PausedUntil, "pausedUntil", opts.PausedUntil, "If a date is provided in RFC3339 format, HostedCluster creation is paused until that date. If the boolean true is provided, HostedCluster creation is paused until the field is removed.")
	flags.StringVar(&opts.ReleaseStream, "release-stream", opts.ReleaseStream, "The OCP release stream for the cluster (e.g. 4-stable-multi), this flag is ignored if release-image is set")
	flags.StringVar(&opts.FeatureSet, "feature-set", opts.FeatureSet, "The predefined feature set to use for the cluster (TechPreviewNoUpgrade or DevPreviewNoUpgrade)")
	flags.StringSliceVar(&opts.DisableClusterCapabilities, "disable-cluster-capabilities", nil, "Optional cluster capabilities to disable. The only currently supported values are ImageRegistry,openshift-samples,Insights,baremetal,Console,NodeTuning,Ingress.")
	flags.StringSliceVar(&opts.EnableClusterCapabilities, "enable-cluster-capabilities", nil, "Optional cluster capabilities to enable. The only currently supported values are ImageRegistry,openshift-samples,Insights,baremetal,Console,NodeTuning,Ingress.")
	flags.StringVar(&opts.KubeAPIServerDNSName, "kas-dns-name", opts.KubeAPIServerDNSName, "The custom DNS name for the kube-apiserver service. Make sure the DNS name is valid and addressable.")
	flags.StringArrayVar(&opts.KASServiceAnnotations, "kas-service-annotations", opts.KASServiceAnnotations, "Annotations to apply to the kube-apiserver LoadBalancer Service (key=value). Can be specified multiple times. Requires the APIServer service publishing strategy to be LoadBalancer and the management cluster HostedCluster CRD to include the DeterministicLBIP fields (install the HyperShift Operator with --tech-preview-no-upgrade).")
	flags.StringVar(&opts.KASLoadBalancerClass, "kas-load-balancer-class", opts.KASLoadBalancerClass, "loadBalancerClass to set on the kube-apiserver LoadBalancer Service. Requires the APIServer service publishing strategy to be LoadBalancer and the management cluster HostedCluster CRD to include the DeterministicLBIP fields (install the HyperShift Operator with --tech-preview-no-upgrade).")
	flags.BoolVar(&opts.DisableMultiNetwork, "disable-multi-network", opts.DisableMultiNetwork, "Disables the Multus CNI plugin and related components in the hosted cluster")
	flags.Int32Var(&opts.OVNKubernetesMTU, "ovn-kubernetes-mtu", opts.OVNKubernetesMTU, "The MTU to use for the OVN-Kubernetes tunnel interface. Must be 100 bytes smaller than the uplink MTU. Only valid when network-type is OVNKubernetes. When unset, the cluster-network-operator auto-detects the MTU.")
	flags.BoolVar(&opts.VersionCheck, "version-check", opts.VersionCheck, "Checks version of CLI and Hypershift operator and blocks create if mismatched")
	flags.BoolVar(&opts.AllocateNodeCIDRs, "allocate-node-cidrs", opts.AllocateNodeCIDRs, "When networkType=Other, it's recommended to set this field to 'true' when using Flannel as the CNI.")
}

// BindDeveloperOptions binds options that should only be exposed to developers in the `hypershift` CLI
func BindDeveloperOptions(opts *RawCreateOptions, flags *pflag.FlagSet) {
	bindCoreOptions(opts, flags)

	flags.StringVar(&opts.ControlPlaneOperatorImage, "control-plane-operator-image", opts.ControlPlaneOperatorImage, "Override the default image used to deploy the control plane operator")

	flags.StringVar(&opts.InfrastructureJSON, "infra-json", opts.InfrastructureJSON, "Path to file containing infrastructure information for the cluster. If not specified, infrastructure will be created")
}

type RawCreateOptions struct {
	AdditionalTrustBundle            string
	Annotations                      []string
	Labels                           []string
	AutoRepair                       bool
	ControlPlaneAvailabilityPolicy   string
	ControlPlaneOperatorImage        string
	EtcdStorageClass                 string
	EtcdStorageSize                  string
	EtcdShards                       []string
	FIPS                             bool
	GenerateSSH                      bool
	ImageContentSources              string
	InfrastructureAvailabilityPolicy string
	InfrastructureJSON               string
	InfraID                          string
	Kubeconfig                       string
	Name                             string
	Namespace                        string
	BaseDomain                       string
	BaseDomainPrefix                 string
	NetworkType                      string
	NodePoolReplicas                 int32
	NodeDrainTimeout                 time.Duration
	NodeVolumeDetachTimeout          time.Duration
	PullSecretFile                   string
	ReleaseImage                     string
	ReleaseStream                    string
	Render                           bool
	RenderInto                       string
	RenderSensitive                  bool
	SSHKeyFile                       string
	ServiceCIDR                      []string
	ClusterCIDR                      []string
	MachineCIDR                      []string
	DefaultDual                      bool
	ExternalDNSDomain                string
	Arch                             string
	NodeSelector                     map[string]string
	PodsLabels                       map[string]string
	Tolerations                      []string
	Wait                             bool
	Timeout                          time.Duration
	Log                              logr.Logger
	SkipAPIBudgetVerification        bool
	NodeUpgradeType                  hyperv1.UpgradeType
	PausedUntil                      string
	OLMCatalogPlacement              hyperv1.OLMCatalogPlacement
	OLMDisableDefaultSources         bool
	FeatureSet                       string
	EnableClusterCapabilities        []string
	DisableClusterCapabilities       []string
	KubeAPIServerDNSName             string
	KASServiceAnnotations            []string
	KASLoadBalancerClass             string
	DisableMultiNetwork              bool
	OVNKubernetesMTU                 int32
	VersionCheck                     bool
	RedactBaseDomain                 bool
	AllocateNodeCIDRs                bool

	// BeforeApply is called immediately before resources are applied to the
	// server, giving the user an opportunity to inspect or mutate the resources.
	// This is intended primarily for e2e testing and should be used with care.
	BeforeApply func(crclient.Object) `json:"-"`

	// These fields are reverse-completed by the aws CLI since we support a flag that projects
	// them back up here
	PublicKey, PrivateKey, PullSecret []byte
}

type resources struct {
	AdditionalTrustBundle *corev1.ConfigMap
	Namespace             *corev1.Namespace
	PullSecret            *corev1.Secret
	Resources             []crclient.Object
	SSHKey                *corev1.Secret
	Cluster               *hyperv1.HostedCluster
	NodePools             []*hyperv1.NodePool
}

func (r *resources) asObjects() []crclient.Object {
	var objects []crclient.Object

	if object := r.Namespace; object != nil {
		objects = append(objects, object)
	}
	if object := r.AdditionalTrustBundle; object != nil {
		objects = append(objects, object)
	}
	if object := r.PullSecret; object != nil {
		objects = append(objects, object)
	}
	if object := r.SSHKey; object != nil {
		objects = append(objects, object)
	}

	// there's no way to check that the objects in `r.Resources` are not nil, as we can have
	// a non-nil controllerruntime.Object interface vtable but a nil object that it points to
	objects = append(objects, r.Resources...)

	if object := r.Cluster; object != nil {
		objects = append(objects, object)
	}
	for _, object := range r.NodePools {
		if object != nil {
			objects = append(objects, object)
		}
	}
	return objects
}

func prototypeResources(ctx context.Context, opts *CreateOptions) (*resources, error) {
	prototype := &resources{}
	if err := resolveReleaseImage(ctx, opts); err != nil {
		return nil, err
	}

	annotations, err := parseKeyValuePairs(opts.Annotations, "annotation")
	if err != nil {
		return nil, err
	}
	labels, err := parseKeyValuePairs(opts.Labels, "label")
	if err != nil {
		return nil, err
	}
	if len(opts.ControlPlaneOperatorImage) > 0 {
		annotations[hyperv1.ControlPlaneOperatorImageAnnotation] = opts.ControlPlaneOperatorImage
	}

	pullSecret, err := resolvePullSecret(opts)
	if err != nil {
		return nil, err
	}

	prototype.Namespace = &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Namespace",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: opts.Namespace,
		},
	}

	prototype.PullSecret = &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: prototype.Namespace.Name,
			Name:      opts.Name + "-pull-secret",
			Labels:    map[string]string{util.DeleteWithClusterLabelName: "true"},
		},
		Data: map[string][]byte{
			".dockerconfigjson": pullSecret,
		},
	}

	prototype.Cluster = &hyperv1.HostedCluster{
		TypeMeta: metav1.TypeMeta{
			Kind:       "HostedCluster",
			APIVersion: hyperv1.GroupVersion.String(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   prototype.Namespace.Name,
			Name:        opts.Name,
			Annotations: annotations,
			Labels:      labels,
		},
		Spec: hyperv1.HostedClusterSpec{
			Release: hyperv1.Release{
				Image: opts.ReleaseImage,
			},
			Etcd: hyperv1.EtcdSpec{
				ManagementType: hyperv1.Managed,
				Managed: &hyperv1.ManagedEtcdSpec{
					Storage: hyperv1.ManagedEtcdStorageSpec{
						Type: hyperv1.PersistentVolumeEtcdStorage,
						PersistentVolume: &hyperv1.PersistentVolumeEtcdStorageSpec{
							Size: &hyperv1.DefaultPersistentVolumeEtcdStorageSize,
						},
					},
				},
			},
			Networking: hyperv1.ClusterNetworking{
				NetworkType: hyperv1.NetworkType(opts.NetworkType),
			},
			InfraID:    opts.InfraID,
			PullSecret: corev1.LocalObjectReference{Name: prototype.PullSecret.Name},
			FIPS:       opts.FIPS,
			DNS: hyperv1.DNSSpec{
				BaseDomain: opts.BaseDomain,
			},
			ControllerAvailabilityPolicy:     hyperv1.AvailabilityPolicy(opts.ControlPlaneAvailabilityPolicy),
			InfrastructureAvailabilityPolicy: hyperv1.AvailabilityPolicy(opts.InfrastructureAvailabilityPolicy),
			Configuration:                    &hyperv1.ClusterConfiguration{},
		},
	}

	applyClusterCapabilities(prototype.Cluster, opts)
	if err := applyEtcdConfig(prototype.Cluster, opts); err != nil {
		return nil, err
	}
	if err := applySSHKey(prototype, opts); err != nil {
		return nil, err
	}
	if err := applyPausedUntil(prototype.Cluster, opts); err != nil {
		return nil, err
	}
	applyOLMConfig(prototype.Cluster, opts)
	if err := applyNetworkConfig(prototype.Cluster, opts); err != nil {
		return nil, err
	}
	applySchedulingConfig(prototype.Cluster, opts)
	if err := applyTrustBundleAndImageSources(prototype, opts); err != nil {
		return nil, err
	}
	applyFeatureSet(prototype.Cluster, opts)

	if len(opts.KubeAPIServerDNSName) > 0 {
		if err := validation.IsDNS1123Subdomain(opts.KubeAPIServerDNSName); len(err) > 0 {
			return nil, fmt.Errorf("KubeAPIServerDNSName failed DNS validation: %s", strings.Join(err[:], " "))
		}
		prototype.Cluster.Spec.KubeAPIServerDNSName = opts.KubeAPIServerDNSName
	}

	return prototype, nil
}

func resolveReleaseImage(ctx context.Context, opts *CreateOptions) error {
	// allow client side defaulting when release image is empty but release stream is set.
	if len(opts.ReleaseImage) != 0 || len(opts.ReleaseStream) == 0 {
		return nil
	}
	client, err := opts.Client()
	if err != nil {
		return fmt.Errorf("failed to get client: %w", err)
	}
	defaultVersion, err := supportedversion.LookupDefaultOCPVersion(ctx, opts.ReleaseStream, client)
	if err != nil {
		return fmt.Errorf("release image is required when unable to lookup default OCP version: %w", err)
	}
	opts.ReleaseImage = defaultVersion.PullSpec
	return nil
}

func parseKeyValuePairs(items []string, kind string) (map[string]string, error) {
	result := map[string]string{}
	for _, s := range items {
		pair := strings.SplitN(s, "=", 2)
		if len(pair) != 2 {
			return nil, fmt.Errorf("invalid %s: %s", kind, s)
		}
		if pair[0] == "" {
			return nil, fmt.Errorf("invalid %s: key must not be empty in %q", kind, s)
		}
		result[pair[0]] = pair[1]
	}
	return result, nil
}

func resolvePullSecret(opts *CreateOptions) ([]byte, error) {
	// overrides if pullSecretFile is set
	if len(opts.PullSecretFile) > 0 {
		data, err := os.ReadFile(opts.PullSecretFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read pull secret file: %w", err)
		}
		return data, nil
	}
	return opts.PullSecret, nil
}

func applyClusterCapabilities(cluster *hyperv1.HostedCluster, opts *CreateOptions) {
	if len(opts.EnableClusterCapabilities) == 0 && len(opts.DisableClusterCapabilities) == 0 {
		return
	}
	if cluster.Spec.Capabilities == nil {
		cluster.Spec.Capabilities = &hyperv1.Capabilities{}
	}
	if len(opts.EnableClusterCapabilities) > 0 {
		caps := make([]hyperv1.OptionalCapability, len(opts.EnableClusterCapabilities))
		for i, c := range opts.EnableClusterCapabilities {
			caps[i] = hyperv1.OptionalCapability(c)
		}
		cluster.Spec.Capabilities.Enabled = caps
	}
	if len(opts.DisableClusterCapabilities) > 0 {
		caps := make([]hyperv1.OptionalCapability, len(opts.DisableClusterCapabilities))
		for i, c := range opts.DisableClusterCapabilities {
			caps[i] = hyperv1.OptionalCapability(c)
		}
		cluster.Spec.Capabilities.Disabled = caps
	}
}

func applyEtcdConfig(cluster *hyperv1.HostedCluster, opts *CreateOptions) error {
	if opts.EtcdStorageClass != "" {
		cluster.Spec.Etcd.Managed.Storage.PersistentVolume.StorageClassName = ptr.To(opts.EtcdStorageClass)
	}
	if opts.EtcdStorageSize != "" {
		etcdStorageSize, err := resource.ParseQuantity(opts.EtcdStorageSize)
		if err != nil {
			return fmt.Errorf("failed parse ectd storage size: %w", err)
		}
		cluster.Spec.Etcd.Managed.Storage.PersistentVolume.Size = &etcdStorageSize
	}
	shards, err := parseEtcdShards(opts.EtcdShards)
	if err != nil {
		return err
	}
	cluster.Spec.Etcd.Managed.Shards = shards
	return nil
}

func applySSHKey(prototype *resources, opts *CreateOptions) error {
	sshKey, sshPrivateKey := opts.PublicKey, opts.PrivateKey
	var err error
	// overrides secret if SSHKeyFile is set
	if len(opts.SSHKeyFile) > 0 {
		if opts.GenerateSSH {
			return fmt.Errorf("--generate-ssh and --ssh-key cannot be specified together")
		}
		sshKey, err = os.ReadFile(opts.SSHKeyFile)
		if err != nil {
			return fmt.Errorf("failed to read ssh key file: %w", err)
		}
	} else if opts.GenerateSSH {
		sshKey, sshPrivateKey, err = util.GenerateSSHKeys()
		if err != nil {
			return fmt.Errorf("failed to generate ssh keys: %w", err)
		}
	}
	if len(sshKey) > 0 {
		prototype.SSHKey = &corev1.Secret{
			TypeMeta: metav1.TypeMeta{
				Kind:       "Secret",
				APIVersion: corev1.SchemeGroupVersion.String(),
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: prototype.Namespace.Name,
				Name:      opts.Name + "-ssh-key",
				Labels:    map[string]string{util.DeleteWithClusterLabelName: "true"},
			},
			Data: map[string][]byte{
				"id_rsa.pub": sshKey,
			},
		}
		if len(sshPrivateKey) > 0 {
			prototype.SSHKey.Data["id_rsa"] = sshPrivateKey
		}
		prototype.Cluster.Spec.SSHKey = corev1.LocalObjectReference{Name: prototype.SSHKey.Name}
	}
	return nil
}

func applyPausedUntil(cluster *hyperv1.HostedCluster, opts *CreateOptions) error {
	// validate pausedUntil value
	// valid values are either "true" or RFC3339 format date
	if len(opts.PausedUntil) == 0 || opts.PausedUntil == "true" {
		return nil
	}
	_, err := time.Parse(time.RFC3339, opts.PausedUntil)
	if err != nil {
		return fmt.Errorf("invalid pausedUntil value, should be \"true\" or a valid RFC3339 date format: %w", err)
	}
	cluster.Spec.PausedUntil = &opts.PausedUntil
	return nil
}

func applyOLMConfig(cluster *hyperv1.HostedCluster, opts *CreateOptions) {
	if opts.OLMDisableDefaultSources {
		cluster.Spec.Configuration.OperatorHub = &configv1.OperatorHubSpec{
			DisableAllDefaultSources: true,
		}
	}
	if len(opts.OLMCatalogPlacement) > 0 {
		cluster.Spec.OLMCatalogPlacement = opts.OLMCatalogPlacement
	}
}

func applyNetworkConfig(cluster *hyperv1.HostedCluster, opts *CreateOptions) error {
	for _, cidr := range opts.ClusterCIDR {
		parsedCIDR, err := ipnet.ParseCIDR(cidr)
		if err != nil {
			return fmt.Errorf("parsing ClusterCIDR (%s): %w", cidr, err)
		}
		cluster.Spec.Networking.ClusterNetwork = append(cluster.Spec.Networking.ClusterNetwork, hyperv1.ClusterNetworkEntry{CIDR: *parsedCIDR})
	}
	for _, cidr := range opts.ServiceCIDR {
		parsedCIDR, err := ipnet.ParseCIDR(cidr)
		if err != nil {
			return fmt.Errorf("parsing ServiceCIDR (%s): %w", cidr, err)
		}
		cluster.Spec.Networking.ServiceNetwork = append(cluster.Spec.Networking.ServiceNetwork, hyperv1.ServiceNetworkEntry{CIDR: *parsedCIDR})
	}
	for _, cidr := range opts.MachineCIDR {
		parsedCIDR, err := ipnet.ParseCIDR(cidr)
		if err != nil {
			return fmt.Errorf("parsing MachineCIDR (%s): %w", cidr, err)
		}
		cluster.Spec.Networking.MachineNetwork = append(cluster.Spec.Networking.MachineNetwork, hyperv1.MachineNetworkEntry{CIDR: *parsedCIDR})
	}

	if opts.DisableMultiNetwork {
		ensureClusterNetworkOperatorSpec(cluster)
		cluster.Spec.OperatorConfiguration.ClusterNetworkOperator.DisableMultiNetwork = &opts.DisableMultiNetwork
	}
	if opts.OVNKubernetesMTU > 0 {
		ensureClusterNetworkOperatorSpec(cluster)
		if cluster.Spec.OperatorConfiguration.ClusterNetworkOperator.OVNKubernetesConfig == nil {
			cluster.Spec.OperatorConfiguration.ClusterNetworkOperator.OVNKubernetesConfig = &hyperv1.OVNKubernetesConfig{}
		}
		cluster.Spec.OperatorConfiguration.ClusterNetworkOperator.OVNKubernetesConfig.MTU = opts.OVNKubernetesMTU
	}
	if opts.AllocateNodeCIDRs {
		enabled := hyperv1.AllocateNodeCIDRsEnabled
		cluster.Spec.Networking.AllocateNodeCIDRs = &enabled
	}
	return nil
}

func ensureClusterNetworkOperatorSpec(cluster *hyperv1.HostedCluster) {
	if cluster.Spec.OperatorConfiguration == nil {
		cluster.Spec.OperatorConfiguration = &hyperv1.OperatorConfiguration{}
	}
	if cluster.Spec.OperatorConfiguration.ClusterNetworkOperator == nil {
		cluster.Spec.OperatorConfiguration.ClusterNetworkOperator = &hyperv1.ClusterNetworkOperatorSpec{}
	}
}

func applySchedulingConfig(cluster *hyperv1.HostedCluster, opts *CreateOptions) {
	if opts.NodeSelector != nil {
		cluster.Spec.NodeSelector = opts.NodeSelector
	}
	if opts.PodsLabels != nil {
		cluster.Spec.Labels = opts.PodsLabels
	}
}

func applyTrustBundleAndImageSources(prototype *resources, opts *CreateOptions) error {
	if len(opts.AdditionalTrustBundle) > 0 {
		userCABundle, err := os.ReadFile(opts.AdditionalTrustBundle)
		if err != nil {
			return fmt.Errorf("failed to read additional trust bundle file: %w", err)
		}
		prototype.AdditionalTrustBundle = &corev1.ConfigMap{
			TypeMeta: metav1.TypeMeta{
				Kind:       "ConfigMap",
				APIVersion: corev1.SchemeGroupVersion.String(),
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      "user-ca-bundle",
				Namespace: prototype.Namespace.Name,
			},
			Data: map[string]string{
				"ca-bundle.crt": string(userCABundle),
			},
		}
		prototype.Cluster.Spec.AdditionalTrustBundle = &corev1.LocalObjectReference{Name: prototype.AdditionalTrustBundle.Name}
	}

	if len(opts.ImageContentSources) > 0 {
		icspFileBytes, err := os.ReadFile(opts.ImageContentSources)
		if err != nil {
			return fmt.Errorf("failed to read image content sources file: %w", err)
		}
		var imageContentSources []hyperv1.ImageContentSource
		err = yaml.Unmarshal(icspFileBytes, &imageContentSources)
		if err != nil {
			return fmt.Errorf("unable to deserialize image content sources file: %w", err)
		}
		prototype.Cluster.Spec.ImageContentSources = imageContentSources
	}

	for _, tStr := range opts.Tolerations {
		toleration, err := parseTolerationString(tStr)
		if err != nil {
			return err
		}
		prototype.Cluster.Spec.Tolerations = append(prototype.Cluster.Spec.Tolerations, *toleration)
	}

	return nil
}

func applyFeatureSet(cluster *hyperv1.HostedCluster, opts *CreateOptions) {
	switch opts.FeatureSet {
	case string(configv1.TechPreviewNoUpgrade):
		cluster.Spec.Configuration.FeatureGate = &configv1.FeatureGateSpec{
			FeatureGateSelection: configv1.FeatureGateSelection{
				FeatureSet: configv1.TechPreviewNoUpgrade,
			},
		}
	case string(configv1.DevPreviewNoUpgrade):
		cluster.Spec.Configuration.FeatureGate = &configv1.FeatureGateSpec{
			FeatureGateSelection: configv1.FeatureGateSelection{
				FeatureSet: configv1.DevPreviewNoUpgrade,
			},
		}
	}
}

// applyDeterministicLBIP wires the deterministic LoadBalancer IP flags into
// the APIServer service publishing strategy. Both fields are immutable on the
// HostedCluster once created, so they must be set before the object is applied.
func applyDeterministicLBIP(cluster *hyperv1.HostedCluster, opts *CreateOptions) error {
	if len(opts.KASServiceAnnotations) == 0 && opts.KASLoadBalancerClass == "" {
		return nil
	}

	annotations, err := parseKeyValuePairs(opts.KASServiceAnnotations, "KAS service annotation")
	if err != nil {
		return err
	}

	for i := range cluster.Spec.Services {
		if cluster.Spec.Services[i].Service != hyperv1.APIServer {
			continue
		}

		strategy := &cluster.Spec.Services[i].ServicePublishingStrategy
		if strategy.Type != hyperv1.LoadBalancer {
			return fmt.Errorf("--kas-service-annotations and --kas-load-balancer-class require the APIServer service publishing strategy to be LoadBalancer, got %q", strategy.Type)
		}

		if strategy.LoadBalancer == nil {
			strategy.LoadBalancer = &hyperv1.LoadBalancerPublishingStrategy{}
		}
		if len(annotations) > 0 {
			strategy.LoadBalancer.ServiceAnnotations = annotations
		}
		if opts.KASLoadBalancerClass != "" {
			strategy.LoadBalancer.LoadBalancerClass = opts.KASLoadBalancerClass
		}
		return nil
	}

	return errors.New("APIServer service publishing strategy not found")
}

func apply(ctx context.Context, l logr.Logger, infraID string, objects []crclient.Object, client crclient.Client, mutate func(crclient.Object)) error {
	if mutate != nil {
		for _, object := range objects {
			mutate(object)
		}
	}
	for _, object := range objects {
		key := crclient.ObjectKeyFromObject(object)

		labels := object.GetLabels()
		if labels == nil {
			labels = make(map[string]string)
		}
		labels[util.AutoInfraLabelName] = infraID
		object.SetLabels(labels)

		var err error
		if object.GetObjectKind().GroupVersionKind().Kind == "HostedCluster" {
			err = client.Create(ctx, object)
		} else {
			err = client.Patch(ctx, object, crclient.Apply, crclient.ForceOwnership, crclient.FieldOwner("hypershift-cli"))
		}
		if err != nil {
			return fmt.Errorf("failed to apply object %q: %w", key, err)
		}
		l.Info("Applied Kube resource", "kind", object.GetObjectKind().GroupVersionKind().Kind, "namespace", key.Namespace, "name", key.Name)
	}

	return nil
}

func waitForClusterRollout(ctx context.Context, l logr.Logger, client crclient.Client, hc *hyperv1.HostedCluster) error {
	l.Info("Waiting for cluster rollout")
	return wait.PollUntilContextCancel(ctx, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		fresh := &hyperv1.HostedCluster{}
		if err := client.Get(ctx, crclient.ObjectKeyFromObject(hc), fresh); err != nil {
			return false, fmt.Errorf("failed to get hostedcluster %s: %w", crclient.ObjectKeyFromObject(hc), err)
		}
		rolledOut := fresh.Status.Version != nil && len(fresh.Status.Version.History) > 0 && fresh.Status.Version.History[0].CompletionTime != nil
		if !rolledOut {
			l.Info("Cluster rollout not finished yet, checking again in 30 seconds...")
		}
		return rolledOut, nil
	})
}

func GetAPIServerAddressByNode(ctx context.Context, l logr.Logger, client crclient.Client) (string, error) {
	// Fetch a single node and determine possible DNS or IP entries to use
	// for external node-port communication.
	// Possible values are considered with the following priority based on the address type:
	// - NodeExternalDNS
	// - NodeExternalIP
	// - NodeInternalIP
	if client == nil {
		return "", errors.New("management-cluster client is required")
	}
	apiServerAddress := ""
	nodes := &corev1.NodeList{}
	if err := client.List(ctx, nodes, crclient.Limit(1)); err != nil {
		return "", fmt.Errorf("unable to fetch node objects: %w", err)
	}
	if len(nodes.Items) < 1 {
		return "", errors.New("no node objects found")
	}
	addresses := map[corev1.NodeAddressType]string{}
	for _, address := range nodes.Items[0].Status.Addresses {
		addresses[address.Type] = address.Address
	}
	for _, addrType := range []corev1.NodeAddressType{corev1.NodeExternalDNS, corev1.NodeExternalIP, corev1.NodeInternalIP} {
		if address, exists := addresses[addrType]; exists {
			apiServerAddress = address
			break
		}
	}
	if apiServerAddress == "" {
		return "", fmt.Errorf("node %q does not expose any IP addresses, this should not be possible", nodes.Items[0].Name)
	}
	l.Info(fmt.Sprintf("detected %q from node %q as external-api-server-address", apiServerAddress, nodes.Items[0].Name))
	return apiServerAddress, nil
}

// validatedCreateOptions is a private wrapper that enforces a call of Validate() before Complete() can be invoked.
type validatedCreateOptions struct {
	*RawCreateOptions
}

type ValidatedCreateOptions struct {
	// Embed a private pointer that cannot be instantiated outside of this package.
	*validatedCreateOptions

	clientProvider *ClientProvider
}

func (opts *RawCreateOptions) Validate(ctx context.Context, clientProvider *ClientProvider) (*ValidatedCreateOptions, error) {
	if opts.Name == "" {
		return nil, errors.New("--name is required")
	}
	if opts.PullSecretFile == "" {
		return nil, errors.New("--pull-secret is required")
	}
	if err := opts.validateVersionAndWait(ctx, clientProvider); err != nil {
		return nil, err
	}

	// Validate HostedCluster name follows RFC1123 standard
	// https://kubernetes.io/docs/concepts/overview/working-with-objects/names/#dns-label-names
	errs := validation.IsDNS1123Label(opts.Name)
	if len(errs) > 0 {
		return nil, fmt.Errorf("HostedCluster name failed RFC1123 validation: %s", strings.Join(errs[:], " "))
	}

	// Validate HostedCluster with this name doesn't exist in the namespace
	if err := opts.validateClusterExistence(ctx, clientProvider); err != nil {
		return nil, err
	}
	// Validate multi-arch aspects
	if err := opts.validateArchAndFeatureSet(); err != nil {
		return nil, err
	}
	if err := opts.validateCapabilities(); err != nil {
		return nil, err
	}
	if err := opts.validateNetworkOptions(); err != nil {
		return nil, err
	}
	// Parse the etcd shards early so malformed input fails before any
	// infrastructure is created.
	if _, err := parseEtcdShards(opts.EtcdShards); err != nil {
		return nil, err
	}

	// Parse the KAS service annotations early for the same reason. External DNS
	// selects the Route publishing strategy for the APIServer Service, so the
	// deterministic LoadBalancer flags can never be satisfied in that mode.
	if _, err := parseKeyValuePairs(opts.KASServiceAnnotations, "KAS service annotation"); err != nil {
		return nil, err
	}
	if opts.ExternalDNSDomain != "" && (len(opts.KASServiceAnnotations) > 0 || opts.KASLoadBalancerClass != "") {
		return nil, errors.New("--kas-service-annotations and --kas-load-balancer-class cannot be used with --external-dns-domain because --external-dns-domain selects the Route publishing strategy for the APIServer service")
	}

	return &ValidatedCreateOptions{
		validatedCreateOptions: &validatedCreateOptions{
			RawCreateOptions: opts,
		},
		clientProvider: clientProvider,
	}, nil
}

func (opts *RawCreateOptions) validateVersionAndWait(ctx context.Context, clientProvider *ClientProvider) error {
	if opts.VersionCheck {
		versionCLI := supportedversion.GetRevision()
		if clientProvider == nil {
			return errors.New("controller-runtime client provider is not configured")
		}
		client, err := clientProvider.ControllerRuntimeClientFor(opts.Kubeconfig)
		if err != nil {
			return fmt.Errorf("failed to get client: %w", err)
		}
		if err := validateVersion(ctx, versionCLI, client); err != nil {
			return fmt.Errorf("version validation failed: %w", err)
		}
	}
	if opts.Wait && opts.NodePoolReplicas < 1 {
		return errors.New("--wait requires --node-pool-replicas > 0")
	}
	return nil
}

func (opts *RawCreateOptions) validateClusterExistence(ctx context.Context, clientProvider *ClientProvider) error {
	if opts.Render {
		return nil
	}
	if clientProvider == nil {
		return errors.New("controller-runtime client provider is not configured")
	}
	client, err := clientProvider.ControllerRuntimeClientFor(opts.Kubeconfig)
	if err != nil {
		return err
	}

	if err := opts.validateClusterExistenceWithClient(ctx, client); err != nil {
		return err
	}

	kc, err := clientProvider.KubernetesClientSetFor(opts.Kubeconfig)
	if err != nil {
		return fmt.Errorf("could not retrieve kube clientset: %w", err)
	}
	if err := validateMgmtClusterAndNodePoolCPUArchitectures(ctx, opts, kc, &imageregistry.RegistryClientImageMetadataProvider{}); err != nil {
		if strings.Contains(err.Error(), "failed to retrieve manifest") {
			opts.Log.Info("WARNING: Unable to access the payload, skipping the Architectures check.", "error", err.Error())
		} else {
			return err
		}
	}
	return nil
}

func isTransientAPIError(err error) bool {
	return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsInternalError(err) || apierrors.IsTooManyRequests(err) || apierrors.IsServiceUnavailable(err)
}

func (opts *RawCreateOptions) validateClusterExistenceWithClient(ctx context.Context, c crclient.Client) error {
	// Max total retry wait ~31s (1+2+4+8+16), acceptable for a CLI pre-flight check.
	backoff := wait.Backoff{
		Steps:    5,
		Duration: 1 * time.Second,
		Factor:   2.0,
		Jitter:   0.1,
	}

	err := retry.OnError(backoff, isTransientAPIError, func() error {
		cluster := &hyperv1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Namespace: opts.Namespace, Name: opts.Name}}
		if err := c.Get(ctx, crclient.ObjectKeyFromObject(cluster), cluster); err == nil {
			return fmt.Errorf("hostedcluster %s already exists", crclient.ObjectKeyFromObject(cluster))
		} else if !apierrors.IsNotFound(err) {
			opts.Log.Error(err, "error checking hostedcluster existence", "namespace", opts.Namespace, "name", opts.Name)
			return err
		}
		return nil
	})
	if err != nil {
		if isTransientAPIError(err) {
			return fmt.Errorf("hostedcluster doesn't exist validation failed with error: %w", err)
		}
		return err
	}
	return nil
}

func (opts *RawCreateOptions) validateArchAndFeatureSet() error {
	arch := strings.ToLower(opts.Arch)
	switch arch {
	case hyperv1.ArchitectureAMD64, hyperv1.ArchitectureARM64, hyperv1.ArchitecturePPC64LE, hyperv1.ArchitectureS390X:
	default:
		return fmt.Errorf("specified arch %q is not supported", opts.Arch)
	}

	// Validate feature set is "", TechPreviewNoUpgrade, or DevPreviewNoUpgrade
	switch opts.FeatureSet {
	case string(configv1.Default), string(configv1.TechPreviewNoUpgrade), string(configv1.DevPreviewNoUpgrade):
	case string(configv1.CustomNoUpgrade):
		return fmt.Errorf("only a predefined feature set is supported by the feature-set flag")
	default:
		return fmt.Errorf("specified feature set %q is not supported", opts.FeatureSet)
	}
	return nil
}

func (opts *RawCreateOptions) validateCapabilities() error {
	acceptedValues := sets.NewString(
		string(hyperv1.ImageRegistryCapability),
		string(hyperv1.OpenShiftSamplesCapability),
		string(hyperv1.InsightsCapability),
		string(hyperv1.BaremetalCapability),
		string(hyperv1.ConsoleCapability),
		string(hyperv1.NodeTuningCapability),
		string(hyperv1.IngressCapability),
	)
	for _, capability := range opts.DisableClusterCapabilities {
		if !acceptedValues.Has(capability) {
			return fmt.Errorf("unknown disabled capability: %s, accepted values are: %v", capability, acceptedValues.List())
		}
	}
	for _, capability := range opts.EnableClusterCapabilities {
		if !acceptedValues.Has(capability) {
			return fmt.Errorf("unknown enabled capability: %s, accepted values are: %v", capability, acceptedValues.List())
		}
	}
	disabledCaps := sets.NewString(opts.DisableClusterCapabilities...)
	if disabledCaps.Has(string(hyperv1.IngressCapability)) && !disabledCaps.Has(string(hyperv1.ConsoleCapability)) {
		return fmt.Errorf("ingress capability can only be disabled if Console capability is also disabled")
	}
	if len(opts.KubeAPIServerDNSName) > 0 {
		if err := validation.IsDNS1123Subdomain(opts.KubeAPIServerDNSName); len(err) > 0 {
			return fmt.Errorf("KubeAPIServerDNSName failed DNS validation: %s", strings.Join(err[:], " "))
		}
	}
	return nil
}

func (opts *RawCreateOptions) validateNetworkOptions() error {
	if opts.DisableMultiNetwork && opts.NetworkType != "Other" {
		return fmt.Errorf("disableMultiNetwork is only allowed when networkType is 'Other' (got '%s')", opts.NetworkType)
	}
	if opts.OVNKubernetesMTU != 0 {
		if opts.NetworkType != string(hyperv1.OVNKubernetes) {
			return fmt.Errorf("--ovn-kubernetes-mtu is only valid when --network-type is OVNKubernetes (got '%s')", opts.NetworkType)
		}
		if opts.OVNKubernetesMTU < 576 || opts.OVNKubernetesMTU > 9216 {
			return fmt.Errorf("--ovn-kubernetes-mtu must be between 576 and 9216 (got %d)", opts.OVNKubernetesMTU)
		}
	}
	if opts.AllocateNodeCIDRs && opts.NetworkType != "Other" {
		return fmt.Errorf("allocateNodeCIDRs is only allowed when networkType is 'Other' (got '%s')", opts.NetworkType)
	}
	return nil
}

// completedCreateOptions is a private wrapper that enforces a call of Complete() before CreateCluster() can be invoked.
type completedCreateOptions struct {
	*ValidatedCreateOptions
}

type CreateOptions struct {
	// Embed a private pointer that cannot be instantiated outside of this package.
	*completedCreateOptions

	clientProvider *ClientProvider
}

// Client returns the injected management-cluster client, creating it lazily
// when a command phase needs API access.
func (opts *CreateOptions) Client() (crclient.Client, error) {
	if opts == nil || opts.clientProvider == nil {
		return nil, errors.New("controller-runtime client provider is not configured")
	}
	return opts.clientProvider.ControllerRuntimeClientFor(opts.Kubeconfig)
}

func (opts *ValidatedCreateOptions) Complete() (*CreateOptions, error) {
	if len(opts.InfraID) == 0 {
		opts.InfraID = infraid.New(opts.Name)
	}

	if opts.RenderInto != "" {
		opts.Render = true
	}

	return &CreateOptions{
		completedCreateOptions: &completedCreateOptions{
			ValidatedCreateOptions: opts,
		},
		clientProvider: opts.clientProvider,
	}, nil
}

// PlatformValidator knows how to validate platform options.
// All platform implementations MUST use this exact signature for their Validate() method.
// This unified signature enables interface-based programming and easier maintenance.
type PlatformValidator interface {
	// Validate allows the platform-specific logic to validate inputs.
	// Returns a PlatformCompleter on success, or an error if validation fails.
	Validate(context.Context, *CreateOptions) (PlatformCompleter, error)
}

// PlatformCompleter knows how to absorb configuration.
// All platform implementations MUST use this exact signature for their Complete() method.
// This unified signature enables interface-based programming and easier maintenance.
type PlatformCompleter interface {
	// Complete allows the platform-specific logic to default values from the agnostic set.
	// Returns a Platform implementation on success, or an error if completion fails.
	Complete(context.Context, *CreateOptions) (Platform, error)
}

// Platform closes over the work that each platform does when creating a HostedCluster and the associated
// resources. The Platform knows how to decorate the HostedClusterSpec itself as well as how to add new
// resources to the list that needs to be applied to the cluster for a functional guest cluster.
type Platform interface {
	// ApplyPlatformSpecifics decorates the HostedCluster prototype created from common options with platform-
	// specific values and configurations.
	ApplyPlatformSpecifics(*hyperv1.HostedCluster) error

	// GenerateNodePools generates the NodePools that need to exist for this guest cluster to be functional.
	GenerateNodePools(DefaultNodePoolConstructor) []*hyperv1.NodePool

	// GenerateResources generates the additional resources that need to exist for this guest cluster to be functional.
	GenerateResources() ([]crclient.Object, error)
}

func CreateCluster(ctx context.Context, rawOpts *RawCreateOptions, rawPlatform PlatformValidator, clientProvider *ClientProvider) error {
	if rawOpts.RenderInto != "" {
		rawOpts.Render = true
	}
	clientProvider = newCachedClientProvider(clientProvider, rawOpts.Kubeconfig)
	validatedOpts, err := rawOpts.Validate(ctx, clientProvider)
	if err != nil {
		return err
	}

	opts, err := validatedOpts.Complete()
	if err != nil {
		return err
	}
	opts.clientProvider = clientProvider

	completer, err := rawPlatform.Validate(ctx, opts)
	if err != nil {
		return err
	}

	platform, err := completer.Complete(ctx, opts)
	if err != nil {
		return fmt.Errorf("could not complete platform specific options: %w", err)
	}

	resources, err := prototypeResources(ctx, opts)
	if err != nil {
		return err
	}

	if err := platform.ApplyPlatformSpecifics(resources.Cluster); err != nil {
		return fmt.Errorf("failed to apply platform specifics: %w", err)
	}
	if err := applyDeterministicLBIP(resources.Cluster, opts); err != nil {
		return err
	}

	if opts.NodePoolReplicas > -1 {
		nodePools := platform.GenerateNodePools(defaultNodePool(opts))
		if len(opts.PausedUntil) > 0 {
			for _, nodePool := range nodePools {
				nodePool.Spec.PausedUntil = &opts.PausedUntil
			}
		}
		resources.NodePools = nodePools
	}

	additional, err := platform.GenerateResources()
	if err != nil {
		return fmt.Errorf("could not generate additional resources: %w", err)
	}
	resources.Resources = append(resources.Resources, additional...)

	postProcess(resources, opts)

	// In render mode, print the objects and return early
	if opts.Render {
		output := os.Stdout
		if opts.RenderInto != "" {
			var err error
			output, err = os.Create(opts.RenderInto)
			if err != nil {
				return fmt.Errorf("failed to create file for rendering output: %w", err)
			}
			defer func() {
				if err := output.Close(); err != nil {
					fmt.Printf("failed to close file for rendering output: %v\n", err)
				}
			}()
		}
		for _, object := range resources.asObjects() {
			if !opts.RenderSensitive {
				if _, ok := object.(*corev1.Secret); ok {
					continue
				}
			}

			err := hyperapi.YamlSerializer.Encode(object, output)
			if err != nil {
				return fmt.Errorf("failed to encode objects: %w", err)
			}
			if _, err := fmt.Fprintln(output, "---"); err != nil {
				return fmt.Errorf("failed to write object separator: %w", err)
			}
		}
		return nil
	}

	// Otherwise, apply the objects
	client, err := opts.Client()
	if err != nil {
		return fmt.Errorf("failed to get client: %w", err)
	}
	if err := apply(ctx, opts.Log, resources.Cluster.Spec.InfraID, resources.asObjects(), client, opts.BeforeApply); err != nil {
		return err
	}
	if err := verifyDeterministicLBIPPersisted(ctx, client, resources.Cluster, opts); err != nil {
		return err
	}
	if err := verifyAzureOutboundTypePersisted(ctx, client, resources.Cluster); err != nil {
		return err
	}
	if opts.Wait {
		return waitForClusterRollout(ctx, opts.Log, client, resources.Cluster)
	}
	return nil
}

func verifyDeterministicLBIPPersisted(ctx context.Context, client crclient.Client, hc *hyperv1.HostedCluster, opts *CreateOptions) error {
	if len(opts.KASServiceAnnotations) == 0 && opts.KASLoadBalancerClass == "" {
		return nil
	}

	fresh := &hyperv1.HostedCluster{}
	if err := client.Get(ctx, crclient.ObjectKeyFromObject(hc), fresh); err != nil {
		return fmt.Errorf("failed to read back the created HostedCluster: %w", err)
	}

	var strategy *hyperv1.LoadBalancerPublishingStrategy
	for i := range fresh.Spec.Services {
		if fresh.Spec.Services[i].Service == hyperv1.APIServer {
			strategy = fresh.Spec.Services[i].ServicePublishingStrategy.LoadBalancer
			break
		}
	}
	if strategy == nil {
		return fmt.Errorf("the management cluster did not persist the deterministic LoadBalancer fields on HostedCluster %s/%s; install the HyperShift Operator with --tech-preview-no-upgrade so the DeterministicLBIP fields are present in the HostedCluster CRD", hc.Namespace, hc.Name)
	}

	expected, err := parseKeyValuePairs(opts.KASServiceAnnotations, "KAS service annotation")
	if err != nil {
		return err
	}
	if !maps.Equal(strategy.ServiceAnnotations, expected) || strategy.LoadBalancerClass != opts.KASLoadBalancerClass {
		return fmt.Errorf("the management cluster did not persist the requested deterministic LoadBalancer fields on HostedCluster %s/%s; verify that the DeterministicLBIP feature gate is enabled and the HostedCluster CRD includes the loadBalancer fields", hc.Namespace, hc.Name)
	}
	return nil
}

// verifyAzureOutboundTypePersisted fails the create when outboundType was requested but did not
// survive the write. outboundType is gated on AzureOutboundType, which is only enabled in the
// TechPreviewNoUpgrade feature set, so on a Default management cluster the field is absent from the
// HostedCluster CRD and the API server prunes it silently instead of rejecting the request. Without
// this check the cluster would come up with LoadBalancer egress and no indication that the requested
// UserDefinedRouting was dropped.
func verifyAzureOutboundTypePersisted(ctx context.Context, client crclient.Client, hc *hyperv1.HostedCluster) error {
	if hc.Spec.Platform.Azure == nil || hc.Spec.Platform.Azure.OutboundType == "" {
		return nil
	}

	fresh := &hyperv1.HostedCluster{}
	if err := client.Get(ctx, crclient.ObjectKeyFromObject(hc), fresh); err != nil {
		return fmt.Errorf("failed to read back the created HostedCluster: %w", err)
	}

	if fresh.Spec.Platform.Azure == nil || fresh.Spec.Platform.Azure.OutboundType != hc.Spec.Platform.Azure.OutboundType {
		return fmt.Errorf("the management cluster did not persist spec.platform.azure.outboundType=%s on HostedCluster %s/%s; install the HyperShift Operator with --tech-preview-no-upgrade so the AzureOutboundType field is present in the HostedCluster CRD", hc.Spec.Platform.Azure.OutboundType, hc.Namespace, hc.Name)
	}
	return nil
}

type DefaultNodePoolConstructor func(platformType hyperv1.PlatformType, suffix string) *hyperv1.NodePool

func defaultNodePool(opts *CreateOptions) func(platformType hyperv1.PlatformType, suffix string) *hyperv1.NodePool {
	return func(platformType hyperv1.PlatformType, suffix string) *hyperv1.NodePool {
		name := opts.Name
		if suffix != "" {
			name = fmt.Sprintf("%s-%s", opts.Name, suffix)
		}
		return &hyperv1.NodePool{
			TypeMeta: metav1.TypeMeta{
				Kind:       "NodePool",
				APIVersion: hyperv1.GroupVersion.String(),
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace: opts.Namespace,
				Name:      name,
			},
			Spec: hyperv1.NodePoolSpec{
				Management: hyperv1.NodePoolManagement{
					AutoRepair:  opts.AutoRepair,
					UpgradeType: opts.NodeUpgradeType,
				},
				Replicas:    &opts.NodePoolReplicas,
				ClusterName: opts.Name,
				Release: hyperv1.Release{
					Image: opts.ReleaseImage,
				},
				Platform: hyperv1.NodePoolPlatform{
					Type: platformType,
				},
				Arch:                    opts.Arch,
				NodeDrainTimeout:        &metav1.Duration{Duration: opts.NodeDrainTimeout},
				NodeVolumeDetachTimeout: &metav1.Duration{Duration: opts.NodeVolumeDetachTimeout},
			},
		}
	}
}

func GetIngressServicePublishingStrategyMapping(netType hyperv1.NetworkType, usesExternalDNS bool, isPrivate bool) []hyperv1.ServicePublishingStrategyMapping {
	apiServiceStrategy := hyperv1.LoadBalancer
	if usesExternalDNS || isPrivate {
		apiServiceStrategy = hyperv1.Route
	}
	services := map[hyperv1.ServiceType]hyperv1.PublishingStrategyType{
		hyperv1.APIServer:    apiServiceStrategy,
		hyperv1.OAuthServer:  hyperv1.Route,
		hyperv1.Konnectivity: hyperv1.Route,
		hyperv1.Ignition:     hyperv1.Route,
	}
	var ret []hyperv1.ServicePublishingStrategyMapping
	for service, strategy := range services {
		ret = append(ret, hyperv1.ServicePublishingStrategyMapping{
			Service: service,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type: strategy,
			},
		})
	}
	sort.Slice(ret, func(i, j int) bool {
		return ret[i].Service < ret[j].Service
	})
	return ret
}

func GetServicePublishingStrategyMappingByAPIServerAddress(APIServerAddress string, netType hyperv1.NetworkType) []hyperv1.ServicePublishingStrategyMapping {
	services := []hyperv1.ServiceType{
		hyperv1.APIServer,
		hyperv1.OAuthServer,
		hyperv1.OIDC,
		hyperv1.Konnectivity,
		hyperv1.Ignition,
	}
	var ret []hyperv1.ServicePublishingStrategyMapping
	for _, service := range services {
		ret = append(ret, hyperv1.ServicePublishingStrategyMapping{
			Service: service,
			ServicePublishingStrategy: hyperv1.ServicePublishingStrategy{
				Type:     hyperv1.NodePort,
				NodePort: &hyperv1.NodePortPublishingStrategy{Address: APIServerAddress},
			},
		})
	}
	sort.Slice(ret, func(i, j int) bool {
		return ret[i].Service < ret[j].Service
	})
	return ret
}

func postProcess(r *resources, opts *CreateOptions) {
	// If secret encryption was not specified, default to AESCBC
	if r.Cluster.Spec.SecretEncryption == nil {
		encryptionSecret := etcdEncryptionKeySecret(opts)
		r.Resources = append(r.Resources, encryptionSecret)
		r.Cluster.Spec.SecretEncryption = &hyperv1.SecretEncryptionSpec{
			Type: hyperv1.AESCBC,
			AESCBC: &hyperv1.AESCBCSpec{
				ActiveKey: corev1.LocalObjectReference{
					Name: encryptionSecret.Name,
				},
			},
		}
	}
}

func etcdEncryptionKeySecret(opts *CreateOptions) *corev1.Secret {
	generatedKey := make([]byte, 32)
	_, err := io.ReadFull(certs.Reader(), generatedKey)
	if err != nil {
		panic(fmt.Sprintf("failed to generate random etcd key: %v", err))
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      opts.Name + "-etcd-encryption-key",
			Namespace: opts.Namespace,
			Labels:    map[string]string{util.DeleteWithClusterLabelName: "true"},
		},
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: corev1.SchemeGroupVersion.String(),
		},
		Data: map[string][]byte{
			hyperv1.AESCBCKeySecretKey: generatedKey,
		},
		Type: corev1.SecretTypeOpaque,
	}
}

func parseTolerationString(str string) (*corev1.Toleration, error) {
	keyVals := strings.Split(str, ",")
	if len(keyVals) == 0 {
		return nil, nil
	}

	var toleration corev1.Toleration
	for _, kv := range keyVals {
		split := strings.Split(kv, "=")
		if len(split) != 2 {
			return nil, fmt.Errorf("invalid toleration cli argument. [%s]", str)
		}

		split[0] = strings.TrimSpace(split[0])
		split[1] = strings.TrimSpace(split[1])

		// The cli arg ignores case, and normalizes values to their enum equivalent. This
		// prevents confusing validation feedback like "unknown effect type [noSchedule]"
		// just because someone didn't set NoSchedule with a capital 'N'. It's an easy mistake.
		switch strings.ToLower(split[0]) {
		case "key":
			toleration.Key = split[1]
		case "value":
			toleration.Value = split[1]
		case "operator":
			switch strings.ToLower(split[1]) {
			case strings.ToLower(string(corev1.TolerationOpExists)):
				toleration.Operator = corev1.TolerationOpExists
			case strings.ToLower(string(corev1.TolerationOpEqual)):
				toleration.Operator = corev1.TolerationOpEqual
			case "":
			default:
				return nil, fmt.Errorf("invalid toleration cli argument. unknown operator type [%s]", split[1])
			}
		case "effect":
			switch strings.ToLower(split[1]) {
			case strings.ToLower(string(corev1.TaintEffectNoSchedule)):
				toleration.Effect = corev1.TaintEffectNoSchedule
			case strings.ToLower(string(corev1.TaintEffectPreferNoSchedule)):
				toleration.Effect = corev1.TaintEffectPreferNoSchedule
			case strings.ToLower(string(corev1.TaintEffectNoExecute)):
				toleration.Effect = corev1.TaintEffectNoExecute
			case "":
			default:
				return nil, fmt.Errorf("invalid toleration cli argument. unknown effect type [%s]", split[1])
			}

		case "tolerationseconds":
			seconds, err := strconv.Atoi(split[1])
			if err != nil {
				return nil, fmt.Errorf("invalid toleration cli argument. failed to parse tolerationSeconds [%s]", split[1])
			}
			i64 := int64(seconds)
			toleration.TolerationSeconds = &i64
		default:
			return nil, fmt.Errorf("invalid toleration cli argument. unknown field [%s]", split[0])
		}
	}

	return &toleration, nil
}

// validateMgmtClusterAndNodePoolCPUArchitectures checks if a multi-arch release image or release stream was provided.
// If none were provided, checks to make sure the NodePool CPU arch and the management cluster CPU arch match; if they
// do not, the CLI will return an error since the NodePool will fail to complete during runtime.
func validateMgmtClusterAndNodePoolCPUArchitectures(ctx context.Context, opts *RawCreateOptions, kc kubeclient.Interface, imageMetadataProvider imageregistry.ImageMetadataProvider) error {
	validMultiArchImage := false

	// Check if the release image is multi-arch
	if len(opts.ReleaseImage) > 0 && len(opts.PullSecretFile) > 0 {
		pullSecret, err := os.ReadFile(opts.PullSecretFile)
		if err != nil {
			return fmt.Errorf("failed to read pull secret file: %w", err)
		}
		validMultiArchImage, err = registryclient.IsMultiArchManifestList(ctx, opts.ReleaseImage, pullSecret, imageMetadataProvider)
		if err != nil {
			return err
		}
	}

	// If not release image was provided, check if a release stream was provided instead and its multi-arch
	if opts.ReleaseImage == "" && len(opts.ReleaseStream) > 0 && strings.Contains(opts.ReleaseStream, hyperv1.ArchitectureMulti) {
		validMultiArchImage = true
	}

	// If a release image/stream is not multi-arch, check the mgmt & NodePool CPU architectures match
	if !validMultiArchImage {
		mgmtClusterCPUArch, err := hyperutil.GetMgmtClusterCPUArch(kc)
		if err != nil {
			return fmt.Errorf("failed to check mgmt cluster CPU arch: %w", err)
		}

		if !strings.EqualFold(mgmtClusterCPUArch, opts.Arch) {
			return fmt.Errorf("multi-arch hosted cluster is not enabled and "+
				"management cluster and nodepool cpu architectures do not match; "+
				"please use a multi-arch release image or a multi-arch release stream - management cluster cpu arch: %s, nodepool cpu arch: %s", mgmtClusterCPUArch, opts.Arch)
		}
	}

	return nil
}

// validateVersion is a version check when creating a Hypershift cluster that checks if the CLI and Hypershift
// operator are both running the same version of Hypershift by comparing their commit SHAs.
func validateVersion(ctx context.Context, versionCLI string, client crclient.Client) error {
	_, operatorVersion, err := supportedversion.GetSupportedOCPVersions(ctx, "hypershift", client, nil)
	if err != nil {
		return fmt.Errorf("failed to get supported OCP versions: %w", err)
	}
	if operatorVersion != versionCLI {
		return fmt.Errorf("version mismatch detected, CLI: %s, Operator: %s", versionCLI, operatorVersion)
	}
	return nil
}
