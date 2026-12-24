package ignitionconsumer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/backwardcompat"
	"github.com/openshift/hypershift/support/globalconfig"

	configv1 "github.com/openshift/api/config/v1"

	"github.com/blang/semver"
)

// ErrHostedControlPlaneConfigurationPending is returned when the HostedControlPlane does not yet carry
// the HostedCluster's rollout-relevant global configuration. The HostedCluster controller copies the
// configuration into the HostedControlPlane separately, and the payload is rendered from what the
// control plane derives from the HostedControlPlane, so a rollout signal for the new configuration
// must wait until the copy lands. Callers should requeue.
var ErrHostedControlPlaneConfigurationPending = errors.New("the HostedControlPlane does not yet carry the HostedCluster's global configuration")

// globalConfigRolloutInput returns the additionalRolloutInputs term that rolls nodes when the
// rollout-relevant global configuration changes: "globalConfig=" followed by the hex SHA-256 of
// rolloutGlobalConfigData. The global configuration itself reaches the payload through the control
// plane (the CPO renders it from the HostedControlPlane into the machine-config-server ConfigMap the
// generator renders from); this term only signals that nodes must roll for it.
//
// It returns ErrHostedControlPlaneConfigurationPending until the HostedControlPlane's subset matches
// the HostedCluster's. Publishing the signal only then means the generator, which reads the
// HostedControlPlane uncached after this signal is written and gates the render on the CPO having
// rendered that configuration, never commits a rollout for this signal with an older configuration.
func globalConfigRolloutInput(hc *hyperv1.HostedCluster, hcp *hyperv1.HostedControlPlane, releaseVersion string) (string, error) {
	want, err := rolloutGlobalConfigData(hc.Spec.Configuration, releaseVersion)
	if err != nil {
		return "", err
	}
	got, err := rolloutGlobalConfigData(hcp.Spec.Configuration, releaseVersion)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(want, got) {
		return "", ErrHostedControlPlaneConfigurationPending
	}
	sum := sha256.Sum256(want)
	return "globalConfig=" + hex.EncodeToString(sum[:]), nil
}

// trustBundleRefInput returns the additionalRolloutInputs term for the HostedCluster's
// additional-trust-bundle REFERENCE: "trustBundleRef=" followed by the referenced ConfigMap's name.
// The legacy rollout hashes fold that name in (config.go), which is what makes the documented rule
// work — swapping spec.additionalTrustBundle to a different ConfigMap rolls the pool (even when the
// content is identical, since a content hash cannot see a reference swap), while editing the
// referenced ConfigMap's bytes in place does not. The CR references the fixed HCP-local copy of the
// bundle, so the original name reaches the rollout hash only through this term; without it a
// reference swap would change neither the CR spec nor the rollout inputs and existing nodes would
// never roll.
//
// The pull-secret reference is deliberately NOT folded in: a spec.pullSecret swap does not roll
// under the payload system. Credential content still refreshes the payload identity (new and
// replacement nodes get current credentials), and the Global Pull Secret DaemonSet refreshes
// credentials on existing nodes in place, so no roll is needed.
func trustBundleRefInput(hc *hyperv1.HostedCluster) string {
	if hc.Spec.AdditionalTrustBundle == nil {
		return ""
	}
	return "trustBundleRef=" + hc.Spec.AdditionalTrustBundle.Name
}

// rolloutGlobalConfigData returns the canonical, user-set subset of a cluster configuration that
// rolls nodes when it changes: proxy + image + (release >= 4.23.0) the APIServer TLS security
// profile, WITHOUT the computed Status defaults.
//
// It deliberately uses globalconfig.ReconcileProxyConfig (spec-only) rather than the WithStatus
// variant the CPO renders into the payload: the computed Status NoProxy derives from
// networking/platform, and folding it in would roll nodes on changes that do not alter the user's
// intent.
func rolloutGlobalConfigData(cfg *hyperv1.ClusterConfiguration, releaseVersion string) ([]byte, error) {
	proxy := globalconfig.ProxyConfig()
	globalconfig.ReconcileProxyConfig(proxy, cfg)

	image := globalconfig.ImageConfig()
	if cfg != nil && cfg.Image != nil {
		image.Spec = *cfg.Image
	}

	buf := bytes.NewBuffer(nil)

	proxyBytes, err := api.CompatibleJSONEncode(proxy)
	if err != nil {
		return nil, fmt.Errorf("failed to encode proxy global config: %w", err)
	}
	buf.Write(proxyBytes)

	imageBytes, err := api.CompatibleJSONEncode(image)
	if err != nil {
		return nil, fmt.Errorf("failed to encode image global config: %w", err)
	}
	buf.Write(imageBytes)

	if err := appendTLSSecurityProfile(buf, cfg, releaseVersion); err != nil {
		return nil, err
	}

	// Keep the bytes backward compatible with older CPOs, matching globalConfigString so a NodePool
	// does not roll purely on operator upgrade.
	return []byte(backwardcompat.GetBackwardCompatibleConfigString(buf.String())), nil
}

// appendTLSSecurityProfile mirrors conditionallyAddToGlobalConfigString: only
// the APIServer TLSSecurityProfile affects worker configuration, and only from
// v4.23.0 onward.
func appendTLSSecurityProfile(buf *bytes.Buffer, cfg *hyperv1.ClusterConfiguration, releaseVersion string) error {
	version, err := semver.Parse(releaseVersion)
	if err != nil {
		return fmt.Errorf("failed to parse release version %q: %w", releaseVersion, err)
	}
	version.Pre = nil

	if version.LT(semver.MustParse("4.23.0")) {
		return nil
	}

	var tlsProfile *configv1.TLSSecurityProfile
	if cfg != nil && cfg.APIServer != nil {
		tlsProfile = cfg.APIServer.TLSSecurityProfile
	}
	tlsBytes, err := json.Marshal(tlsProfile)
	if err != nil {
		return fmt.Errorf("failed to encode TLS security profile: %w", err)
	}
	buf.Write(tlsBytes)
	buf.WriteByte('\n')
	return nil
}
