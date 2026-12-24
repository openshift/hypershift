package etcd

import (
	_ "embed"
	"fmt"
	"path"
	"slices"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/podspec"
	util "github.com/openshift/hypershift/support/util"

	configv1 "github.com/openshift/api/config/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	"github.com/blang/semver"
	"go.etcd.io/etcd/client/pkg/v3/tlsutil"
)

const (
	// etcdInitTrustedCAVolumeName is the pod volume that projects the trusted CA bundle aggregated by the
	// control-plane-operator from spec.additionalTrustBundle and spec.configuration.proxy.trustedCA.
	etcdInitTrustedCAVolumeName = "etcd-init-trusted-ca"
	// etcdInitTrustedCAMountPath is a dedicated directory so that the mount does not shadow the image
	// trust store under /etc/pki/tls/certs or /etc/pki/ca-trust, which curl still needs.
	etcdInitTrustedCAMountPath = "/etc/etcd-init/trusted-ca"
	// etcdInitTrustedCAFileEnvVar tells etcd-init.sh where the trusted CA bundle is mounted.
	etcdInitTrustedCAFileEnvVar = "ETCD_INIT_TRUSTED_CA_FILE"
)

// minTLSVersion assesses what is the minimum TLS version we should use. This
// function takes into account that etcd supports only 1.2 and 1.3.
func minTLSVersion(profile *configv1.TLSSecurityProfile) (tlsutil.TLSVersion, error) {
	minVer, err := config.MinTLSVersion(profile)
	if err != nil {
		return "", err
	}
	switch minVer {
	case string(configv1.VersionTLS13):
		return tlsutil.TLSVersion13, nil
	default:
		return tlsutil.TLSVersion12, nil
	}
}

func adaptStatefulSet(cpContext component.WorkloadContext, sts *appsv1.StatefulSet) error {
	hcp := cpContext.HCP
	managedEtcdSpec := hcp.Spec.Etcd.Managed
	profile := cpContext.HCP.Spec.Configuration.GetTLSSecurityProfile()

	clusterNetwork := hcp.Spec.Networking.ClusterNetwork
	containers := sts.Spec.Template.Spec.Containers

	// assess what is the min tls version to be used and also the list of
	// cipher suites. if the cipher list is empty then the go default's
	// cipher will be used.
	tlsMinVersion, err := minTLSVersion(profile)
	if err != nil {
		return fmt.Errorf("failed to get min TLS version: %w", err)
	}
	ciphers, err := config.CipherSuites(profile)
	if err != nil {
		return fmt.Errorf("failed to get cipher suites: %w", err)
	}
	cipherSuites := config.SupportedEtcdCipherSuites(cpContext, ciphers)

	payloadVersion, err := semver.Parse(cpContext.ReleaseImageProvider.Version())
	if err != nil {
		return fmt.Errorf("failed to parse release image version: %w", err)
	}

	var curvePreferences string
	if config.VersionSupportsTLSGroups(payloadVersion) {
		enabled, err := config.TLSGroupsFeatureGateEnabled(cpContext.Context, cpContext.Client, cpContext.HCP.Namespace)
		if err != nil {
			return fmt.Errorf("failed to check TLS groups feature gate: %w", err)
		} else if enabled {
			curves, err := config.CurvePreferences(cpContext, profile)
			if err != nil {
				return fmt.Errorf("failed to get curve preferences: %w", err)
			}
			curves = config.SupportedEtcdCurvePreferences(cpContext, curves)

			curveNames := make([]string, len(curves))
			for i, curve := range curves {
				curveNames[i] = curve.String()
			}
			curvePreferences = strings.Join(curveNames, ",")
		}
	}

	replicas := component.DefaultReplicas(hcp, &etcd{}, ComponentName)
	var members []string
	for i := range replicas {
		name := fmt.Sprintf("etcd-%d", i)
		members = append(members, fmt.Sprintf("%s=https://%s.etcd-discovery.%s.svc:2380", name, name, hcp.Namespace))
	}
	initialCluster := strings.Join(members, ",")

	if err := configureEtcdServerStartup(clusterNetwork, containers); err != nil {
		return err
	}
	podspec.UpdateContainer(ComponentName, containers, func(c *corev1.Container) {
		c.Env = append(c.Env,
			corev1.EnvVar{
				Name:  "ETCD_INITIAL_CLUSTER",
				Value: initialCluster,
			},
		)

		podspec.UpsertEnvVar(c, corev1.EnvVar{
			Name:  "ETCD_TLS_MIN_VERSION",
			Value: string(tlsMinVersion),
		})

		if len(cipherSuites) > 0 {
			podspec.UpsertEnvVar(c, corev1.EnvVar{
				Name:  "ETCD_CIPHER_SUITES",
				Value: strings.Join(cipherSuites, ","),
			})
		}

		if curvePreferences != "" {
			podspec.UpsertEnvVar(c, corev1.EnvVar{
				Name:  "ETCD_LISTEN_CURVE_PREFERENCES",
				Value: curvePreferences,
			})
		}

		var etcdLogLevel hyperv1.LogLevel
		if hcp.Spec.OperatorConfiguration != nil {
			etcdLogLevel = hcp.Spec.OperatorConfiguration.Etcd.LogLevel
		}
		podspec.UpsertEnvVar(c, corev1.EnvVar{
			Name:  "ETCD_LOG_LEVEL",
			Value: util.LogLevelToEtcdLevel(etcdLogLevel),
		})
	})

	if err := configureEtcdMetricsProxyListeners(clusterNetwork, containers); err != nil {
		return err
	}
	podspec.UpdateContainer("etcd-metrics", containers, func(c *corev1.Container) {
		c.Args = append(c.Args, fmt.Sprintf("--tls-min-version=%s", tlsMinVersion))

		if len(cipherSuites) > 0 {
			c.Args = append(c.Args, fmt.Sprintf("--listen-cipher-suites=%s", strings.Join(cipherSuites, ",")))
		}

		if curvePreferences != "" {
			c.Args = append(c.Args, fmt.Sprintf("--listen-curve-preferences=%s", curvePreferences))
		}
	})

	podspec.UpdateContainer("healthz", sts.Spec.Template.Spec.Containers, func(c *corev1.Container) {
		c.Args = append(c.Args, fmt.Sprintf("--listen-tls-min-version=%s", tlsMinVersion))
		if len(cipherSuites) > 0 {
			c.Args = append(c.Args, fmt.Sprintf("--listen-cipher-suites=%s", strings.Join(cipherSuites, ",")))
		}

		if curvePreferences != "" {
			c.Args = append(c.Args, fmt.Sprintf("--listen-curve-preferences=%s", curvePreferences))
		}
	})

	// Use etcd SA for self-registration (all topologies) or etcd-defrag-controller SA for defrag (HA-only).
	// The etcd SA is always created and has RBAC for EndpointSlice self-registration.
	// The etcd-defrag-controller SA is only created in HA mode and has RBAC for defragmentation.
	if defragControllerPredicate(cpContext) {
		sts.Spec.Template.Spec.ServiceAccountName = manifests.EtcdDefragControllerServiceAccount("").Name
		sts.Spec.Template.Spec.Containers = append(sts.Spec.Template.Spec.Containers, buildEtcdDefragControllerContainer(hcp.Namespace))
	} else {
		sts.Spec.Template.Spec.ServiceAccountName = manifests.EtcdServiceAccount("").Name
	}

	snapshotRestored := meta.IsStatusConditionTrue(hcp.Status.Conditions, string(hyperv1.EtcdSnapshotRestored))
	if managedEtcdSpec != nil && len(managedEtcdSpec.Storage.RestoreSnapshotURL) > 0 && !snapshotRestored {
		trustUserCABundle := userCABundleConfigured(hcp)
		etcdInit := buildEtcdInitContainer(managedEtcdSpec.Storage.RestoreSnapshotURL[0], hcp.Namespace, initialCluster, trustUserCABundle) // RestoreSnapshotURL can only have 1 entry
		insertIdx := len(sts.Spec.Template.Spec.InitContainers)
		for i, c := range sts.Spec.Template.Spec.InitContainers {
			if c.Name == "reset-member" {
				insertIdx = i
				break
			}
		}
		sts.Spec.Template.Spec.InitContainers = slices.Insert(sts.Spec.Template.Spec.InitContainers, insertIdx, etcdInit)
		if trustUserCABundle {
			// The control-plane-operator reconciles this ConfigMap before the control plane components.
			// It is optional so that a missing ConfigMap never blocks the etcd pod; etcd-init.sh then
			// falls back to the image default CA bundle.
			sts.Spec.Template.Spec.Volumes = append(sts.Spec.Template.Spec.Volumes, corev1.Volume{
				Name: etcdInitTrustedCAVolumeName,
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: manifests.TrustedCABundleConfigMap(hcp.Namespace).Name},
						Items:                []corev1.KeyToPath{{Key: certs.UserCABundleMapKey, Path: certs.UserCABundleMapKey}},
						DefaultMode:          ptr.To[int32](0644),
						Optional:             ptr.To(true),
					},
				},
			})
		}
	}

	// adapt PersistentVolume
	if managedEtcdSpec != nil && managedEtcdSpec.Storage.Type == hyperv1.PersistentVolumeEtcdStorage {
		if pv := managedEtcdSpec.Storage.PersistentVolume; pv != nil {
			sts.Spec.VolumeClaimTemplates[0].Spec.StorageClassName = pv.StorageClassName
			if pv.Size != nil {
				sts.Spec.VolumeClaimTemplates[0].Spec.Resources = corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: *pv.Size,
					},
				}
			}
		}
	}

	return nil
}

// isPrimaryGuestNetworkIPv4 uses the first CIDR because listener settings that
// follow the guest network need a single address family for dual-stack guests.
func isPrimaryGuestNetworkIPv4(clusterNetwork []hyperv1.ClusterNetworkEntry) (bool, error) {
	if len(clusterNetwork) == 0 {
		return false, fmt.Errorf("cannot configure etcd listeners without a guest cluster network")
	}
	ipv4, err := netutil.IsIPv4CIDR(clusterNetwork[0].CIDR.String())
	if err != nil {
		return false, fmt.Errorf("error checking the ClusterNetworkCIDR: %w", err)
	}
	return ipv4, nil
}

// configureEtcdServerStartup uses the management pod IP for peer and client
// listeners. The guest network family selects the metrics bind address.
func configureEtcdServerStartup(clusterNetwork []hyperv1.ClusterNetworkEntry, containers []corev1.Container) error {
	ipv4, err := isPrimaryGuestNetworkIPv4(clusterNetwork)
	if err != nil {
		return err
	}
	metricsURL := "https://0.0.0.0:2382"
	if !ipv4 {
		metricsURL = "https://[::]:2382"
	}
	podspec.UpdateContainer(ComponentName, containers, func(c *corev1.Container) {
		c.Command = []string{"/bin/sh", "-c", etcdStartupScript}
		podspec.UpsertEnvVar(c, corev1.EnvVar{
			Name:  "ETCD_LISTEN_METRICS_URLS",
			Value: metricsURL,
		})
	})
	return nil
}

//go:embed etcd-startup.sh
var etcdStartupScript string

// configureEtcdMetricsProxyListeners keeps the proxy's gRPC listener local to
// the pod and binds the HTTPS scrape port to a wildcard so scrapers can reach
// it over the pod network.
func configureEtcdMetricsProxyListeners(clusterNetwork []hyperv1.ClusterNetworkEntry, containers []corev1.Container) error {
	ipv4, err := isPrimaryGuestNetworkIPv4(clusterNetwork)
	if err != nil {
		return err
	}
	loopback, wildcard := "127.0.0.1", "0.0.0.0"
	if !ipv4 {
		loopback, wildcard = "[::1]", "[::]"
	}
	podspec.UpdateContainer("etcd-metrics", containers, func(c *corev1.Container) {
		c.Args = append(c.Args,
			fmt.Sprintf("--listen-addr=%s:2383", loopback),
			fmt.Sprintf("--metrics-addr=https://%s:2381", wildcard),
			"--advertise-client-url=",
		)
	})
	return nil
}

//go:embed etcd-init.sh
var etcdInitScript string

// userCABundleConfigured reports whether the HostedControlPlane sets a user trust source that the
// control-plane-operator aggregates into the trusted-ca-bundle-managed ConfigMap. Keep the sources in
// sync with reconcilePKI in hostedcontrolplane_controller.go and the HCCO usercabundle controller.
func userCABundleConfigured(hcp *hyperv1.HostedControlPlane) bool {
	if hcp.Spec.AdditionalTrustBundle != nil {
		return true
	}
	return hcp.Spec.Configuration != nil && hcp.Spec.Configuration.Proxy != nil && hcp.Spec.Configuration.Proxy.TrustedCA.Name != ""
}

// buildEtcdInitContainer builds the init container that restores the etcd snapshot. When trustUserCABundle
// is true, it mounts the trusted CA bundle read-only so that etcd-init.sh trusts it in addition to the
// image CA bundle when downloading the snapshot.
func buildEtcdInitContainer(restoreUrl, namespace, initialCluster string, trustUserCABundle bool) corev1.Container {
	c := corev1.Container{
		Name: "etcd-init",
	}
	c.Env = []corev1.EnvVar{
		{
			Name: "HOSTNAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
			},
		},
		{
			Name:  "RESTORE_URL_ETCD",
			Value: restoreUrl,
		},
		{
			Name:  "HCP_NAMESPACE",
			Value: namespace,
		},
		{
			Name:  "ETCD_INITIAL_CLUSTER",
			Value: initialCluster,
		},
	}
	c.Image = "etcd"
	c.ImagePullPolicy = corev1.PullIfNotPresent
	c.Command = []string{"/bin/sh", "-ce", etcdInitScript}
	c.VolumeMounts = []corev1.VolumeMount{
		{
			Name:      "data",
			MountPath: "/var/lib",
		},
	}
	if trustUserCABundle {
		c.Env = append(c.Env, corev1.EnvVar{
			Name:  etcdInitTrustedCAFileEnvVar,
			Value: path.Join(etcdInitTrustedCAMountPath, certs.UserCABundleMapKey),
		})
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
			Name:      etcdInitTrustedCAVolumeName,
			MountPath: etcdInitTrustedCAMountPath,
			ReadOnly:  true,
		})
	}
	return c
}

func buildEtcdDefragControllerContainer(namespace string) corev1.Container {
	c := corev1.Container{
		Name: "etcd-defrag",
	}
	c.Image = "controlplane-operator"
	c.ImagePullPolicy = corev1.PullIfNotPresent
	c.Command = []string{"control-plane-operator"}
	c.Args = []string{
		"etcd-defrag-controller",
		"--namespace",
		namespace,
	}
	c.VolumeMounts = []corev1.VolumeMount{
		{
			Name:      "client-tls",
			MountPath: "/etc/etcd/tls/client",
		},
		{
			Name:      "etcd-ca",
			MountPath: "/etc/etcd/tls/etcd-ca",
		},
	}
	c.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("10m"),
			corev1.ResourceMemory: resource.MustParse("50Mi"),
		},
	}
	return c
}
