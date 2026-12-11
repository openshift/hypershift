package kas

import (
	"bytes"
	"fmt"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/infra"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/pki"
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/v2/assets"
	"github.com/openshift/hypershift/control-plane-operator/featuregates"
	cpomanifests "github.com/openshift/hypershift/pkg/manifests/cpo"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/netutil"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	clientcmd "k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	KubeconfigKey = config.KubeconfigKey
)

func adaptServiceKubeconfigSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	svcURL := InClusterKASURL(cpContext.HCP.Spec.Platform.Type)
	kubeconfig, err := GenerateKubeConfig(cpContext, manifests.SystemAdminClientCertSecret(cpContext.HCP.Namespace), svcURL)
	if err != nil {
		return fmt.Errorf("failed to generate kubeconfig: %w", err)
	}

	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[KubeconfigKey] = kubeconfig
	return nil
}

func adaptCAPIKubeconfigSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	clusterName := cpContext.HCP.Spec.InfraID
	// The client used by CAPI machine controller expects the kubeconfig to follow this naming convention
	// https://github.com/kubernetes-sigs/cluster-api/blob/5c85a0a01ee44ecf7c8a3c3fdc867a88af87d73c/util/secret/secret.go#L29-L33
	secret.Name = fmt.Sprintf("%s-kubeconfig", clusterName)

	// The client used by CAPI machine controller expects the kubeconfig to have this key
	// https://github.com/kubernetes-sigs/cluster-api/blob/5c85a0a01ee44ecf7c8a3c3fdc867a88af87d73c/util/secret/secret.go#L29-L33
	// and to be labeled with cluster.x-k8s.io/cluster-name=<clusterName> so the secret can be cached by the client.
	// https://github.com/kubernetes-sigs/cluster-api/blob/8ba3f47b053da8bbf63cf407c930a2ee10bfd754/main.go#L304
	if secret.Labels == nil {
		secret.Labels = make(map[string]string)
	}
	secret.Labels[capiv1.ClusterNameLabel] = clusterName

	svcURL := InClusterKASURL(cpContext.HCP.Spec.Platform.Type)
	kubeconfig, err := GenerateKubeConfig(cpContext, manifests.SystemAdminClientCertSecret(cpContext.HCP.Namespace), svcURL)
	if err != nil {
		return fmt.Errorf("failed to generate kubeconfig: %w", err)
	}

	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data["value"] = kubeconfig
	return nil
}

func adaptHCCOKubeconfigSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	svcURL := InClusterKASURL(cpContext.HCP.Spec.Platform.Type)
	kubeconfig, err := GenerateKubeConfig(cpContext, manifests.HCCOClientCertSecret(cpContext.HCP.Namespace), svcURL)
	if err != nil {
		return fmt.Errorf("failed to generate kubeconfig: %w", err)
	}

	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[KubeconfigKey] = kubeconfig
	return nil
}

func adaptLocalhostKubeconfigSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	apiServerPort := netutil.KASPodPort(cpContext.HCP)
	localhostURL := fmt.Sprintf("https://localhost:%d", apiServerPort)
	kubeconfig, err := GenerateKubeConfig(cpContext, manifests.SystemAdminClientCertSecret(cpContext.HCP.Namespace), localhostURL)
	if err != nil {
		return fmt.Errorf("failed to generate kubeconfig: %w", err)
	}

	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[KubeconfigKey] = kubeconfig
	return nil
}

func adaptKASBootstrapContainerKubeconfigSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	apiServerPort := netutil.KASPodPort(cpContext.HCP)
	localhostURL := fmt.Sprintf("https://localhost:%d", apiServerPort)
	kubeconfig, err := GenerateKubeConfig(cpContext, manifests.KASBootstrapContainerClientCertSecret(cpContext.HCP.Namespace), localhostURL)
	if err != nil {
		return fmt.Errorf("failed to generate kubeconfig: %w", err)
	}

	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[KubeconfigKey] = kubeconfig
	return nil
}

// generateKubeConfigWithServingCerts builds a kubeconfig that trusts both the root CA and any
// additional serving certificate CAs from namedCertificates. It fetches the combined CA bundle
// and the specified client certificate secret, then generates the kubeconfig bytes.
func generateKubeConfigWithServingCerts(cpContext component.WorkloadContext, certSecret *corev1.Secret, url string) ([]byte, error) {
	totalRootCA, err := combineRootCAWithServingCerts(cpContext)
	if err != nil {
		return nil, fmt.Errorf("failed to include serving certificates: %w", err)
	}
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(certSecret), certSecret); err != nil {
		return nil, fmt.Errorf("failed to get client cert secret %s: %w", certSecret.Name, err)
	}
	return generateKubeConfig(totalRootCA, certSecret, url)
}

func adapExternalAdminKubeconfigSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	if cpContext.HCP.Spec.KubeConfig != nil {
		secret.Name = cpContext.HCP.Spec.KubeConfig.Name
	}

	url := externalURL(cpContext.InfraStatus)

	if !netutil.IsPublicHCP(cpContext.HCP) && !netutil.IsRouteKAS(cpContext.HCP) {
		url = internalURL(cpContext.InfraStatus, cpContext.HCP.Name)
	}

	kubeconfig, err := generateKubeConfigWithServingCerts(cpContext, manifests.SystemAdminClientCertSecret(cpContext.HCP.Namespace), url)
	if err != nil {
		return fmt.Errorf("failed to generate kubeconfig: %w", err)
	}

	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[externalKubeconfigKey(cpContext.HCP)] = kubeconfig
	return nil
}

func adaptCustomAdminKubeconfigSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	hcp := cpContext.HCP
	url := customExternalURL(hcp.Spec.KubeAPIServerDNSName, cpContext.InfraStatus.APIPort)

	kubeconfig, err := generateKubeConfigWithServingCerts(cpContext, manifests.SystemAdminClientCertSecret(hcp.Namespace), url)
	if err != nil {
		return fmt.Errorf("failed to generate kubeconfig: %w", err)
	}

	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[externalKubeconfigKey(hcp)] = kubeconfig

	return nil
}

// ReconcileBootstrapKubeconfig seeds the bootstrap-kubeconfig Secret before the
// kube-apiserver component reconciles (which waits on etcd and featuregate-generator),
// so ignition-server can generate node ignition payloads in parallel with control plane startup.
// Ongoing updates once the secret exists remain owned by the kube-apiserver component.
func ReconcileBootstrapKubeconfig(cpContext component.ControlPlaneContext) error {
	existing := &corev1.Secret{}
	if err := cpContext.Client.Get(cpContext, client.ObjectKey{Namespace: cpContext.HCP.Namespace, Name: "bootstrap-kubeconfig"}, existing); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get bootstrap-kubeconfig secret: %w", err)
	}

	secret := &corev1.Secret{}
	if _, _, err := assets.LoadManifestInto(ComponentName, "bootstrap-kubeconfig.yaml", secret); err != nil {
		return fmt.Errorf("failed to load bootstrap-kubeconfig manifest: %w", err)
	}
	secret.SetNamespace(cpContext.HCP.Namespace)
	if !cpContext.OmitOwnerReference {
		config.OwnerRefFrom(cpContext.HCP).ApplyTo(secret)
	}

	workloadCtx := component.WorkloadContext{
		Context:                cpContext.Context,
		Client:                 cpContext.Client,
		HCP:                    cpContext.HCP,
		InfraStatus:            cpContext.InfraStatus,
		SkipCertificateSigning: cpContext.SkipCertificateSigning,
	}
	if err := adaptBootstrapKubeconfigSecret(workloadCtx, secret); err != nil {
		return err
	}

	if _, err := cpContext.ApplyManifest(cpContext, cpContext.Client, secret); err != nil {
		return fmt.Errorf("failed to apply bootstrap-kubeconfig secret: %w", err)
	}
	return nil
}

func adaptBootstrapKubeconfigSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	url := bootstrapKubeconfigURL(cpContext.HCP, cpContext.InfraStatus)

	kubeconfig, err := generateKubeConfigWithServingCerts(cpContext, manifests.KASMachineBootstrapClientCertSecret(cpContext.HCP.Namespace), url)
	if err != nil {
		return fmt.Errorf("failed to generate kubeconfig: %w", err)
	}

	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[KubeconfigKey] = kubeconfig
	return nil
}

// bootstrapKubeconfigURL returns the KAS URL that kubelet uses in its bootstrap kubeconfig.
// When KubeletHAProxyRouting gate is enabled, all public clusters route kubelet through the
// node-local HAProxy (172.20.0.1 / fd00::1) so that Day 2 LB IP changes don't strand the node.
func bootstrapKubeconfigURL(hcp *hyperv1.HostedControlPlane, infraStatus infra.InfrastructureStatus) string {
	if netutil.IsPrivateHCP(hcp) {
		return internalURL(infraStatus, hcp.Name)
	}
	if featuregates.Gate().Enabled(featuregates.KubeletHAProxyRouting) {
		addr := netutil.GetAdvertiseAddress(hcp, config.DefaultAdvertiseIPv4Address, config.DefaultAdvertiseIPv6Address)
		return fmt.Sprintf("https://%s:%d", pki.AddBracketsIfIPv6(addr), netutil.HAProxyFrontendPort(hcp))
	}
	return externalURL(infraStatus)
}

func adaptAWSPodIdentityWebhookKubeconfigSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	csrSigner := manifests.CSRSignerCASecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(csrSigner), csrSigner); err != nil {
		return fmt.Errorf("failed to get cluster-signer-ca secret: %w", err)
	}
	rootCA := manifests.RootCASecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(rootCA), rootCA); err != nil {
		return fmt.Errorf("failed to get root ca cert secret: %w", err)
	}
	rootCACM := &corev1.ConfigMap{
		Data: map[string]string{
			certs.CASignerCertMapKey: string(rootCA.Data[certs.CASignerCertMapKey]),
		},
	}

	if !cpContext.SkipCertificateSigning {
		return pki.ReconcileServiceAccountKubeconfig(secret, csrSigner, rootCACM, cpContext.HCP, "openshift-authentication", "aws-pod-identity-webhook")
	}
	return nil
}

func adaptAzureWorkloadIdentityWebhookKubeconfigSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	csrSigner := manifests.CSRSignerCASecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(csrSigner), csrSigner); err != nil {
		return fmt.Errorf("failed to get cluster-signer-ca secret: %w", err)
	}
	rootCA := manifests.RootCASecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(rootCA), rootCA); err != nil {
		return fmt.Errorf("failed to get root ca cert secret: %w", err)
	}
	rootCACM := &corev1.ConfigMap{
		Data: map[string]string{
			certs.CASignerCertMapKey: string(rootCA.Data[certs.CASignerCertMapKey]),
		},
	}

	if !cpContext.SkipCertificateSigning {
		apiServerPort := netutil.KASPodPort(cpContext.HCP)
		localhostURL := fmt.Sprintf("https://localhost:%d", apiServerPort)
		return pki.ReconcileServiceAccountKubeconfigWithURL(secret, csrSigner, rootCACM, "openshift-authentication", "azure-workload-identity-webhook", localhostURL)
	}
	return nil
}

func adaptGCPWorkloadIdentityFederationWebhookKubeconfigSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	csrSigner := manifests.CSRSignerCASecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(csrSigner), csrSigner); err != nil {
		return fmt.Errorf("failed to get cluster-signer-ca secret: %w", err)
	}
	rootCA := manifests.RootCASecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(rootCA), rootCA); err != nil {
		return fmt.Errorf("failed to get root ca cert secret: %w", err)
	}
	rootCACM := &corev1.ConfigMap{
		Data: map[string]string{
			certs.CASignerCertMapKey: string(rootCA.Data[certs.CASignerCertMapKey]),
		},
	}

	if !cpContext.SkipCertificateSigning {
		apiServerPort := netutil.KASPodPort(cpContext.HCP)
		localhostURL := fmt.Sprintf("https://localhost:%d", apiServerPort)
		return pki.ReconcileServiceAccountKubeconfigWithURL(secret, csrSigner, rootCACM, "openshift-authentication", "gcp-workload-identity-federation-webhook", localhostURL)
	}
	return nil
}

func generateKubeConfig(ca, cert *corev1.Secret, url string) ([]byte, error) {
	caPEM := ca.Data[certs.CASignerCertMapKey]
	crtBytes, keyBytes := cert.Data[corev1.TLSCertKey], cert.Data[corev1.TLSPrivateKeyKey]

	kubeCfg := clientcmdapi.Config{
		Kind:       "Config",
		APIVersion: "v1",
		Clusters: map[string]*clientcmdapi.Cluster{
			"cluster": {
				Server:                   pki.AddBracketsIfIPv6(url),
				CertificateAuthorityData: []byte(caPEM),
			},
		},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{
			"admin": {
				ClientCertificateData: crtBytes,
				ClientKeyData:         keyBytes,
			},
		},
		Contexts: map[string]*clientcmdapi.Context{
			"admin": {
				Cluster:   "cluster",
				AuthInfo:  "admin",
				Namespace: "default",
			},
		},
		CurrentContext: "admin",
	}

	return clientcmd.Write(kubeCfg)
}

func generateAuthenticationTokenWebhookKubeconfig(url string, crtBytes, keyBytes, caBytes []byte) ([]byte, error) {
	kubeCfg := clientcmdapi.Config{
		Kind:       "Config",
		APIVersion: "v1",
		Clusters: map[string]*clientcmdapi.Cluster{
			"local-cluster": {
				Server:                   url,
				CertificateAuthorityData: caBytes,
			},
		},
		Contexts: map[string]*clientcmdapi.Context{
			"local-context": {
				Cluster: "local-cluster",
			},
		},
		CurrentContext: "local-context",
	}

	// The external OIDC webhook does not require client authentication, unlike the integrated OAuth API server.
	if len(crtBytes) > 0 || len(keyBytes) > 0 {
		kubeCfg.AuthInfos = map[string]*clientcmdapi.AuthInfo{
			"openshift-authenticator": {
				ClientCertificateData: crtBytes,
				ClientKeyData:         keyBytes,
			},
		}
		kubeCfg.Contexts["local-context"].AuthInfo = "openshift-authenticator"
	}

	return clientcmd.Write(kubeCfg)
}

func GenerateKubeConfig(cpContext component.WorkloadContext, cert *corev1.Secret, url string) ([]byte, error) {
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(cert), cert); err != nil {
		return nil, fmt.Errorf("failed to get cert secret %s: %w", cert.Name, err)
	}
	rootCA := manifests.RootCASecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(rootCA), rootCA); err != nil {
		return nil, fmt.Errorf("failed to get root ca cert secret: %w", err)
	}

	return generateKubeConfig(rootCA, cert, url)
}

func InClusterKASURL(platformType hyperv1.PlatformType) string {
	if platformType == hyperv1.IBMCloudPlatform {
		return fmt.Sprintf("https://%s:%d", cpomanifests.KubeAPIServerServiceName, config.KASSVCIBMCloudPort)
	}
	return fmt.Sprintf("https://%s:%d", cpomanifests.KubeAPIServerServiceName, config.KASSVCPort)
}

func customExternalURL(address string, port int32) string {
	return fmt.Sprintf("https://%s:%d", pki.AddBracketsIfIPv6(address), port)
}

func externalURL(infraStatus infra.InfrastructureStatus) string {
	return fmt.Sprintf("https://%s:%d", pki.AddBracketsIfIPv6(infraStatus.APIHost), infraStatus.APIPort)
}

func internalURL(infraStatus infra.InfrastructureStatus, hcpName string) string {
	internalAddress := fmt.Sprintf("api.%s.hypershift.local", hcpName)
	return fmt.Sprintf("https://%s:%d", internalAddress, infraStatus.APIPort)
}

func externalKubeconfigKey(hcp *hyperv1.HostedControlPlane) string {
	if hcp.Spec.KubeConfig == nil {
		return KubeconfigKey
	}
	return hcp.Spec.KubeConfig.Key
}

// combineRootCAWithServingCerts combines the root CA certificate with additional serving certificates
// specified in the HostedControlPlane's APIServer configuration to form a complete CA bundle.
func combineRootCAWithServingCerts(cpContext component.WorkloadContext) (*corev1.Secret, error) {
	hcp := cpContext.HCP

	rootCA := manifests.RootCASecret(hcp.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(rootCA), rootCA); err != nil {
		return nil, fmt.Errorf("failed to get root ca cert secret: %w", err)
	}

	// If no named certificates are configured, return the original root CA
	if hcp.Spec.Configuration == nil ||
		hcp.Spec.Configuration.APIServer == nil ||
		len(hcp.Spec.Configuration.APIServer.ServingCerts.NamedCertificates) == 0 {
		return rootCA, nil
	}

	var buffer bytes.Buffer
	// Write the root CA cert first
	buffer.Write(rootCA.Data[certs.CASignerCertMapKey])

	// Append the tls.crt from each named certificate secret. In practice tls.crt contains the
	// full PEM chain (leaf + intermediates + signing CA), so appending it to the trust bundle
	// gives clients the CA needed to verify the serving certificate. Self-signed certs (as used
	// in e2e tests) also work because the leaf itself is the trust anchor.
	for _, servingCert := range hcp.Spec.Configuration.APIServer.ServingCerts.NamedCertificates {
		certSecret := &corev1.Secret{}
		if err := cpContext.Client.Get(cpContext, client.ObjectKey{
			Namespace: hcp.Namespace,
			Name:      servingCert.ServingCertificate.Name,
		}, certSecret); err != nil {
			return nil, fmt.Errorf("failed to get serving certificate secret %s: %w",
				servingCert.ServingCertificate.Name, err)
		}

		certData, ok := certSecret.Data["tls.crt"]
		if !ok {
			return nil, fmt.Errorf("serving certificate secret %s missing tls.crt",
				servingCert.ServingCertificate.Name)
		}

		buffer.WriteByte('\n')
		buffer.Write(certData)
	}

	rootCA.Data[certs.CASignerCertMapKey] = buffer.Bytes()
	return rootCA, nil
}
