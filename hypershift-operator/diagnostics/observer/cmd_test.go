package observer

import (
	"bytes"
	"testing"

	. "github.com/onsi/gomega"
)

func TestNewCommand(t *testing.T) {
	t.Run("When help is requested, it should show the flags needed to start the observer", func(t *testing.T) {
		g := NewWithT(t)
		cmd := NewCommand()
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetArgs([]string{"--help"})

		g.Expect(cmd.ExecuteContext(t.Context())).To(Succeed())
		g.Expect(output.String()).To(ContainSubstring("cluster-diagnostics-observer"))
		for _, flag := range []string{"--namespace", "--hosted-control-plane", "--hosted-control-plane-uid", "--target-kubeconfig"} {
			g.Expect(output.String()).To(ContainSubstring(flag))
		}
	})
}

func TestOptions_Run(t *testing.T) {
	t.Run("When the hosted control plane identity is incomplete, it should reject the observer configuration", func(t *testing.T) {
		opts := options{
			namespace: "clusters-test", hostedControlPlane: "test", targetKubeconfig: "/etc/diagnostics/kubeconfig/kubeconfig",
		}
		NewWithT(t).Expect(opts.run(t.Context())).To(MatchError(ContainSubstring("--hosted-control-plane-uid")))
	})

	t.Run("When in-cluster management configuration is unavailable, it should fail before starting the observer", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		t.Setenv("KUBERNETES_SERVICE_PORT", "")
		opts := options{
			namespace: "clusters-test", hostedControlPlane: "test", hostedControlPlaneUID: "hcp-uid",
			targetKubeconfig: "/etc/diagnostics/kubeconfig/kubeconfig",
		}
		NewWithT(t).Expect(opts.run(t.Context())).To(MatchError(ContainSubstring("load management cluster configuration")))
	})
}
