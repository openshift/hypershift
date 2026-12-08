package haproxy

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"html/template"
	"net"
	"net/url"
	"strconv"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/ignition"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests"
	sharedingress "github.com/openshift/hypershift/hypershift-operator/controllers/sharedingress"
	api "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/config"
	"github.com/openshift/hypershift/support/imageregistry"
	"github.com/openshift/hypershift/support/netutil"
	"github.com/openshift/hypershift/support/pullsecret"
	"github.com/openshift/hypershift/support/releaseinfo"

	mcfgv1 "github.com/openshift/api/machineconfiguration/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"

	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/clarketm/json"
	ignitionapi "github.com/coreos/ignition/v2/config/v3_2/types"
	"github.com/vincent-petithory/dataurl"
	"golang.org/x/net/http/httpproxy"
)

const (
	ControlPlaneOperatorSkipsHAProxyConfigGenerationLabel = "io.openshift.hypershift.control-plane-operator-skips-haproxy"
)

var (
	// HAProxyImageNames lists the component image names, in preferred order,
	// under which the release payload may publish the HAProxy image. Older
	// and newer release payloads use different names for this component, so each
	// name is tried in order and the first one present in the payload is used.
	HAProxyImageNames = []string{
		"haproxy-router-haproxy32",
		"haproxy-router",
	}
)

// ResolveHAProxyImage returns the HAProxy image from componentImages,
// trying each name in HAProxyRouterImageNames in order. It only returns an
// error when none of the known image names are present.
func ResolveHAProxyImage(componentImages map[string]string) (string, error) {
	for _, name := range HAProxyImageNames {
		if image, ok := componentImages[name]; ok && image != "" {
			return image, nil
		}
	}
	return "", fmt.Errorf("release image doesn't have any of the expected haproxy router images: %v", HAProxyImageNames)
}

type HAProxy struct {
	crclient.Client

	HAProxyImage            string
	HypershiftOperatorImage string
	// NodePoolCPOImage is the control-plane-operator image taken from the
	// NodePool's release payload. It is only used for the kubernetes-default-proxy
	// static pod, and only when the HostedCluster pins a distinct control plane
	// release. When empty, the image resolved for the HostedCluster is used.
	NodePoolCPOImage string

	ReleaseProvider       releaseinfo.Provider
	ImageMetadataProvider imageregistry.ImageMetadataProvider
}

// isHAProxyIgnitionConfigManaged reports whether the hypershift-operator manages the
// HAProxy ignition config, and returns the control plane operator image.
//
// controlPlaneNamespace is passed in rather than derived from hcluster because
// AutoNode hands in a synthetic HostedCluster whose namespace already is the control
// plane namespace.
func (r *HAProxy) isHAProxyIgnitionConfigManaged(ctx context.Context, hcluster *hyperv1.HostedCluster, controlPlaneNamespace string) (m bool, cpoImage string, err error) {
	var pullSecret corev1.Secret
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: hcluster.Namespace, Name: hcluster.Spec.PullSecret.Name}, &pullSecret); err != nil {
		return false, "", fmt.Errorf("failed to get pull secret: %w", err)
	}
	pullSecretBytes, ok := pullSecret.Data[corev1.DockerConfigJsonKey]
	if !ok {
		return false, "", fmt.Errorf("expected %s key in pull secret", corev1.DockerConfigJsonKey)
	}
	// The CPO image is usually resolved out of the control plane release payload,
	// which may live in a private registry the cluster pull secret does not cover.
	cpPullSecretBytes, err := pullsecret.ForHostedClusterInNamespace(ctx, r.Client, hcluster, controlPlaneNamespace, pullSecretBytes)
	if err != nil {
		return false, "", fmt.Errorf("failed to resolve control plane release pull secret: %w", err)
	}

	// TODO(OCPSTRAT-3877): the metadata lookup below does not use the
	// --registry-overrides mirror, so it may reach the original registry in mirrored
	// environments. The image itself goes to guest nodes through the HAProxy ignition
	// config and must stay unmirrored, because management-side overrides are
	// deliberately not propagated to the data plane.
	controlPlaneOperatorImage, cpoImagePullSecret, err := imageregistry.ResolveControlPlaneOperatorImage(ctx, hcluster, r.ReleaseProvider, r.HypershiftOperatorImage, pullSecretBytes, cpPullSecretBytes)
	if err != nil {
		return false, "", fmt.Errorf("failed to get controlPlaneOperatorImage: %w", err)
	}

	controlPlaneOperatorImageMetadata, err := r.ImageMetadataProvider.ImageMetadata(ctx, controlPlaneOperatorImage, cpoImagePullSecret)
	if err != nil {
		return false, "", fmt.Errorf("failed to look up image metadata for %s: %w", controlPlaneOperatorImage, err)
	}

	_, cpoSkips := imageregistry.ImageLabels(controlPlaneOperatorImageMetadata)[ControlPlaneOperatorSkipsHAProxyConfigGenerationLabel]
	return cpoSkips, controlPlaneOperatorImage, nil
}

// staticPodCPOImage returns the image for the kubernetes-default-proxy static pod,
// which runs `control-plane-operator kubernetes-default-proxy` on guest nodes.
//
// When a distinct control plane release is pinned, the CPO image resolved for the
// HostedCluster comes from that payload, which may live in a private registry the
// guest nodes have no credentials for. The NodePool's release is the data plane
// release, so its control-plane-operator image is pullable by the nodes and ships
// the same subcommand.
//
// Clusters that do not pin a control plane release keep the image resolved for the
// HostedCluster, so their rendered config does not change. So does a pinned cluster
// whose NodePool release payload has no such image.
func (r *HAProxy) staticPodCPOImage(hcluster *hyperv1.HostedCluster, controlPlaneOperatorImage string) string {
	if hcluster.Spec.ControlPlaneRelease != nil && r.NodePoolCPOImage != "" {
		return r.NodePoolCPOImage
	}
	return controlPlaneOperatorImage
}

func (r *HAProxy) reconcileHAProxyIgnitionConfig(ctx context.Context, hcluster *hyperv1.HostedCluster, controlPlaneOperatorImage string) (cfg string, err error) {
	controlPlaneOperatorImage = r.staticPodCPOImage(hcluster, controlPlaneOperatorImage)

	var apiServerExternalAddress string
	var apiServerExternalPort int32
	var apiServerInternalAddress string

	if netutil.IsPrivateHC(hcluster) {
		apiServerExternalAddress = fmt.Sprintf("api.%s.hypershift.local", hcluster.Name)
		apiServerExternalPort = netutil.APIPortForLocalZone(netutil.IsLBKASByHC(hcluster))
	} else {
		if hcluster.Status.KubeConfig == nil {
			return "", fmt.Errorf("waiting on hcluster.Status.KubeConfig to be set")
		}
		var kubeconfig corev1.Secret
		if err := r.Get(ctx, crclient.ObjectKey{Namespace: hcluster.Namespace, Name: hcluster.Status.KubeConfig.Name}, &kubeconfig); err != nil {
			return "", fmt.Errorf("failed to get kubeconfig: %w", err)
		}
		kubeconfigBytes, found := kubeconfig.Data["kubeconfig"]
		if !found {
			return "", fmt.Errorf("kubeconfig secret %s has no 'kubeconfig' key", crclient.ObjectKeyFromObject(&kubeconfig))
		}
		restConfig, err := clientcmd.RESTConfigFromKubeConfig(kubeconfigBytes)
		if err != nil {
			return "", fmt.Errorf("failed to parse kubeconfig from secret %s: %w", crclient.ObjectKeyFromObject(&kubeconfig), err)
		}
		hostURL, err := url.Parse(restConfig.Host)
		if err != nil {
			return "", fmt.Errorf("failed to parse host in kubeconfig from secret %s as url: %w", crclient.ObjectKeyFromObject(&kubeconfig), err)
		}
		apiServerExternalPort, err = urlPort(hostURL)
		if err != nil {
			return "", fmt.Errorf("cannot determine api server external port: %w", err)
		}
		apiServerExternalAddress = hostURL.Hostname()
	}

	// This provides support for HTTP Proxy on IPv6 scenarios
	ipv4, err := netutil.IsIPv4CIDR(hcluster.Spec.Networking.ServiceNetwork[0].CIDR.String())
	if err != nil {
		return "", fmt.Errorf("error checking the stack in the first ServiceNetworkCIDR %s: %w", hcluster.Spec.Networking.ServiceNetwork[0].CIDR.String(), err)
	}

	// Set the default
	if ipv4 {
		apiServerInternalAddress = config.DefaultAdvertiseIPv4Address
	} else {
		apiServerInternalAddress = config.DefaultAdvertiseIPv6Address
	}

	// TODO (alberto): Technically this should call util.BindAPIPortWithDefaultFromHostedCluster and let 443 be an invalid value.
	// How ever we allow it here to keep backward compatibility with existing clusters which defaulted .port to 443.
	apiServerInternalPort := haproxyFrontendListenPort(hcluster)
	if hcluster.Spec.Networking.APIServer != nil {
		if hcluster.Spec.Networking.APIServer.AdvertiseAddress != nil {
			apiServerInternalAddress = *hcluster.Spec.Networking.APIServer.AdvertiseAddress
		}
	}
	var apiserverProxy string
	var noProxy string
	if hcluster.Spec.Configuration != nil && hcluster.Spec.Configuration.Proxy != nil && hcluster.Spec.Configuration.Proxy.HTTPSProxy != "" && netutil.ConnectsThroughInternetToControlplane(hcluster.Spec.Platform) {
		apiserverProxy, err = joinDefaultPortIfMissing(hcluster.Spec.Configuration.Proxy.HTTPSProxy)
		if err != nil {
			return "", fmt.Errorf("failed to parse .Spec.Configuration.Proxy.HTTPSProxy: %w", err)
		}
		noProxy = hcluster.Spec.Configuration.Proxy.NoProxy
	}

	machineConfig := manifests.MachineConfigAPIServerHAProxy()
	ignition.SetMachineConfigLabels(machineConfig)

	// Sanity check, thought this should never be <0 as hcluster.Spec.Networking is defaulted in the API.
	var serviceNetworkCIDR, clusterNetworkCIDR string
	if len(hcluster.Spec.Networking.ServiceNetwork) > 0 {
		serviceNetworkCIDR = hcluster.Spec.Networking.ServiceNetwork[0].CIDR.String()
	}
	if len(hcluster.Spec.Networking.ClusterNetwork) > 0 {
		clusterNetworkCIDR = hcluster.Spec.Networking.ClusterNetwork[0].CIDR.String()
	}

	// This is true for ARO in CI while swift is not available.
	if netutil.UseSharedIngressHC(hcluster) && !netutil.IsPrivateHC(hcluster) {
		sharedIngressRouteSVC := &corev1.Service{
			TypeMeta: metav1.TypeMeta{},
			ObjectMeta: metav1.ObjectMeta{
				Name:      sharedingress.RouterPublicService().Name,
				Namespace: sharedingress.RouterNamespace,
			},
		}
		if err := r.Client.Get(ctx, crclient.ObjectKeyFromObject(sharedIngressRouteSVC), sharedIngressRouteSVC); err != nil {
			return "", err
		}
		if len(sharedIngressRouteSVC.Status.LoadBalancer.Ingress) < 1 {
			return "", fmt.Errorf("waiting on sharedIngress route service to report .Status.LoadBalancer.Ingress")
		}
		apiServerExternalAddress = sharedIngressRouteSVC.Status.LoadBalancer.Ingress[0].IP
		apiServerExternalPort = sharedingress.KASSVCLBPort
	}

	useProxyProtocol := netutil.UseSharedIngressHC(hcluster) && !netutil.IsPrivateHC(hcluster)
	serializedConfig, err := apiServerProxyConfig(r.HAProxyImage, controlPlaneOperatorImage, hcluster.Spec.ClusterID,
		apiServerExternalAddress, apiServerInternalAddress,
		apiServerExternalPort, apiServerInternalPort,
		apiserverProxy, noProxy, serviceNetworkCIDR, clusterNetworkCIDR, hcluster.Spec.Platform.Type, useProxyProtocol)
	if err != nil {
		return "", fmt.Errorf("failed to create apiserver haproxy config: %w", err)
	}
	machineConfig.Spec.Config.Raw = serializedConfig

	machineConfig.APIVersion = mcfgv1.SchemeGroupVersion.String()
	machineConfig.Kind = "MachineConfig"
	encoded, err := api.CompatibleYAMLEncode(machineConfig, api.YamlSerializer)
	if err != nil {
		return "", fmt.Errorf("failed to serialize haproxy machine config: %w", err)
	}

	return string(encoded), nil
}

// TODO (alberto): Technically anything should be calling util.BindAPIPortWithDefaultFromHostedCluster and let 443 be an invalid value.
// How ever we allow it here to keep backward compatibility with existing clusters which defaulted .port to 443.
func haproxyFrontendListenPort(hc *hyperv1.HostedCluster) int32 {
	if hc.Spec.Networking.APIServer != nil && hc.Spec.Networking.APIServer.Port != nil {
		return *hc.Spec.Networking.APIServer.Port
	}
	return config.KASPodDefaultPort
}

func urlPort(u *url.URL) (int32, error) {
	portStr := u.Port()
	if portStr == "" {
		switch u.Scheme {
		case "http":
			return 80, nil
		case "https":
			return 443, nil
		default:
			return 0, fmt.Errorf("unknown scheme: %s", u.Scheme)
		}
	}
	port, err := strconv.Atoi(portStr)
	return int32(port), err
}

type fileToAdd struct {
	template *template.Template
	source   func() ([]byte, error)
	name     string
	mode     int
	params   map[string]any
}

//go:embed assets/*
var content embed.FS

func mustAsset(name string) string {
	b, err := content.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return string(b)
}

var (
	setupAPIServerIPScriptTemplate    = template.Must(template.New("setupAPIServerIP").Parse(mustAsset("assets/setup-apiserver-ip.sh")))
	teardownAPIServerIPScriptTemplate = template.Must(template.New("teardownAPIServerIP").Parse(mustAsset("assets/teardown-apiserver-ip.sh")))
	haProxyConfigTemplate             = template.Must(template.New("haProxyConfig").Parse(mustAsset("assets/haproxy.cfg")))
)

func apiServerProxyConfig(haProxyImage, cpoImage, clusterID,
	externalAPIAddress, internalAPIAddress string,
	externalAPIPort, internalAPIPort int32,
	proxyAddr, noProxy, serviceNetwork, clusterNetwork string, platform hyperv1.PlatformType, useProxyProtocol bool) ([]byte, error) {
	config := &ignitionapi.Config{}
	config.Ignition.Version = ignitionapi.MaxVersion.String()
	livenessProbeEndpoint := "/version"

	if platform == hyperv1.IBMCloudPlatform {
		livenessProbeEndpoint = "/livez?exclude=etcd&exclude=log"
	}

	filesToAdd := []fileToAdd{
		{
			template: setupAPIServerIPScriptTemplate,
			name:     "/usr/local/bin/setup-apiserver-ip.sh",
			mode:     0755,
			params: map[string]any{
				"InternalAPIAddress": internalAPIAddress,
			},
		},
		{
			template: teardownAPIServerIPScriptTemplate,
			name:     "/usr/local/bin/teardown-apiserver-ip.sh",
			mode:     0755,
			params: map[string]any{
				"InternalAPIAddress": internalAPIAddress,
			},
		},
	}

	// Check if no proxy contains any address that should result in skipping the system proxy.
	// This uses standard NO_PROXY matching semantics (domain suffix, CIDR containment)
	// instead of naive substring matching, so that entries like ".example.com" correctly
	// match "api.test.example.com".
	skipProxyForKAS := shouldSkipProxyForKAS(noProxy, externalAPIAddress, externalAPIPort, internalAPIAddress, internalAPIPort, serviceNetwork, clusterNetwork)

	if proxyAddr == "" || skipProxyForKAS {
		filesToAdd = append(filesToAdd, []fileToAdd{
			{
				template: haProxyConfigTemplate,
				name:     "/etc/kubernetes/apiserver-proxy-config/haproxy.cfg",
				mode:     0644,
				params: map[string]any{
					"InternalAPIAddress":    internalAPIAddress,
					"InternalAPIPort":       internalAPIPort,
					"ExternalAPIAddress":    externalAPIAddress,
					"ExternalAPIPort":       externalAPIPort,
					"LivenessProbeEndpoint": livenessProbeEndpoint,
					"UseProxyProtocol":      useProxyProtocol,
					"ClusterID":             clusterID,
				},
			},
			{
				source: generateHAProxyStaticPod("kube-apiserver-proxy", haProxyImage, internalAPIAddress, "/etc/kubernetes/apiserver-proxy-config", internalAPIPort, livenessProbeEndpoint),
				name:   "/etc/kubernetes/manifests/kube-apiserver-proxy.yaml",
				mode:   0644,
			},
		}...)
	} else {
		filesToAdd = append(filesToAdd, fileToAdd{
			source: generateKubernetesDefaultProxyPod(cpoImage, fmt.Sprintf("%s:%d", internalAPIAddress, internalAPIPort), proxyAddr, fmt.Sprintf("%s:%d", externalAPIAddress, externalAPIPort)),
			name:   "/etc/kubernetes/manifests/kube-apiserver-proxy.yaml",
			mode:   0644,
		})
	}

	files := []ignitionapi.File{}
	for _, file := range filesToAdd {
		var fileBytes []byte
		if file.template != nil {
			out := &bytes.Buffer{}
			if err := file.template.Execute(out, file.params); err != nil {
				return nil, err
			}
			fileBytes = out.Bytes()
		}
		if file.source != nil {
			out, err := file.source()
			if err != nil {
				return nil, err
			}
			fileBytes = out
		}
		files = append(files, fileFromBytes(file.name, file.mode, fileBytes))
	}

	// Add system-wide proxy configuration for shell sessions
	// This is needed for manual kubectl commands (e.g., in oc debug node)
	// to work in blackhole network environments where all external traffic
	// must go through the proxy. Without this, interactive shells don't have
	// HTTP_PROXY/HTTPS_PROXY environment variables, causing kubectl to attempt
	// direct connections to the external API ELB which fail in blackhole networks.
	if proxyAddr != "" {
		proxyEnvContent := fmt.Sprintf(`# System-wide proxy configuration for HyperShift
# Generated by hypershift-operator
# This ensures all processes (including interactive shells) use the proxy

export HTTP_PROXY=%s
export HTTPS_PROXY=%s
export NO_PROXY=%s
`, proxyAddr, proxyAddr, noProxy)
		files = append(files, fileFromBytes("/etc/profile.d/proxy.sh", 0644, []byte(proxyEnvContent)))
	}

	config.Storage.Files = files
	config.Systemd.Units = []ignitionapi.Unit{
		apiServerIPUnit(),
	}
	return json.Marshal(config)
}

// shouldSkipProxyForKAS determines whether KAS traffic should bypass the HTTP proxy
// and use the HAProxy direct-TCP path instead. It uses standard NO_PROXY matching
// semantics from golang.org/x/net/http/httpproxy, which handles:
//   - domain suffix matching (".example.com" matches "api.test.example.com")
//   - bare domain matching ("example.com" matches "example.com" and "sub.example.com")
//   - CIDR containment ("10.0.0.0/8" matches IP "10.1.2.3")
//   - exact IP matching
//   - wildcard "*"
//
// Additionally, it preserves backward-compatible heuristics:
//   - any noProxy entry containing the substring "kubernetes" triggers a skip
//   - explicit serviceNetwork or clusterNetwork CIDRs in noProxy trigger a skip,
//     even when the KAS addresses are in a different IP range
func shouldSkipProxyForKAS(noProxy, externalAPIAddress string, externalAPIPort int32, internalAPIAddress string, internalAPIPort int32, serviceNetwork, clusterNetwork string) bool {
	if noProxy == "" {
		return false
	}

	// Use httpproxy to check if the KAS addresses are exempted under standard NO_PROXY rules.
	cfg := &httpproxy.Config{
		HTTPSProxy: "http://dummy-proxy:8080",
		NoProxy:    noProxy,
	}
	proxyFunc := cfg.ProxyFunc()
	for _, target := range []struct {
		host string
		port int32
	}{
		{host: externalAPIAddress, port: externalAPIPort},
		{host: internalAPIAddress, port: internalAPIPort},
	} {
		if target.host == "" {
			continue
		}
		host := target.host
		if target.port != 0 {
			host = net.JoinHostPort(target.host, strconv.Itoa(int(target.port)))
		}
		testURL := &url.URL{Scheme: "https", Host: host}
		if proxyURL, _ := proxyFunc(testURL); proxyURL == nil {
			return true
		}
	}

	// Backward-compatible entry-level checks: walk the comma-separated noProxy list
	// and look for the "kubernetes" keyword or explicit service/cluster network CIDRs.
	// The internal API address (e.g. 172.20.0.1) is in a different IP range than the
	// service/cluster networks (e.g. 10.x.x.x), so httpproxy CIDR containment does
	// not cover this heuristic.
	trimmedServiceNetwork := strings.TrimSpace(serviceNetwork)
	trimmedClusterNetwork := strings.TrimSpace(clusterNetwork)
	for _, entry := range strings.Split(noProxy, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "kubernetes") {
			return true
		}
		if trimmedServiceNetwork != "" && entry == trimmedServiceNetwork {
			return true
		}
		if trimmedClusterNetwork != "" && entry == trimmedClusterNetwork {
			return true
		}
	}

	return false
}

func generateHAProxyStaticPod(name, image, internalAPIAddress, configPath string, internalAPIPort int32, livenessProbeEndpoint string) func() ([]byte, error) {
	return func() ([]byte, error) {
		pod := &corev1.Pod{}
		pod.APIVersion = corev1.SchemeGroupVersion.String()
		pod.Kind = "Pod"
		pod.Name = name
		pod.Namespace = "kube-system"
		pod.Labels = map[string]string{
			"k8s-app": name,
		}
		pod.Spec.HostNetwork = true
		pod.Spec.DNSPolicy = corev1.DNSDefault
		pod.Spec.PriorityClassName = "system-node-critical"
		pod.Spec.Volumes = []corev1.Volume{
			{
				Name: "config",
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{
						Path: configPath,
					},
				},
			},
		}
		pod.Spec.Containers = []corev1.Container{
			{
				Name:  "haproxy",
				Image: image,
				Command: []string{
					"haproxy",
					"-f",
					"/usr/local/etc/haproxy",
				},
				VolumeMounts: []corev1.VolumeMount{
					{
						Name:      "config",
						MountPath: "/usr/local/etc/haproxy",
					},
				},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser: ptr.To[int64](config.DefaultSecurityContextUser),
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("16Mi"),
						corev1.ResourceCPU:    resource.MustParse("13m"),
					},
				},
				LivenessProbe: &corev1.Probe{
					FailureThreshold:    3,
					InitialDelaySeconds: 120,
					PeriodSeconds:       120,
					SuccessThreshold:    1,
					ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Path:   livenessProbeEndpoint,
							Scheme: corev1.URISchemeHTTPS,
							Host:   internalAPIAddress,
							Port:   intstr.FromInt(int(internalAPIPort)),
						},
					},
				},
				Ports: []corev1.ContainerPort{
					{
						Name:          "apiserver",
						Protocol:      corev1.ProtocolTCP,
						HostPort:      internalAPIPort,
						ContainerPort: internalAPIPort,
					},
				},
			},
		}

		return api.CompatibleYAMLEncode(pod, api.YamlSerializer)
	}
}

func generateKubernetesDefaultProxyPod(image string, listenAddr string, proxyAddr string, apiserverAddr string) func() ([]byte, error) {
	return func() ([]byte, error) {
		p := &corev1.Pod{
			TypeMeta: metav1.TypeMeta{
				APIVersion: corev1.SchemeGroupVersion.String(),
				Kind:       "Pod",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      "kube-apiserver-proxy",
				Namespace: "kube-system",
				Labels: map[string]string{
					"k8s-app": "kube-apiserver-proxy",
				},
			},
			Spec: corev1.PodSpec{
				HostNetwork:       true,
				PriorityClassName: "system-node-critical",
				Containers: []corev1.Container{{
					Image: image,
					Name:  "kubernetes-default-proxy",
					Command: []string{
						"control-plane-operator",
						"kubernetes-default-proxy",
						"--listen-addr=" + listenAddr,
						"--proxy-addr=" + strings.TrimPrefix(strings.TrimPrefix(proxyAddr, "http://"), "https://"),
						"--apiserver-addr=" + apiserverAddr,
					},
					SecurityContext: &corev1.SecurityContext{
						RunAsUser: ptr.To[int64](config.DefaultSecurityContextUser),
					},
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("16Mi"),
							corev1.ResourceCPU:    resource.MustParse("13m"),
						},
					},
				}},
			},
		}
		out := &bytes.Buffer{}
		if err := api.YamlSerializer.Encode(p, out); err != nil {
			return nil, err
		}
		return out.Bytes(), nil
	}
}

// fileFromBytes creates an ignition-config file with the given contents.
// copied from openshift-installer
func fileFromBytes(path string, mode int, contents []byte) ignitionapi.File {
	return ignitionapi.File{
		Node: ignitionapi.Node{
			Path:      path,
			Overwrite: ptr.To(true),
		},
		FileEmbedded1: ignitionapi.FileEmbedded1{
			Mode: &mode,
			Contents: ignitionapi.Resource{
				Source: ptr.To(dataurl.EncodeBytes(contents)),
			},
		},
	}
}

func apiServerIPUnit() ignitionapi.Unit {
	content := mustAsset("assets/apiserver-ip.service")
	return ignitionapi.Unit{
		Name:     "apiserver-ip.service",
		Contents: &content,
		Enabled:  ptr.To(true),
	}
}

func joinDefaultPortIfMissing(addr string) (string, error) {
	parsedUrl, err := url.Parse(addr)
	if err != nil {
		return "", err
	}
	if parsedUrl.Scheme == "" {
		return "", fmt.Errorf("url scheme must be specified")
	}

	if parsedUrl.Port() == "" {
		if parsedUrl.Scheme == "https" {
			parsedUrl.Host = net.JoinHostPort(parsedUrl.Hostname(), "443")
		} else {
			parsedUrl.Host = net.JoinHostPort(parsedUrl.Hostname(), "80")
		}
	}

	return parsedUrl.String(), nil
}

func (r *HAProxy) GenerateHAProxyRawConfig(ctx context.Context, hcluster *hyperv1.HostedCluster, controlPlaneNamespace string) (string, error) {
	var haproxyRawConfig string
	isHAProxyIgnitionConfigManaged, cpoImage, err := r.isHAProxyIgnitionConfigManaged(ctx, hcluster, controlPlaneNamespace)
	if err != nil {
		return "", fmt.Errorf("failed to check if we manage haproxy ignition config: %w", err)
	}
	if isHAProxyIgnitionConfigManaged {
		oldHAProxyIgnitionConfig := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: controlPlaneNamespace, Name: "ignition-config-apiserver-haproxy"},
		}
		err := r.Client.Get(ctx, crclient.ObjectKeyFromObject(oldHAProxyIgnitionConfig), oldHAProxyIgnitionConfig)
		if err != nil && !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("failed to get CPO-managed haproxy ignition config: %w", err)
		}
		if err == nil {
			if err := r.Client.Delete(ctx, oldHAProxyIgnitionConfig); err != nil && !apierrors.IsNotFound(err) {
				return "", fmt.Errorf("failed to delete the CPO-managed haproxy ignition config: %w", err)
			}
		}

		haproxyRawConfig, err = r.reconcileHAProxyIgnitionConfig(ctx, hcluster, cpoImage)
		if err != nil {
			return "", fmt.Errorf("failed to generate haproxy ignition config: %w", err)
		}

	}
	return haproxyRawConfig, nil
}
