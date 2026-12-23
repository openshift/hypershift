package ignitionserverproxy

import (
	"fmt"
	"strings"

	component "github.com/openshift/hypershift/support/controlplane-component"
	"github.com/openshift/hypershift/support/k8sutil"
	"github.com/openshift/hypershift/support/podspec"
	"github.com/openshift/hypershift/support/proxy"

	configv1 "github.com/openshift/api/config/v1"
	"github.com/openshift/library-go/pkg/crypto"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// adaptDeploymentWithHostedClusterWatch adapts the HyperShift Operator's proxy instance for the
// re-architected ignition system. It stamps the Deployment with the owning HostedCluster annotation,
// connecting it to the HO's managed-resource watch: the HO's mapper enqueues the owning HostedCluster
// from this annotation, so readiness and rollout events re-reconcile the components and keep the
// ControlPlaneComponent status fresh. The HO stamps the annotation on the HostedControlPlane at
// creation; a missing annotation is a no-op. The legacy, CPO-reconciled instance keeps plain
// adaptDeployment: it serves the kube-apiserver, the HO has nothing to watch there, and Deployment
// metadata carries no pod-template hash, so scoping the stamp leaves the legacy fleet untouched.
func adaptDeploymentWithHostedClusterWatch(cpContext component.WorkloadContext, deployment *appsv1.Deployment) error {
	if hc, ok := cpContext.HCP.Annotations[k8sutil.HostedClusterAnnotation]; ok && hc != "" {
		annotations := deployment.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[k8sutil.HostedClusterAnnotation] = hc
		deployment.SetAnnotations(annotations)
	}
	return adaptDeployment(cpContext, deployment)
}

func adaptDeployment(cpContext component.WorkloadContext, deployment *appsv1.Deployment) error {
	podspec.UpdateContainer("haproxy", deployment.Spec.Template.Spec.Containers, func(c *corev1.Container) {
		proxy.SetEnvVars(&c.Env)
	})

	hcp := cpContext.HCP
	if hcp.Spec.AdditionalTrustBundle != nil {
		// Add trusted-ca mount with optional configmap
		podspec.DeploymentAddTrustBundleVolume(hcp.Spec.AdditionalTrustBundle, deployment)
	}

	return nil
}

func tlsVersionToHAProxy(version string) (string, error) {
	switch version {
	case "VersionTLS13":
		return "TLSv1.3", nil
	case "VersionTLS12":
		return "TLSv1.2", nil
	case "VersionTLS11":
		return "TLSv1.1", nil
	case "VersionTLS10":
		return "TLSv1.0", nil
	default:
		return "", fmt.Errorf("unknown TLS version %q", version)
	}
}

// validateCipherName checks if the given cipher is supported by Go's crypto/tls.
// This matches library-go's behavior of silently filtering out Go-unsupported ciphers.
// supportedTLS13CipherSuites are the TLS 1.3 cipher suites that can appear in
// an OpenShift TLS security profile. Unknown TLS 1.3 names are dropped, the
// same way validateCipherName drops unknown TLS 1.2 ciphers.
var supportedTLS13CipherSuites = map[string]bool{
	"TLS_AES_128_GCM_SHA256":       true,
	"TLS_AES_256_GCM_SHA384":       true,
	"TLS_CHACHA20_POLY1305_SHA256": true,
}

func validateCipherName(cipher string) bool {
	if cipher == "" {
		return false
	}
	// Check using library-go's OpenSSL to IANA cipher mapping
	ianaCiphers := crypto.OpenSSLToIANACipherSuites([]string{cipher})
	return len(ianaCiphers) > 0
}

func adaptHAProxyConfig(cpContext component.WorkloadContext, cm *corev1.ConfigMap) error {
	profile := cpContext.HCP.Spec.Configuration.GetTLSSecurityProfile()
	// TODO(ingvagabund): crypto.DefaultTLSProfileType available in 4.23+
	if profile == nil {
		profile = &configv1.TLSSecurityProfile{
			Type: configv1.TLSProfileIntermediateType,
		}
	}

	// Skip config.CipherSuites invocation to keep the ciphers in OpenSSL
	// format to avoid translating them to IANA and back. HAProxy accepts OpenSSL format.
	var ciphers []string
	var minVersionStr string
	if profile.Type == configv1.TLSProfileCustomType {
		if profile.Custom == nil {
			return fmt.Errorf("TLS profile type is Custom but Custom field is nil")
		}
		ciphers = profile.Custom.Ciphers
		minVersionStr = string(profile.Custom.MinTLSVersion)
	} else {
		profileSpec, ok := configv1.TLSProfiles[profile.Type]
		if !ok {
			return fmt.Errorf("unknown TLS profile type: %q", profile.Type)
		}
		ciphers = profileSpec.Ciphers
		minVersionStr = string(profileSpec.MinTLSVersion)
	}

	var minTLSVersion string
	if minVersionStr != "" {
		var err error
		minTLSVersion, err = tlsVersionToHAProxy(minVersionStr)
		if err != nil {
			return fmt.Errorf("failed to convert TLS version: %w", err)
		}
	}

	// HAProxy configures TLS 1.2 and TLS 1.3 separately: TLS 1.2 ciphers go to
	// "ciphers" and TLS 1.3 suites (names starting with "TLS_") go to
	// "ciphersuites". If "ciphersuites" is not set, HAProxy falls back to the
	// OpenSSL default TLS 1.3 list, which can include suites that are not in the
	// profile (e.g. TLS_AES_128_CCM_SHA256).
	var cipherStr, cipherSuitesStr string
	tls12Ciphers := []string{}
	tls13CipherSuites := []string{}
	for _, cipher := range ciphers {
		if strings.HasPrefix(cipher, "TLS_") {
			if supportedTLS13CipherSuites[cipher] {
				tls13CipherSuites = append(tls13CipherSuites, cipher)
			}
			continue
		}
		if validateCipherName(cipher) {
			tls12Ciphers = append(tls12Ciphers, cipher)
		}
	}
	if len(tls12Ciphers) > 0 {
		cipherStr = strings.Join(tls12Ciphers, ":")
	}
	if len(tls13CipherSuites) > 0 {
		cipherSuitesStr = strings.Join(tls13CipherSuites, ":")
	}

	bindOptions := "bind :::8443 v4v6 ssl crt /tmp/tls.pem"
	serverOptions := "server ignition-server ignition-server:443 check ssl ca-file /etc/ssl/root-ca/ca.crt"

	if minTLSVersion != "" {
		bindOptions += fmt.Sprintf(" ssl-min-ver %s", minTLSVersion)
		serverOptions += fmt.Sprintf(" ssl-min-ver %s", minTLSVersion)
	}
	if cipherStr != "" {
		bindOptions += fmt.Sprintf(" ciphers %s", cipherStr)
		serverOptions += fmt.Sprintf(" ciphers %s", cipherStr)
	}
	if cipherSuitesStr != "" {
		bindOptions += fmt.Sprintf(" ciphersuites %s", cipherSuitesStr)
		serverOptions += fmt.Sprintf(" ciphersuites %s", cipherSuitesStr)
	}

	bindOptions += " alpn http/1.1"
	serverOptions += " alpn http/1.1"

	haproxyConf := fmt.Sprintf(`defaults
  mode http
  timeout connect 5s
  timeout client 30s
  timeout server 30s

frontend ignition-server
  %s
  default_backend ignition_servers

backend ignition_servers
  %s
`, bindOptions, serverOptions)

	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data["haproxy.conf"] = haproxyConf
	return nil
}
