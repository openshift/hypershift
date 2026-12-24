package capimanager

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"

	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/k8sutil"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const metricsServerName = "cluster-api"

// The proxy only needs the client CA, whereas the PodMonitor also needs the client key pair.
func metricsProxyTLSReady(cpContext component.WorkloadContext) (bool, error) {
	metricsClient, err := metricsProxyCredentials(cpContext)
	return metricsClient != nil, err
}

// Return the client credentials only when the proxy has its serving key pair and client CA.
func metricsProxyCredentials(cpContext component.WorkloadContext) (*corev1.Secret, error) {
	serving := &corev1.Secret{}
	if err := cpContext.Client.Get(cpContext, client.ObjectKey{
		Namespace: cpContext.HCP.Namespace,
		Name:      config.CAPIMetricsServingSecretName,
	}, serving); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if len(serving.Data[corev1.TLSCertKey]) == 0 || len(serving.Data[corev1.TLSPrivateKeyKey]) == 0 {
		return nil, nil
	}

	metricsClient := manifests.MetricsClientCertSecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(metricsClient), metricsClient); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if len(metricsClient.Data[certs.CASignerCertMapKey]) == 0 {
		return nil, nil
	}
	return metricsClient, nil
}

// Wait for the TLS inputs that Prometheus Operator validates when selecting the PodMonitor.
func podMonitorTLSReady(cpContext component.WorkloadContext) (bool, error) {
	metricsClient, err := metricsProxyCredentials(cpContext)
	if err != nil {
		return false, fmt.Errorf("reading CAPI metrics proxy credentials: %w", err)
	}
	if metricsClient == nil || len(metricsClient.Data[corev1.TLSCertKey]) == 0 || len(metricsClient.Data[corev1.TLSPrivateKeyKey]) == 0 {
		return false, nil
	}

	rootCA := manifests.RootCAConfigMap(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(rootCA), rootCA); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("reading root-ca ConfigMap: %w", err)
	}
	return len(rootCA.Data[certs.CASignerCertMapKey]) > 0, nil
}

func adaptWebhookTLSSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	if secret.Annotations == nil {
		secret.Annotations = make(map[string]string)
	}
	secret.Annotations[k8sutil.HostedClusterAnnotation] = cpContext.HCP.Annotations[k8sutil.HostedClusterAnnotation]

	existingPrivateKeyKey := secret.Data[corev1.TLSPrivateKeyKey]
	existingTLSCertKey := secret.Data[corev1.TLSCertKey]
	// Keep existing certificate if present.
	if len(existingPrivateKeyKey) > 0 && len(existingTLSCertKey) > 0 {
		return nil
	}

	if cpContext.SkipCertificateSigning {
		return nil
	}

	// We currently don't expose CAPI webhooks but still they run as part of the manager
	// and it breaks without a cert https://github.com/kubernetes-sigs/cluster-api/pull/4709.
	cn := "capi-webhooks"
	ou := "openshift"
	cfg := &certs.CertCfg{
		Subject:   pkix.Name{CommonName: cn, OrganizationalUnit: []string{ou}},
		KeyUsages: x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		Validity:  certs.ValidityTenYears,
		IsCA:      true,
	}
	key, crt, err := certs.GenerateSelfSignedCertificate(cfg)
	if err != nil {
		return fmt.Errorf("failed to generate CA (cn=%s,ou=%s): %w", cn, ou, err)
	}
	keyBytes, err := certs.PrivateKeyToPem(key)
	if err != nil {
		return fmt.Errorf("failed to encode CA private key (cn=%s,ou=%s): %w", cn, ou, err)
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[corev1.TLSCertKey] = certs.CertToPem(crt)
	secret.Data[corev1.TLSPrivateKeyKey] = keyBytes
	return nil
}

func adaptMetricsTLSSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	if secret.Annotations == nil {
		secret.Annotations = make(map[string]string)
	}
	secret.Annotations[k8sutil.HostedClusterAnnotation] = cpContext.HCP.Annotations[k8sutil.HostedClusterAnnotation]

	if cpContext.SkipCertificateSigning {
		return nil
	}

	rootCA := manifests.RootCASecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(rootCA), rootCA); err != nil {
		if apierrors.IsNotFound(err) {
			// The HostedCluster controller reconciles CAPI independently of the CPO's PKI loop.
			log.FromContext(cpContext).Info("Waiting for root-ca to issue the CAPI metrics serving certificate")
			return nil
		}
		return fmt.Errorf("failed to get root CA secret: %w", err)
	}

	return certs.ReconcileSignedCert(
		secret,
		rootCA,
		"cluster-api-metrics",
		[]string{"openshift"},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		corev1.TLSCertKey,
		corev1.TLSPrivateKeyKey,
		"",
		[]string{metricsServerName},
		nil,
	)
}
