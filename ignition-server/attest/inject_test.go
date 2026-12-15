package attest

import (
	"encoding/base64"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/util"

	"k8s.io/utils/ptr"

	ignitionapi "github.com/coreos/ignition/v2/config/v3_2/types"
)

func TestInjectAttestation(t *testing.T) {
	basePayload, err := json.Marshal(ignitionapi.Config{
		Ignition: ignitionapi.Ignition{Version: "3.2.0"},
		Storage: ignitionapi.Storage{
			Files: []ignitionapi.File{
				{
					Node: ignitionapi.Node{Path: "/etc/kubernetes/existing.conf"},
				},
			},
		},
		Systemd: ignitionapi.Systemd{
			Units: []ignitionapi.Unit{
				{
					Name:    "kubelet.service",
					Enabled: ptr.To(true),
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("failed to marshal base ignition payload: %v", err)
	}

	validCACert := []byte("-----BEGIN CERTIFICATE-----\nMIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8A\n-----END CERTIFICATE-----\n")

	tests := []struct {
		name      string
		payload   []byte
		cfg       InjectionConfig
		expectErr string
		verify    func(g Gomega, out []byte)
	}{
		{
			name:    "When given a valid Ignition payload and AWS config, it should inject systemd unit, script, CA cert, and env file while preserving existing entries",
			payload: basePayload,
			cfg: InjectionConfig{
				AttestURL:   "https://ignition.cluster.example.com/attest",
				Audience:    "https://hypershift.openshift.io/attest/cluster-123",
				CACertPEM:   validCACert,
				BearerToken: "dGVzdC10b2tlbg==",
				Platform:    hyperv1.AWSPlatform,
			},
			verify: func(g Gomega, out []byte) {
				g.Expect(util.SanitizeIgnitionPayload(out)).To(Succeed())

				var cfg ignitionapi.Config
				g.Expect(json.Unmarshal(out, &cfg)).To(Succeed())

				// Existing files and units preserved
				fileMap := map[string]ignitionapi.File{}
				for _, f := range cfg.Storage.Files {
					fileMap[f.Path] = f
				}
				g.Expect(fileMap).To(HaveKey("/etc/kubernetes/existing.conf"))
				g.Expect(fileMap).To(HaveKey(AttestationCACertPath))
				g.Expect(fileMap).To(HaveKey(AttestationEnvPath))
				g.Expect(fileMap).To(HaveKey(AttestationScriptPath))

				// Verify CA cert contents decoded from data URI
				caFile := fileMap[AttestationCACertPath]
				g.Expect(caFile.Mode).To(Equal(ptr.To(0644)))
				g.Expect(decodeDataURI(g, *caFile.Contents.Source)).To(Equal(string(validCACert)))

				// Verify env file permissions & contents
				envFile := fileMap[AttestationEnvPath]
				g.Expect(envFile.Mode).To(Equal(ptr.To(0600)))
				envContent := decodeDataURI(g, *envFile.Contents.Source)
				g.Expect(envContent).To(ContainSubstring("ATTEST_URL='https://ignition.cluster.example.com/attest'"))
				g.Expect(envContent).To(ContainSubstring("ATTEST_AUDIENCE='https://hypershift.openshift.io/attest/cluster-123'"))
				g.Expect(envContent).To(ContainSubstring("ATTEST_PLATFORM='AWS'"))
				g.Expect(envContent).To(ContainSubstring("ATTEST_BEARER_TOKEN='dGVzdC10b2tlbg=='"))

				// Verify script is executable, handles fail-open fallback and bounded retries, resolves node name like kubelet, and scopes to AWS/GCP
				scriptFile := fileMap[AttestationScriptPath]
				g.Expect(scriptFile.Mode).To(Equal(ptr.To(0755)))
				scriptContent := decodeDataURI(g, *scriptFile.Contents.Source)
				g.Expect(scriptContent).To(ContainSubstring("/var/lib/kubelet/pki/kubelet-client-current.pem"))
				g.Expect(scriptContent).To(ContainSubstring("/var/lib/kubelet/kubeconfig"))
				g.Expect(scriptContent).To(ContainSubstring("/etc/kubernetes/node.env"))
				g.Expect(scriptContent).To(ContainSubstring("/etc/kubernetes/kubelet-env"))
				g.Expect(scriptContent).To(ContainSubstring("KUBELET_NODE_NAME"))
				g.Expect(scriptContent).ToNot(ContainSubstring("hostname -f"))
				g.Expect(scriptContent).To(ContainSubstring("ATTEST_AUDIENCE"))
				g.Expect(scriptContent).To(ContainSubstring("MAX_ATTEMPTS"))
				g.Expect(scriptContent).To(ContainSubstring(`-w '%{http_code}')" || HTTP_CODE="000"`))
				g.Expect(scriptContent).ToNot(ContainSubstring("Azure)"))
				g.Expect(scriptContent).To(ContainSubstring("rm -f"))

				// Verify systemd unit waits for firstboot pivot, kubelet dependencies, and hostname units before kubelet
				unitMap := map[string]ignitionapi.Unit{}
				for _, u := range cfg.Systemd.Units {
					unitMap[u.Name] = u
				}
				g.Expect(unitMap).To(HaveKey("kubelet.service"))
				g.Expect(unitMap).To(HaveKey(AttestationUnitName))
				attestUnit := unitMap[AttestationUnitName]
				g.Expect(attestUnit.Enabled).To(Equal(ptr.To(true)))
				g.Expect(attestUnit.Contents).ToNot(BeNil())
				g.Expect(*attestUnit.Contents).To(ContainSubstring("After=network-online.target NetworkManager-wait-online.service firstboot-osupdate.target kubelet-dependencies.target aws-kubelet-nodename.service gcp-hostname.service"))
				g.Expect(*attestUnit.Contents).To(ContainSubstring("ConditionPathExists=!/etc/ignition-machine-config-encapsulated.json"))
				g.Expect(*attestUnit.Contents).To(ContainSubstring("ConditionPathExists=!/var/lib/kubelet/pki/kubelet-client-current.pem"))
				g.Expect(*attestUnit.Contents).To(ContainSubstring("Before=kubelet.service"))
				g.Expect(*attestUnit.Contents).To(ContainSubstring("ExecStart=" + AttestationScriptPath))
			},
		},
		{
			name:    "When called twice on the same payload, it should be idempotent without duplicating files or units",
			payload: basePayload,
			cfg: InjectionConfig{
				AttestURL:   "https://ignition.cluster.example.com/attest",
				CACertPEM:   validCACert,
				BearerToken: "dGVzdC10b2tlbg==",
				Platform:    hyperv1.GCPPlatform,
			},
			verify: func(g Gomega, out []byte) {
				secondOut, err := InjectAttestation(out, InjectionConfig{
					AttestURL:   "https://ignition.cluster.example.com/attest",
					CACertPEM:   validCACert,
					BearerToken: "bmV3LXRva2Vu",
					Platform:    hyperv1.GCPPlatform,
				})
				g.Expect(err).ToNot(HaveOccurred())

				var cfg ignitionapi.Config
				g.Expect(json.Unmarshal(secondOut, &cfg)).To(Succeed())

				unitCount := 0
				for _, u := range cfg.Systemd.Units {
					if u.Name == AttestationUnitName {
						unitCount++
					}
				}
				g.Expect(unitCount).To(Equal(1))

				envCount := 0
				for _, f := range cfg.Storage.Files {
					if f.Path == AttestationEnvPath {
						envCount++
						g.Expect(decodeDataURI(g, *f.Contents.Source)).To(ContainSubstring("ATTEST_BEARER_TOKEN='bmV3LXRva2Vu'"))
					}
				}
				g.Expect(envCount).To(Equal(1))
			},
		},
		{
			name:    "When HTTPSProxy and NoProxy are configured, it should write proxy env vars and keep metadata fetches direct",
			payload: basePayload,
			cfg: InjectionConfig{
				AttestURL:   "https://ignition.cluster.example.com/attest",
				Audience:    "https://hypershift.openshift.io/attest/cluster-123",
				CACertPEM:   validCACert,
				BearerToken: "dGVzdC10b2tlbg==",
				Platform:    hyperv1.AWSPlatform,
				HTTPSProxy:  "http://proxy.corp.example.com:3128",
				NoProxy:     "127.0.0.1,localhost,.local,169.254.169.254",
			},
			verify: func(g Gomega, out []byte) {
				var cfg ignitionapi.Config
				g.Expect(json.Unmarshal(out, &cfg)).To(Succeed())

				fileMap := map[string]ignitionapi.File{}
				for _, f := range cfg.Storage.Files {
					fileMap[f.Path] = f
				}
				envContent := decodeDataURI(g, *fileMap[AttestationEnvPath].Contents.Source)
				g.Expect(envContent).To(ContainSubstring("ATTEST_HTTPS_PROXY='http://proxy.corp.example.com:3128'"))
				g.Expect(envContent).To(ContainSubstring("ATTEST_NO_PROXY='127.0.0.1,localhost,.local,169.254.169.254'"))
			},
		},
		{
			name:      "When AttestURL is empty, it should return an error",
			payload:   basePayload,
			cfg:       InjectionConfig{CACertPEM: validCACert, Platform: hyperv1.AWSPlatform},
			expectErr: "attest URL is required",
		},
		{
			name:      "When CACertPEM is empty, it should return an error",
			payload:   basePayload,
			cfg:       InjectionConfig{AttestURL: "https://ign.example.com/attest", Platform: hyperv1.AWSPlatform},
			expectErr: "CA cert PEM is required",
		},
		{
			name:      "When Platform is empty, it should return an error",
			payload:   basePayload,
			cfg:       InjectionConfig{AttestURL: "https://ign.example.com/attest", CACertPEM: validCACert},
			expectErr: "platform is required",
		},
		{
			name:    "When payload is invalid JSON, it should return an error",
			payload: []byte("not-json"),
			cfg: InjectionConfig{
				AttestURL: "https://ign.example.com/attest",
				CACertPEM: validCACert,
				Platform:  hyperv1.AWSPlatform,
			},
			expectErr: "failed to unmarshal ignition payload",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			out, err := InjectAttestation(tc.payload, tc.cfg)
			if tc.expectErr != "" {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(tc.expectErr))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			tc.verify(g, out)
		})
	}
}

func TestRenderedAttestationScriptSyntax(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found in PATH")
	}

	g := NewWithT(t)
	cmd := exec.CommandContext(t.Context(), bashPath, "-n")
	cmd.Stdin = strings.NewReader(renderedAttestationScript)
	out, err := cmd.CombinedOutput()
	g.Expect(err).ToNot(HaveOccurred(), "bash -n failed: %s", string(out))

	// Ensure credentials stay out of process arguments, curl calls have bounded deadlines,
	// and CURRENT_PEM is published only after KUBELET_KUBECONFIG is moved into place.
	g.Expect(renderedAttestationScript).ToNot(ContainSubstring(`-H "Authorization: Bearer`))
	g.Expect(renderedAttestationScript).To(ContainSubstring(`-K "${CURL_CFG}"`))
	g.Expect(renderedAttestationScript).To(ContainSubstring(`--data-binary "@${REQ_FILE}"`))
	g.Expect(renderedAttestationScript).To(ContainSubstring(`--connect-timeout 5 --max-time 10`))
	g.Expect(renderedAttestationScript).To(ContainSubstring(`curl -fsS --noproxy '*' --connect-timeout 3 --max-time 5 -X PUT "http://169.254.169.254/latest/api/token"`))
	g.Expect(renderedAttestationScript).To(ContainSubstring(`curl -fsS --noproxy '*' --connect-timeout 3 --max-time 5 -H "Metadata-Flavor: Google" "http://metadata.google.internal/`))
	g.Expect(renderedAttestationScript).To(ContainSubstring(`HTTPS_PROXY="${ATTEST_HTTPS_PROXY:-${HTTPS_PROXY:-}}" https_proxy="${ATTEST_HTTPS_PROXY:-${https_proxy:-}}" NO_PROXY="${ATTEST_NO_PROXY:-${NO_PROXY:-}}" no_proxy="${ATTEST_NO_PROXY:-${no_proxy:-}}"`))
	mvIdx := strings.Index(renderedAttestationScript, `mv "${KUBELET_KUBECONFIG}.tmp" "${KUBELET_KUBECONFIG}"`)
	symlinkIdx := strings.Index(renderedAttestationScript, `ln -sfn "${TARGET_PEM}" "${CURRENT_PEM}"`)
	g.Expect(mvIdx).To(BeNumerically(">=", 0))
	g.Expect(symlinkIdx).To(BeNumerically(">=", 0))
	g.Expect(mvIdx).To(BeNumerically("<", symlinkIdx))
}

func decodeDataURI(g Gomega, uri string) string {
	const prefix = "data:text/plain;base64,"
	g.Expect(strings.HasPrefix(uri, prefix)).To(BeTrue(), "expected base64 data URI, got %q", uri)
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(uri, prefix))
	g.Expect(err).ToNot(HaveOccurred())
	return string(raw)
}
