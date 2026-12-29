package coremachineconfig

import (
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/testutil"

	k8syaml "sigs.k8s.io/yaml"
)

func TestWorkerSSHConfig(t *testing.T) {
	sshKey := "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAACAQC7xaGqJaFd51jCl+MjZzgH1WfgKbNmn+AbvRXOabeNYNRTZiRNcFlWHQPxL/fFWiJ5rDkyTRm6dI49TflU5lMSOcKwoO0sZlMbrDrUeDf2cy/7KffpAto+Te8vB4udAERMJHY89v9/RF6GgMLpW+lbIT3Gyj+MbIF8aAz0vt6VJA8Ptwq2SlxWSPLbxoe5nNP1JaOubG4Arm6t75smJ+wvexV8d9duvFWig2MW5lMTAa6QpSAp6Gd03dWSUiH5++dk3vlNMR9hZMv7/DWqyauGi0MYtuywQqVWr3YMQve72VJTo/qVhvfFylKEFTKA0h5Cl3ziL0DbgM/RDsUqaLynB7b6jAJkhXd02wv6+IkHly02SEnLHGJs50uK7J7GdAWWbKfRByVGg5kP5DwiTEln357ukT7OH8Ys6PNd0Lzzy/oA4Gv+uDzI1RMMBsTcv3SwASuht+EZzQ5hoSCkM6QoEtpruSCEdCtvTEq9idcrVijKbYURtrDdH5WAN9ZYUF13s94870srbG3uavvT2G1IcWjBjiVVoJM8cifYnTHllHX/oPw9iZxhjlrC5Uc+dgRhnpoRYMar30Kg/No1GYj2EPEZgvHVde6KqActTFnD0K5xJEAUzKutu7TDUePm+MYREt4HMeT4LxsVUar9Aak5pgmUKLqKHLY8NeQxWtKMbQ== alvaro@localhost.localdomain"
	config, err := workerSSHConfig(sshKey)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	yamlConfig, err := k8syaml.JSONToYAML(config)
	if err != nil {
		t.Fatalf("cannot convert to yaml: %v", err)
	}
	testutil.CompareWithFixture(t, yamlConfig)
}

func TestRender(t *testing.T) {
	sources := []hyperv1.ImageContentSource{{Source: "quay.io/openshift", Mirrors: []string{"mirror.example.com/openshift"}}}
	tests := []struct {
		name      string
		in        Inputs
		wantDocs  int
		contains  []string
		forbidden []string
	}{
		{
			name:      "When no image content sources are set, it should render FIPS and worker SSH only",
			in:        Inputs{FIPS: false, SSHKey: "ssh-ed25519 AAAA"},
			wantDocs:  2,
			contains:  []string{"name: " + FIPSMachineConfigName, "name: " + WorkerSSHMachineConfigName, "ssh-ed25519 AAAA"},
			forbidden: []string{"ImageDigestMirrorSet", "fips: true"},
		},
		{
			name:     "When FIPS and image content sources are set, it should render all three documents",
			in:       Inputs{FIPS: true, ImageContentSources: sources},
			wantDocs: 3,
			contains: []string{"fips: true", "kind: ImageDigestMirrorSet", "mirror.example.com/openshift"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			out, err := Render(tt.in)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(strings.Split(out, "\n---\n")).To(HaveLen(tt.wantDocs))
			for _, s := range tt.contains {
				g.Expect(out).To(ContainSubstring(s))
			}
			for _, s := range tt.forbidden {
				g.Expect(out).ToNot(ContainSubstring(s))
			}
			again, err := Render(tt.in)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(again).To(Equal(out), "the render must be deterministic")
		})
	}

	// Render is exactly the per-document renders, joined in order, matching the control-plane
	// operator's separate core ConfigMaps document for document.
	t.Run("When rendering all documents, it should join the per-document renders in order", func(t *testing.T) {
		g := NewWithT(t)
		fips, err := FIPS(true)
		g.Expect(err).ToNot(HaveOccurred())
		ssh, err := WorkerSSH("key")
		g.Expect(err).ToNot(HaveOccurred())
		idms, err := ImageDigestMirrorSet(sources)
		g.Expect(err).ToNot(HaveOccurred())

		out, err := Render(Inputs{FIPS: true, SSHKey: "key", ImageContentSources: sources})
		g.Expect(err).ToNot(HaveOccurred())
		want := strings.TrimSuffix(fips, "\n") + "\n---\n" + strings.TrimSuffix(ssh, "\n") + "\n---\n" + strings.TrimSuffix(idms, "\n") + "\n"
		g.Expect(out).To(Equal(want))
	})
}
