package ignitionconsumer

import (
	"errors"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	configv1 "github.com/openshift/api/config/v1"
)

// TestRolloutGlobalConfigData pins the rollout-relevant global-config subset: it must
// reflect the user-set proxy/image/TLS inputs. It takes only the cluster configuration,
// so the computed Status proxy defaults (which derive from networking/platform) cannot
// churn it.
func TestRolloutGlobalConfigData(t *testing.T) {
	const relWithTLS = "4.23.0"

	baseHC := func() *hyperv1.HostedCluster {
		return &hyperv1.HostedCluster{
			Spec: hyperv1.HostedClusterSpec{
				Configuration: &hyperv1.ClusterConfiguration{
					Proxy: &configv1.ProxySpec{HTTPProxy: "http://proxy.example.com"},
				},
				Platform: hyperv1.PlatformSpec{Type: hyperv1.NonePlatform},
			},
		}
	}

	t.Run("deterministic", func(t *testing.T) {
		g := NewWithT(t)
		a, err := rolloutGlobalConfigData(baseHC().Spec.Configuration, relWithTLS)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(a).ToNot(BeEmpty())
		b, err := rolloutGlobalConfigData(baseHC().Spec.Configuration, relWithTLS)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(b).To(Equal(a))
	})

	t.Run("proxy change yields different bytes", func(t *testing.T) {
		g := NewWithT(t)
		a, err := rolloutGlobalConfigData(baseHC().Spec.Configuration, relWithTLS)
		g.Expect(err).ToNot(HaveOccurred())

		hc := baseHC()
		hc.Spec.Configuration.Proxy.HTTPProxy = "http://other.example.com"
		b, err := rolloutGlobalConfigData(hc.Spec.Configuration, relWithTLS)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(b).ToNot(Equal(a))
	})

	t.Run("image change yields different bytes", func(t *testing.T) {
		g := NewWithT(t)
		a, err := rolloutGlobalConfigData(baseHC().Spec.Configuration, relWithTLS)
		g.Expect(err).ToNot(HaveOccurred())

		hc := baseHC()
		hc.Spec.Configuration.Image = &configv1.ImageSpec{ExternalRegistryHostnames: []string{"registry.example.com"}}
		b, err := rolloutGlobalConfigData(hc.Spec.Configuration, relWithTLS)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(b).ToNot(Equal(a))
	})

	// TLS security profile only affects worker configuration from 4.23.0 onward.
	t.Run("TLS profile included only from 4.23.0", func(t *testing.T) {
		g := NewWithT(t)
		hc := baseHC()
		hc.Spec.Configuration.APIServer = &configv1.APIServerSpec{
			TLSSecurityProfile: &configv1.TLSSecurityProfile{Type: configv1.TLSProfileModernType},
		}

		pre, err := rolloutGlobalConfigData(hc.Spec.Configuration, "4.22.0")
		g.Expect(err).ToNot(HaveOccurred())
		post, err := rolloutGlobalConfigData(hc.Spec.Configuration, relWithTLS)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(post).ToNot(Equal(pre))
	})
}

// TestGlobalConfigRolloutInput pins that the global-config rollout term is published only once the
// HostedControlPlane carries the HostedCluster's rollout-relevant global configuration.
func TestGlobalConfigRolloutInput(t *testing.T) {
	const release = "4.23.0"
	hc := &hyperv1.HostedCluster{Spec: hyperv1.HostedClusterSpec{Configuration: &hyperv1.ClusterConfiguration{
		Proxy: &configv1.ProxySpec{HTTPProxy: "http://proxy.example.com"},
	}}}
	hcpWith := func(cfg *hyperv1.ClusterConfiguration) *hyperv1.HostedControlPlane {
		return &hyperv1.HostedControlPlane{Spec: hyperv1.HostedControlPlaneSpec{Configuration: cfg}}
	}

	testCases := []struct {
		name        string
		hcp         *hyperv1.HostedControlPlane
		wantPending bool
	}{
		{
			name: "When the HostedControlPlane carries the HostedCluster's configuration, it should return the digest term",
			hcp:  hcpWith(hc.Spec.Configuration.DeepCopy()),
		},
		{
			name:        "When the HostedControlPlane still has the previous configuration, it should report it pending",
			hcp:         hcpWith(&hyperv1.ClusterConfiguration{}),
			wantPending: true,
		},
		{
			name: "When the HostedControlPlane differs only outside the rollout-relevant subset, it should return the digest term",
			hcp: func() *hyperv1.HostedControlPlane {
				cfg := hc.Spec.Configuration.DeepCopy()
				cfg.OAuth = &configv1.OAuthSpec{}
				return hcpWith(cfg)
			}(),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			term, err := globalConfigRolloutInput(hc, tc.hcp, release)
			if tc.wantPending {
				g.Expect(errors.Is(err, ErrHostedControlPlaneConfigurationPending)).To(BeTrue(), "got %v", err)
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(term).To(MatchRegexp(`^globalConfig=[0-9a-f]{64}$`))
		})
	}
}
