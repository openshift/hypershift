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
// port read from the live Services, so dynamically assigned ports work — matching the legacy
// IgnitionEndpoint derivation. It returns ("", nil) while neither Service exists yet or no port has
// been allocated, so the generator requeues as it does for an unadmitted Route.
func resolveIgnitionServerEndpoint(cpContext component.WorkloadContext) (string, error) {
	host, err := resolveIgnitionServerHost(cpContext)
	if err != nil || host == "" {
		return "", err
	}
	strategy := netutil.ServicePublishingStrategyByTypeForHCP(cpContext.HCP, hyperv1.Ignition)
	if strategy.Type != hyperv1.NodePort {
		return host, nil
	}
	nodePort, err := resolveIgnitionNodePort(cpContext)
	if err != nil || nodePort == 0 {
		return "", err
	}
	return net.JoinHostPort(host, strconv.Itoa(int(nodePort))), nil
}

// resolveIgnitionNodePort reads the allocated node port from the live Services: the proxy's first —
// on every platform but IBM Cloud the ignition-server Service stays ClusterIP (adaptService only
// switches it on IBM) and the NodePort is allocated on ignition-server-proxy — then the direct
// ignition-server Service, which carries the NodePort on IBM Cloud, where the proxy component is
// skipped. This mirrors the HostedCluster status derivation, which resolves the same way. It returns
// (0, nil) while neither Service exists yet or no port is allocated, so the generator requeues
// instead of embedding an empty port.
func resolveIgnitionNodePort(cpContext component.WorkloadContext) (int32, error) {
	services := []*corev1.Service{
		ignitionserver.ProxyService(cpContext.HCP.Namespace),
		ignitionserver.Service(cpContext.HCP.Namespace),
	}
	for _, svc := range services {
		if err := cpContext.Client.Get(cpContext, client.ObjectKeyFromObject(svc), svc); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return 0, fmt.Errorf("failed to get ignition service %s: %w", svc.Name, err)
		}
		if len(svc.Spec.Ports) > 0 && svc.Spec.Ports[0].NodePort != 0 {
			return svc.Spec.Ports[0].NodePort, nil
		}
	}
	return 0, nil
}
