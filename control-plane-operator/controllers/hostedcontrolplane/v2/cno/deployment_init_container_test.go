package cno

// Tests the rewrite-config init container script from the CNO deployment.
//
// The init container removes any legacy network-operator Deployment and builds
// kubeconfig files using KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT
// to construct the management cluster's server URL.
// The URL must be correctly formatted per RFC 3986:
//
//   - IPv6 addresses require brackets: https://[fd00::1]:443
//   - IPv4 and hostnames must not have brackets: https://172.29.0.1:443
//
// This is required for CVE-2025-47912 compliance (Go 1.24.8+ rejects IPv4 in brackets).
//
// The test extracts the shell script from the actual deployment.yaml, executes
// it with a mocked kubectl and temporary config directory, verifies the single
// legacy-deployment delete invocation, and parses the generated kubeconfigs
// with clientcmd.LoadFromFile to verify RFC 3986 URL formatting and schema validity.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/client-go/tools/clientcmd"

	"sigs.k8s.io/yaml"
)

const expectedKubectlLog = "--kubeconfig=/etc/hosted-kubernetes/kubeconfig -n=openshift-network-operator delete --ignore-not-found=true deployment network-operator\n"

// TestRewriteConfigInitContainer verifies that the rewrite-config init container
// removes the legacy network-operator deployment and writes valid management and
// hosted kubeconfig files with properly formatted server URLs.
func TestRewriteConfigInitContainer(t *testing.T) {
	// Read and parse the deployment manifest
	deploymentYAML, err := os.ReadFile("../assets/cluster-network-operator/deployment.yaml")
	if err != nil {
		t.Fatalf("failed to read deployment.yaml: %v", err)
	}

	var deployment appsv1.Deployment
	if err := yaml.Unmarshal(deploymentYAML, &deployment); err != nil {
		t.Fatalf("failed to parse deployment YAML: %v", err)
	}

	script := extractRewriteConfigScript(t, &deployment)
	if script == "" {
		t.Fatal("could not find rewrite-config init container script")
	}

	tests := []struct {
		name           string
		host           string
		port           string
		expectedServer string
	}{
		{
			name:           "When KUBERNETES_SERVICE_HOST is IPv4 it should format URL without brackets",
			host:           "172.29.0.1",
			port:           "443",
			expectedServer: "https://172.29.0.1:443",
		},
		{
			name:           "When KUBERNETES_SERVICE_HOST is private IPv4 it should format URL without brackets",
			host:           "10.0.0.1",
			port:           "443",
			expectedServer: "https://10.0.0.1:443",
		},
		{
			name:           "When KUBERNETES_SERVICE_HOST is IPv6 loopback it should format URL with brackets",
			host:           "::1",
			port:           "443",
			expectedServer: "https://[::1]:443",
		},
		{
			name:           "When KUBERNETES_SERVICE_HOST is IPv6 ULA it should format URL with brackets",
			host:           "fd00::1",
			port:           "443",
			expectedServer: "https://[fd00::1]:443",
		},
		{
			name:           "When KUBERNETES_SERVICE_HOST is full IPv6 it should format URL with brackets",
			host:           "2001:db8::1",
			port:           "443",
			expectedServer: "https://[2001:db8::1]:443",
		},
		{
			name:           "When KUBERNETES_SERVICE_HOST is IPv6 mapped IPv4 it should format URL with brackets",
			host:           "::ffff:192.0.2.1",
			port:           "443",
			expectedServer: "https://[::ffff:192.0.2.1]:443",
		},
		{
			name:           "When KUBERNETES_SERVICE_HOST is hostname it should format URL without brackets",
			host:           "kubernetes.default.svc",
			port:           "443",
			expectedServer: "https://kubernetes.default.svc:443",
		},
		{
			name:           "When KUBERNETES_SERVICE_HOST is hostname with subdomain it should format URL without brackets",
			host:           "api.example.com",
			port:           "6443",
			expectedServer: "https://api.example.com:6443",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			tmpDir := t.TempDir()
			kubectlLog := filepath.Join(tmpDir, "kubectl.log")
			configsDir := filepath.Join(tmpDir, "configs")
			g.Expect(os.MkdirAll(configsDir, 0o755)).To(Succeed())

			nsFile := filepath.Join(tmpDir, "namespace")
			g.Expect(os.WriteFile(nsFile, []byte("clusters-test"), 0o600)).To(Succeed())

			testScript := buildTestScript(script, kubectlLog)

			cmd := exec.CommandContext(t.Context(), "bash", "-c", testScript)
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"),
				"CONFIGS_DIR=" + configsDir,
				"SA_NAMESPACE_FILE=" + nsFile,
				"KUBERNETES_SERVICE_HOST=" + tt.host,
				"KUBERNETES_SERVICE_PORT=" + tt.port,
				"KUBE_APISERVER_SERVICE_PORT=6443",
			}

			output, err := cmd.CombinedOutput()
			g.Expect(err).ToNot(HaveOccurred(), "script output:\n%s", string(output))

			actualLog, err := os.ReadFile(kubectlLog)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(string(actualLog)).To(Equal(expectedKubectlLog))

			mgmtPath := filepath.Join(configsDir, "management")
			mgmtInfo, err := os.Stat(mgmtPath)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(mgmtInfo.Mode().Perm()).To(Equal(os.FileMode(0o600)))

			mgmtCfg, err := clientcmd.LoadFromFile(mgmtPath)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(mgmtCfg.CurrentContext).To(Equal("default"))
			g.Expect(mgmtCfg.Clusters).To(HaveKey("default"))
			g.Expect(mgmtCfg.Clusters["default"].Server).To(Equal(tt.expectedServer))
			g.Expect(mgmtCfg.Clusters["default"].CertificateAuthority).To(Equal("/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"))
			g.Expect(mgmtCfg.AuthInfos).To(HaveKey("admin"))
			g.Expect(mgmtCfg.AuthInfos["admin"].TokenFile).To(Equal("/var/run/secrets/kubernetes.io/serviceaccount/token"))
			g.Expect(mgmtCfg.Contexts).To(HaveKey("default"))
			g.Expect(mgmtCfg.Contexts["default"].Cluster).To(Equal("default"))
			g.Expect(mgmtCfg.Contexts["default"].AuthInfo).To(Equal("admin"))
			g.Expect(mgmtCfg.Contexts["default"].Namespace).To(Equal("clusters-test"))

			hostedPath := filepath.Join(configsDir, "hosted")
			hostedInfo, err := os.Stat(hostedPath)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(hostedInfo.Mode().Perm()).To(Equal(os.FileMode(0o600)))

			hostedCfg, err := clientcmd.LoadFromFile(hostedPath)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(hostedCfg.CurrentContext).To(Equal("default"))
			g.Expect(hostedCfg.Clusters).To(HaveKey("default"))
			g.Expect(hostedCfg.Clusters["default"].Server).To(Equal("https://kube-apiserver:6443"))
			g.Expect(hostedCfg.Clusters["default"].CertificateAuthority).To(Equal("/etc/certificate/ca/ca.crt"))
			g.Expect(hostedCfg.AuthInfos).To(HaveKey("admin"))
			g.Expect(hostedCfg.AuthInfos["admin"].TokenFile).To(Equal("/var/run/secrets/kubernetes.io/hosted/token"))
			g.Expect(hostedCfg.Contexts).To(HaveKey("default"))
			g.Expect(hostedCfg.Contexts["default"].Cluster).To(Equal("default"))
			g.Expect(hostedCfg.Contexts["default"].AuthInfo).To(Equal("admin"))
			g.Expect(hostedCfg.Contexts["default"].Namespace).To(Equal("openshift-network-operator"))
		})
	}
}

// extractRewriteConfigScript finds the rewrite-config init container and
// returns the shell script from its args.
func extractRewriteConfigScript(t *testing.T, deployment *appsv1.Deployment) string {
	t.Helper()
	for _, container := range deployment.Spec.Template.Spec.InitContainers {
		if container.Name == "rewrite-config" {
			for _, arg := range container.Args {
				if strings.Contains(arg, "KUBERNETES_SERVICE_HOST") {
					return arg
				}
			}
		}
	}
	return ""
}

// buildTestScript prepends a mock function for kubectl to the script.
func buildTestScript(script, kubectlLog string) string {
	mocks := `
kubectl() { echo "$@" >> "` + kubectlLog + `"; }
`
	return mocks + script
}
