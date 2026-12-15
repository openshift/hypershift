package attest

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"strings"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// RegistryConfig controls construction of the platform NodeAttestor for an HCP namespace.
type RegistryConfig struct {
	Client               client.Reader
	Namespace            string
	Platform             hyperv1.PlatformType
	AWSRegionCertsCMName string
	// ExpectedAudience, if non-empty, overrides the server-owned attestation audience derived
	// from the HostedControlPlane identifier.
	ExpectedAudience string
}

// DefaultAttestationAudience derives a server-owned attestation audience identifier scoped to
// a specific HostedControlPlane (by clusterID if set, otherwise namespace).
func DefaultAttestationAudience(namespace, clusterID string) string {
	id := strings.TrimSpace(clusterID)
	if id == "" {
		id = strings.TrimSpace(namespace)
	}
	if id == "" {
		return ""
	}
	return "https://hypershift.openshift.io/attest/" + id
}

// ParseAWSRegionCerts decodes a map of region -> PEM certificate into parsed x509.Certificates.
func ParseAWSRegionCerts(raw map[string]string) (map[string]*x509.Certificate, error) {
	parsed := make(map[string]*x509.Certificate, len(raw))
	for region, certPEM := range raw {
		block, _ := pem.Decode([]byte(certPEM))
		if block == nil {
			return nil, fmt.Errorf("%w: failed to decode PEM certificate for AWS region %q", ErrInvalidAttestationConfig, region)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to parse X.509 certificate for AWS region %q: %w", ErrInvalidAttestationConfig, region, err)
		}
		rsaPub, ok := cert.PublicKey.(*rsa.PublicKey)
		if !ok || rsaPub.N == nil || rsaPub.N.BitLen() < 2048 {
			return nil, fmt.Errorf("%w: AWS region %q override certificate must contain an RSA public key of at least 2048 bits", ErrInvalidAttestationConfig, region)
		}
		parsed[region] = cert
	}
	return parsed, nil
}

// BuildAttestor constructs the NodeAttestor and server-owned attestation audience for the
// HostedControlPlane's platform. It returns (nil, "", nil) for platforms without a native
// cryptographic attestor.
func BuildAttestor(ctx context.Context, cfg RegistryConfig) (NodeAttestor, string, error) {
	switch cfg.Platform {
	case hyperv1.AWSPlatform, hyperv1.GCPPlatform:
	default:
		return nil, "", nil
	}

	hcp, err := findHCP(ctx, cfg.Client, cfg.Namespace)
	if err != nil {
		return nil, "", err
	}

	var clusterID string
	if hcp != nil {
		clusterID = hcp.Spec.ClusterID
	}
	audience := strings.TrimSpace(cfg.ExpectedAudience)
	if audience == "" {
		audience = DefaultAttestationAudience(cfg.Namespace, clusterID)
	}

	switch cfg.Platform {
	case hyperv1.AWSPlatform:
		regionCerts, err := DefaultAWSRegionCerts()
		if err != nil {
			return nil, "", fmt.Errorf("%w: failed to load built-in AWS IMDS certificates: %w", ErrInvalidAttestationConfig, err)
		}
		awsCfg := AWSAttestorConfig{
			RegionCerts: regionCerts,
		}
		if hcp != nil && hcp.Spec.Platform.AWS != nil {
			awsCfg.AllowedRegion = hcp.Spec.Platform.AWS.Region
			awsCfg.AllowedAccountID = awsAccountIDFromRolesRef(hcp.Spec.Platform.AWS.RolesRef)
		}
		if cfg.AWSRegionCertsCMName != "" && cfg.Client != nil {
			cm := &corev1.ConfigMap{}
			if err := cfg.Client.Get(ctx, client.ObjectKey{Namespace: cfg.Namespace, Name: cfg.AWSRegionCertsCMName}, cm); err == nil {
				overrides, err := ParseAWSRegionCerts(cm.Data)
				if err != nil {
					return nil, "", err
				}
				for region, cert := range overrides {
					awsCfg.RegionCerts[region] = cert
				}
			} else if !apierrors.IsNotFound(err) {
				return nil, "", fmt.Errorf("failed to load AWS IMDS certs ConfigMap %s/%s: %w", cfg.Namespace, cfg.AWSRegionCertsCMName, err)
			}
		}
		return NewAWSAttestor(awsCfg), audience, nil

	case hyperv1.GCPPlatform:
		gcpCfg := GCPAttestorConfig{
			ExpectedAudience: audience,
		}
		if hcp != nil && hcp.Spec.Platform.GCP != nil {
			gcpCfg.AllowedProjectID = hcp.Spec.Platform.GCP.Project
		}
		return NewGCPAttestor(gcpCfg), audience, nil

	default:
		return nil, "", nil
	}
}

func findHCP(ctx context.Context, c client.Reader, namespace string) (*hyperv1.HostedControlPlane, error) {
	if c == nil || namespace == "" {
		return nil, nil
	}
	var list hyperv1.HostedControlPlaneList
	if err := c.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("failed to list HostedControlPlane in namespace %s: %w", namespace, err)
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("no HostedControlPlane found in namespace %s", namespace)
	}
	return &list.Items[0], nil
}

// awsAccountIDFromRolesRef extracts the 12-digit AWS account ID from the worker-provisioning
// IAM role ARN first, falling back to other configured role ARNs.
func awsAccountIDFromRolesRef(roles hyperv1.AWSRolesRef) string {
	candidates := []string{
		roles.NodePoolManagementARN,
		roles.IngressARN,
		roles.ImageRegistryARN,
		roles.StorageARN,
		roles.NetworkARN,
		roles.KubeCloudControllerARN,
		roles.ControlPlaneOperatorARN,
	}
	for _, arn := range candidates {
		if id := awsAccountIDFromARN(arn); id != "" {
			return id
		}
	}
	return ""
}

func awsAccountIDFromARN(arn string) string {
	// Standard ARN format: arn:<partition>:<service>:<region>:<account-id>:<resource>
	parts := strings.SplitN(strings.TrimSpace(arn), ":", 6)
	if len(parts) < 5 || parts[0] != "arn" || parts[4] == "" {
		return ""
	}
	return parts[4]
}
