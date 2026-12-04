package ignitionconsumer

import (
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

func TestRenderCoreConfig(t *testing.T) {
	g := NewWithT(t)
	hc := &hyperv1.HostedCluster{Spec: hyperv1.HostedClusterSpec{
		FIPS:                true,
		ImageContentSources: []hyperv1.ImageContentSource{{Source: "quay.io/ocp", Mirrors: []string{"mirror.example.com/ocp"}}},
	}}
	out, err := renderCoreConfig(hc, "ssh-ed25519 AAAA")
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(out).To(ContainSubstring("fips: true"))
	g.Expect(out).To(ContainSubstring("ssh-ed25519 AAAA"))
	g.Expect(out).To(ContainSubstring("mirror.example.com/ocp"))
}
