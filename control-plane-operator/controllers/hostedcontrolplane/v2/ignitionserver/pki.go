package ignitionserver

import (
	"fmt"
	"net"
	"strconv"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/hypershift-operator/controllers/manifests/ignitionserver"
	"github.com/openshift/hypershift/support/certs"
	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/netutil"

	routev1 "github.com/openshift/api/route/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Reconcile a root CA for ignition serving certificates.
// We only create this and don't update it for now.
func adaptCACertSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	if cpContext.SkipCertificateSigning {
		return nil
	}

	secret.Type = corev1.SecretTypeTLS
	return certs.ReconcileSelfSignedCA(secret, "ignition-root-ca", "openshift", func(o *certs.CAOpts) {
		o.CASignerCertMapKey = corev1.TLSCertKey
		o.CASignerKeyMapKey = corev1.TLSPrivateKeyKey
	})
}

// Reconcile an ignition serving certificate issued by the generated root CA.
// We only create this and don't update it for now.
func adaptServingCertSecret(cpContext component.WorkloadContext, secret *corev1.Secret) error {
	if cpContext.SkipCertificateSigning {
		return nil
	}

	caCertSecret := ignitionserver.IgnitionCACertSecret(cpContext.HCP.Namespace)
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(caCertSecret), caCertSecret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get ignition ca-cert secret: %w", err)
	}

	ignitionServerAddress, err := resolveIgnitionServerHost(cpContext)
	if err != nil {
		return err
	}
	// The route must be admitted and assigned a host before we can generate certs.
	if ignitionServerAddress == "" {
		return nil
	}

	var dnsNames, ipAddresses []string
	numericIP := net.ParseIP(ignitionServerAddress)
	if numericIP == nil {
		dnsNames = []string{ignitionServerAddress}
	} else {
		ipAddresses = []string{ignitionServerAddress}
	}

	secret.Type = corev1.SecretTypeTLS
	return certs.ReconcileSignedCert(
		secret,
		caCertSecret,
		"ignition-server",
		[]string{"openshift"},
		nil,
		corev1.TLSCertKey,
		corev1.TLSPrivateKeyKey,
		"",
		dnsNames,
		ipAddresses,
		func(o *certs.CAOpts) {
			o.CASignerCertMapKey = corev1.TLSCertKey
			o.CASignerKeyMapKey = corev1.TLSPrivateKeyKey
		},
	)
}

// resolveIgnitionServerHost returns the bare host booting nodes reach the ignition serving tier at,
// derived from the admitted serving Route (or the NodePort address). The serving-cert adapter uses it
// for the cert SANs, which must carry the host without a port. It returns ("", nil) when the address
// is not yet determinable — the Route exists but has not been admitted — so callers can decide
// whether to skip (serving cert) or requeue (generator). Misconfiguration (no strategy, missing
// NodePort address, unknown type) is returned as an error.
func resolveIgnitionServerHost(cpContext component.WorkloadContext) (string, error) {
	serviceStrategy := netutil.ServicePublishingStrategyByTypeForHCP(cpContext.HCP, hyperv1.Ignition)
	if serviceStrategy == nil {
		return "", fmt.Errorf("ignition service strategy not specified")
	}

	switch serviceStrategy.Type {
	case hyperv1.Route:
		ignitionServerRoute := &routev1.Route{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: cpContext.HCP.Namespace,
				Name:      ComponentName,
			},
		}
		if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(ignitionServerRoute), ignitionServerRoute); err != nil {
			if apierrors.IsNotFound(err) {
				return "", nil
			}
			return "", fmt.Errorf("failed to get ignition route: %w", err)
		}
		if len(ignitionServerRoute.Status.Ingress) == 0 || len(ignitionServerRoute.Status.Ingress[0].Host) == 0 {
			return "", nil
		}
		return ignitionServerRoute.Status.Ingress[0].Host, nil
	case hyperv1.NodePort:
		if serviceStrategy.NodePort == nil {
			return "", fmt.Errorf("nodeport metadata not specified for ignition service")
		}
		return serviceStrategy.NodePort.Address, nil
	default:
		return "", fmt.Errorf("unknown service strategy type for ignition service: %s", serviceStrategy.Type)
	}
}

// resolveIgnitionServerEndpoint returns the host[:port] the generator embeds in authored userData: a
// Route is served on 443, so its host needs no port; a NodePort strategy appends the allocated node
// port read from the live ignition-server Service, so dynamically assigned ports work — matching the
// legacy IgnitionEndpoint derivation. It returns ("", nil) while the Service does not exist yet or
// its port has not been allocated, so the generator requeues as it does for an unadmitted Route.
func resolveIgnitionServerEndpoint(cpContext component.WorkloadContext) (string, error) {
	host, err := resolveIgnitionServerHost(cpContext)
	if err != nil || host == "" {
		return "", err
	}
	strategy := netutil.ServicePublishingStrategyByTypeForHCP(cpContext.HCP, hyperv1.Ignition)
	if strategy.Type != hyperv1.NodePort {
		return host, nil
	}
	ignitionService := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: cpContext.HCP.Namespace, Name: ComponentName},
	}
	if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(ignitionService), ignitionService); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("failed to get ignition service: %w", err)
	}
	if len(ignitionService.Spec.Ports) == 0 || ignitionService.Spec.Ports[0].NodePort == 0 {
		return "", nil
	}
	return net.JoinHostPort(host, strconv.Itoa(int(ignitionService.Spec.Ports[0].NodePort))), nil
}
