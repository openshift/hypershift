package etcd

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
)

const (
	etcdInitTestSnapshot  = "synthetic-etcd-snapshot"
	etcdInitTestSignature = "synthetic-signature-value"
	etcdInitTestXMLError  = `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`
)

// etcdInitTestCA is a synthetic root CA used only by TestEtcdInitScript. It is built with the standard
// library so that the test does not depend on helpers that differ between release branches.
type etcdInitTestCA struct {
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
	pem  []byte
}

// newEtcdInitTestCertificate creates a certificate from template, self-signed when parent is nil.
func newEtcdInitTestCertificate(t *testing.T, template, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatalf("failed to generate serial number: %v", err)
	}
	template.SerialNumber = serial
	template.NotBefore = time.Now().Add(-time.Minute)
	template.NotAfter = time.Now().Add(time.Hour)
	template.BasicConstraintsValid = true
	if parent == nil {
		parent, parentKey = template, key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatalf("failed to create certificate %s: %v", template.Subject.CommonName, err)
	}
	return key, der
}

func newEtcdInitTestCA(t *testing.T, commonName string) etcdInitTestCA {
	t.Helper()
	key, der := newEtcdInitTestCertificate(t, &x509.Certificate{
		Subject:  pkix.Name{CommonName: commonName},
		IsCA:     true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
	}, nil, nil)
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("failed to parse CA %s: %v", commonName, err)
	}
	return etcdInitTestCA{key: key, cert: cert, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// newEtcdInitTestServer starts a loopback HTTPS server whose serving certificate is signed by the given CA.
func newEtcdInitTestServer(t *testing.T, ca etcdInitTestCA, handler http.Handler) *httptest.Server {
	t.Helper()
	key, der := newEtcdInitTestCertificate(t, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "localhost"},
		DNSNames:    []string{"localhost"},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, ca.cert, ca.key)
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	// Rejected handshakes are expected in negative cases; keep them out of the test log.
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

// TestEtcdInitScript runs the embedded etcd-init.sh against disposable loopback HTTPS endpoints that use
// synthetic certificates. It covers which CA bundles curl trusts, the restore URL checks, and the existing
// S3 XML error and already-restored paths. TLS verification is never disabled.
func TestEtcdInitScript(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	// Production runs the script with /bin/sh, which is bash in the etcd image; the script uses bash
	// indirection, so run it with bash in POSIX mode.
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is required to run etcd-init.sh")
	}
	curlPath, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("curl is required to run etcd-init.sh")
	}

	baseDir := t.TempDir()
	if strings.ContainsAny(baseDir, " \t\n*?[") {
		t.Skipf("temporary directory %q contains characters that the path substitution does not support", baseDir)
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/snapshot.db",
			r.URL.Path == "/presigned.db" && r.URL.Query().Get("X-Amz-Signature") == etcdInitTestSignature:
			_, _ = io.WriteString(w, etcdInitTestSnapshot)
		default:
			// S3 returns an XML document for missing objects and expired or invalid presigned URLs.
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, etcdInitTestXMLError)
		}
	})

	imageCA := newEtcdInitTestCA(t, "synthetic-image-root")
	privateCA := newEtcdInitTestCA(t, "synthetic-private-root")
	unrelatedCA := newEtcdInitTestCA(t, "synthetic-unrelated-root")
	imageServer := newEtcdInitTestServer(t, imageCA, handler)
	privateServer := newEtcdInitTestServer(t, privateCA, handler)
	unrelatedServer := newEtcdInitTestServer(t, unrelatedCA, handler)

	writeFile := func(name string, data []byte, mode os.FileMode) string {
		p := filepath.Join(baseDir, name)
		g.Expect(os.WriteFile(p, data, mode)).To(Succeed())
		return p
	}
	withoutTrailingNewline := func(data []byte) []byte { return []byte(strings.TrimRight(string(data), "\n")) }
	// The synthetic image bundle deliberately has no trailing newline to cover bundle concatenation.
	imageCAFile := writeFile("image-ca-bundle.crt", withoutTrailingNewline(imageCA.pem), 0o644)
	privateCAFile := writeFile("trusted-ca-bundle.crt", privateCA.pem, 0o644)
	// The control-plane-operator joins additionalTrustBundle and proxy trustedCA without a separator, so a
	// first bundle without a trailing newline leaves "-----END CERTIFICATE----------BEGIN CERTIFICATE-----".
	joinedCAFile := writeFile("joined-ca-bundle.crt", append(withoutTrailingNewline(privateCA.pem), unrelatedCA.pem...), 0o644)
	emptyCAFile := writeFile("empty-ca-bundle.crt", nil, 0o644)
	malformedCAFile := writeFile("malformed-ca-bundle.crt", []byte("-----BEGIN CERTIFICATE-----\nnot-a-certificate\n-----END CERTIFICATE-----\n"), 0o644)
	missingFile := filepath.Join(baseDir, "does-not-exist.crt")

	g.Expect(os.Mkdir(filepath.Join(baseDir, "bin"), 0o755)).To(Succeed())
	fakeEtcdutl := writeFile("bin/etcdutl", []byte(`#!/bin/sh
set -e
case "$1 $2" in
"snapshot status") echo "fake etcdutl snapshot status" ;;
"snapshot restore")
  data_dir=""
  for arg in "$@"; do
    case "${arg}" in --data-dir=*) data_dir="${arg#--data-dir=}" ;; esac
  done
  mkdir -p "${data_dir}/member"
  cp "$3" "${data_dir}/member/snapshot.db"
  ;;
*) echo "unexpected etcdutl arguments" >&2; exit 1 ;;
esac
`), 0o755)
	g.Expect(os.Mkdir(filepath.Join(baseDir, "fake-curl-bin"), 0o755)).To(Succeed())
	writeFile("fake-curl-bin/curl", []byte("#!/bin/sh\ntouch \"${ETCD_INIT_TEST_DIR}/curl-invoked\"\nexit 99\n"), 0o755)

	// Redirect every path the script touches into a per-case directory.
	substitutions := []string{
		"/var/lib", "${ETCD_INIT_TEST_DIR}/var/lib",
		"/tmp/", "${ETCD_INIT_TEST_DIR}/tmp/",
		"/usr/bin/etcdutl", fakeEtcdutl,
		"/usr/bin/etcdctl", "${ETCD_INIT_TEST_DIR}/no-etcdctl",
		"/etc/pki/tls/certs/ca-bundle.crt", "${ETCD_INIT_TEST_IMAGE_CA}",
		"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", "${ETCD_INIT_TEST_IMAGE_CA_FALLBACK}",
	}
	for i := 0; i < len(substitutions); i += 2 {
		g.Expect(etcdInitScript).To(ContainSubstring(substitutions[i]), "substituted path is no longer used by etcd-init.sh")
	}
	script := strings.NewReplacer(substitutions...).Replace(etcdInitScript)

	t.Run("When the script is inspected, it should keep TLS verification, proxy handling and S3 error handling unchanged", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		insecureFlag := regexp.MustCompile(`(^|\s)(--insecure|-[A-Za-z]*k[A-Za-z]*)(\s|$)`)
		for _, line := range strings.Split(etcdInitScript, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "curl ") {
				continue
			}
			g.Expect(insecureFlag.MatchString(line)).To(BeFalse(), "curl must keep TLS verification: %s", line)
			for _, flag := range []string{"--proxy", "--noproxy", "--fail"} {
				g.Expect(line).NotTo(ContainSubstring(flag))
			}
		}
		g.Expect(etcdInitScript).NotTo(ContainSubstring("set -x"))
		g.Expect(etcdInitScript).To(ContainSubstring(`head -c 5 /tmp/snapshot | grep -q '<?xml' && cat /tmp/snapshot && exit 1`))
	})

	const (
		infoCombined     = "INFO: downloading the snapshot with the image CA bundle and the hosted control plane trusted CA bundle"
		warnImageDefault = "WARNING: the hosted control plane trusted CA bundle is missing or empty; downloading the snapshot with the image default CA bundle"
		errNoImageCA     = "ERROR: the image CA bundle was not found; cannot combine it with the hosted control plane trusted CA bundle"
		errScheme        = "set a presigned https:// URL"
	)

	testCases := []struct {
		name string
		url  string
		// trustedCAFile is the value of ETCD_INIT_TRUSTED_CA_FILE; empty means the variable is unset,
		// as when neither additionalTrustBundle nor proxy trustedCA is configured.
		trustedCAFile string
		// imageCAFile and imageCAFallbackFile replace the two image CA bundle paths in the script.
		imageCAFile         string
		imageCAFallbackFile string
		existingData        bool
		// fakeCurl replaces curl with a stub so the test can assert that curl is never called.
		fakeCurl       bool
		expectSuccess  bool
		expectRestored bool
		expectOutput   []string
		forbidOutput   []string
	}{
		{
			name:           "When no trusted CA bundle is configured, it should download from an endpoint trusted by the image default CA bundle",
			url:            imageServer.URL + "/snapshot.db",
			expectSuccess:  true,
			expectRestored: true,
			forbidOutput:   []string{"INFO: downloading", "WARNING:"},
		},
		{
			name: "When no trusted CA bundle is configured, it should reject an endpoint signed by a private CA",
			url:  privateServer.URL + "/snapshot.db",
		},
		{
			name:           "When the trusted CA bundle contains the private CA, it should download from the private endpoint",
			url:            privateServer.URL + "/snapshot.db",
			trustedCAFile:  privateCAFile,
			expectSuccess:  true,
			expectRestored: true,
			expectOutput:   []string{infoCombined},
		},
		{
			name:           "When the trusted CA bundle contains the private CA, it should still trust endpoints signed by the image CA bundle",
			url:            imageServer.URL + "/snapshot.db",
			trustedCAFile:  privateCAFile,
			expectSuccess:  true,
			expectRestored: true,
			expectOutput:   []string{infoCombined},
		},
		{
			name:          "When the trusted CA bundle contains the private CA, it should still reject an endpoint signed by an unrelated CA",
			url:           unrelatedServer.URL + "/snapshot.db",
			trustedCAFile: privateCAFile,
			expectOutput:  []string{infoCombined},
		},
		{
			name:           "When the trusted CA bundle joins certificates without a newline, it should trust the private endpoint",
			url:            privateServer.URL + "/snapshot.db",
			trustedCAFile:  joinedCAFile,
			expectSuccess:  true,
			expectRestored: true,
			expectOutput:   []string{infoCombined},
		},
		{
			name:           "When the trusted CA bundle joins certificates without a newline, it should still trust endpoints signed by the image CA bundle",
			url:            imageServer.URL + "/snapshot.db",
			trustedCAFile:  joinedCAFile,
			expectSuccess:  true,
			expectRestored: true,
			expectOutput:   []string{infoCombined},
		},
		{
			name:                "When only the fallback image CA bundle path exists, it should combine it with the trusted CA bundle",
			url:                 imageServer.URL + "/snapshot.db",
			trustedCAFile:       privateCAFile,
			imageCAFile:         missingFile,
			imageCAFallbackFile: imageCAFile,
			expectSuccess:       true,
			expectRestored:      true,
			expectOutput:        []string{infoCombined},
		},
		{
			name:                "When the trusted CA bundle is set but no image CA bundle exists, it should fail before downloading instead of trusting only the trusted CA bundle",
			url:                 privateServer.URL + "/snapshot.db",
			trustedCAFile:       privateCAFile,
			imageCAFile:         missingFile,
			imageCAFallbackFile: missingFile,
			fakeCurl:            true,
			expectOutput:        []string{errNoImageCA},
		},
		{
			name:           "When the trusted CA bundle file is empty, it should warn and download with the image default CA bundle",
			url:            imageServer.URL + "/snapshot.db",
			trustedCAFile:  emptyCAFile,
			expectSuccess:  true,
			expectRestored: true,
			expectOutput:   []string{warnImageDefault},
		},
		{
			name:          "When the trusted CA bundle file is empty, it should not trust an endpoint signed by a private CA",
			url:           privateServer.URL + "/snapshot.db",
			trustedCAFile: emptyCAFile,
			expectOutput:  []string{warnImageDefault},
		},
		{
			name:           "When the trusted CA bundle file is missing, it should warn and download with the image default CA bundle",
			url:            imageServer.URL + "/snapshot.db",
			trustedCAFile:  missingFile,
			expectSuccess:  true,
			expectRestored: true,
			expectOutput:   []string{warnImageDefault},
		},
		{
			name:          "When the trusted CA bundle contains a malformed certificate, it should fail closed without restoring even for an endpoint trusted by the image CA bundle",
			url:           imageServer.URL + "/snapshot.db",
			trustedCAFile: malformedCAFile,
			expectOutput:  []string{infoCombined},
		},
		{
			name:         "When the restore URL uses the s3 scheme, it should fail before calling curl without logging the URL",
			url:          "s3://synthetic-bucket/backups/etcd-snapshot.db?X-Amz-Signature=" + etcdInitTestSignature,
			fakeCurl:     true,
			expectOutput: []string{"scheme s3 is not supported", errScheme},
			forbidOutput: []string{"synthetic-bucket", "backups", etcdInitTestSignature},
		},
		{
			name:          "When the restore URL uses the s3 scheme and a trusted CA bundle is configured, it should fail before building the CA bundle",
			url:           "s3://synthetic-bucket/backups/etcd-snapshot.db",
			trustedCAFile: privateCAFile,
			fakeCurl:      true,
			expectOutput:  []string{"scheme s3 is not supported", errScheme},
			forbidOutput:  []string{"synthetic-bucket", infoCombined},
		},
		{
			name:         "When the restore URL uses another scheme, it should fail before calling curl without logging the URL",
			url:          "http://synthetic-host.invalid/synthetic-path?token=" + etcdInitTestSignature,
			fakeCurl:     true,
			expectOutput: []string{"scheme is not supported", errScheme},
			forbidOutput: []string{"synthetic-host", "synthetic-path", etcdInitTestSignature},
		},
		{
			name:           "When the restore URL is a presigned URL with a query string, it should download without logging the query",
			url:            privateServer.URL + "/presigned.db?X-Amz-Signature=" + etcdInitTestSignature,
			trustedCAFile:  privateCAFile,
			expectSuccess:  true,
			expectRestored: true,
			forbidOutput:   []string{etcdInitTestSignature, "presigned.db"},
		},
		{
			name:          "When the endpoint returns an S3 XML error, it should print the error and fail without restoring",
			url:           privateServer.URL + "/missing.db",
			trustedCAFile: privateCAFile,
			expectOutput:  []string{"<Code>AccessDenied</Code>"},
		},
		{
			name:          "When the data directory is not empty, it should skip the restore without calling curl",
			url:           "s3://synthetic-bucket/backups/etcd-snapshot.db",
			trustedCAFile: privateCAFile,
			existingData:  true,
			fakeCurl:      true,
			expectSuccess: true,
			expectOutput:  []string{"/var/lib/data not empty, not restoring snapshot"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			caseDir, err := os.MkdirTemp(baseDir, "case-")
			g.Expect(err).NotTo(HaveOccurred())
			homeDir := filepath.Join(caseDir, "home")
			for _, dir := range []string{homeDir, filepath.Join(caseDir, "tmp")} {
				g.Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
			}
			existingDataFile := filepath.Join(caseDir, "var", "lib", "data", "existing-member")
			if tc.existingData {
				g.Expect(os.MkdirAll(filepath.Dir(existingDataFile), 0o700)).To(Succeed())
				g.Expect(os.WriteFile(existingDataFile, []byte("existing"), 0o600)).To(Succeed())
			}

			imagePath, imageFallbackPath := imageCAFile, missingFile
			if tc.imageCAFile != "" {
				imagePath, imageFallbackPath = tc.imageCAFile, tc.imageCAFallbackFile
			}
			pathDirs := []string{filepath.Join(baseDir, "bin"), filepath.Dir(curlPath), "/usr/bin", "/bin"}
			if tc.fakeCurl {
				pathDirs = append([]string{filepath.Join(baseDir, "fake-curl-bin")}, pathDirs...)
			}
			// A minimal environment keeps proxies, curlrc files and host trust settings out of the test.
			// CURL_CA_BUNDLE stands in for the image default CA bundle that curl uses without --cacert.
			env := []string{
				"PATH=" + strings.Join(pathDirs, ":"),
				"HOME=" + homeDir,
				"CURL_HOME=" + homeDir,
				"CURL_CA_BUNDLE=" + imageCAFile,
				"ETCD_INIT_TEST_DIR=" + caseDir,
				"ETCD_INIT_TEST_IMAGE_CA=" + imagePath,
				"ETCD_INIT_TEST_IMAGE_CA_FALLBACK=" + imageFallbackPath,
				"RESTORE_URL_ETCD=" + tc.url,
				"HOSTNAME=etcd-0",
				"HCP_NAMESPACE=test-hcp-namespace",
				"ETCD_INITIAL_CLUSTER=etcd-0=https://etcd-0.etcd-discovery.test-hcp-namespace.svc:2380",
			}
			if tc.trustedCAFile != "" {
				env = append(env, "ETCD_INIT_TRUSTED_CA_FILE="+tc.trustedCAFile)
			}

			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, bashPath, "--posix", "-ce", script)
			cmd.Env = env
			// Stop waiting for output from child processes, such as curl, that outlive the timeout.
			cmd.WaitDelay = 5 * time.Second
			out, err := cmd.CombinedOutput()
			output := string(out)

			if tc.expectSuccess {
				g.Expect(err).NotTo(HaveOccurred(), output)
			} else {
				var exitErr *exec.ExitError
				g.Expect(errors.As(err, &exitErr)).To(BeTrue(), "expected a non-zero exit, got %v: %s", err, output)
			}
			for _, s := range tc.expectOutput {
				g.Expect(output).To(ContainSubstring(s))
			}
			for _, s := range tc.forbidOutput {
				g.Expect(output).NotTo(ContainSubstring(s))
			}

			restoredSnapshot := filepath.Join(caseDir, "var", "lib", "data", "member", "snapshot.db")
			if tc.expectRestored {
				g.Expect(os.ReadFile(restoredSnapshot)).To(Equal([]byte(etcdInitTestSnapshot)))
			} else {
				g.Expect(restoredSnapshot).NotTo(BeAnExistingFile())
			}
			if tc.existingData {
				g.Expect(existingDataFile).To(BeAnExistingFile())
			}
			if tc.fakeCurl {
				g.Expect(filepath.Join(caseDir, "curl-invoked")).NotTo(BeAnExistingFile(), "curl must not be called")
			}
			leftovers, err := filepath.Glob(filepath.Join(caseDir, "tmp", "etcd-init-ca.*"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(leftovers).To(BeEmpty(), "the combined CA bundle directory must be removed")
		})
	}
}
