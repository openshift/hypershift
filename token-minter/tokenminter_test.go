package tokenminter

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/oidc"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/spf13/pflag"
)

func TestNewStartCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		test func(t *testing.T, g Gomega)
	}{
		{
			name: "When token-minter command is created, it should have 'token-minter' as use",
			test: func(t *testing.T, g Gomega) {
				cmd := NewStartCommand()
				g.Expect(cmd.Use).To(Equal("token-minter"))
			},
		},
		{
			name: "When token-minter command is created, it should register exactly the expected flags",
			test: func(t *testing.T, g Gomega) {
				cmd := NewStartCommand()
				var flagNames []string
				cmd.Flags().VisitAll(func(f *pflag.Flag) {
					flagNames = append(flagNames, f.Name)
				})
				sort.Strings(flagNames)
				expectedFlags := []string{
					"bootstrap-issuer-url",
					"bootstrap-signing-key-secret-name",
					"bootstrap-signing-key-secret-namespace",
					"kubeconfig",
					"kubeconfig-secret-name",
					"kubeconfig-secret-namespace",
					"oneshot",
					"service-account-name",
					"service-account-namespace",
					"token-audience",
					"token-file",
				}
				g.Expect(flagNames).To(Equal(expectedFlags))
			},
		},
		{
			name: "When token-minter command is created, it should default service-account-namespace to kube-system",
			test: func(t *testing.T, g Gomega) {
				cmd := NewStartCommand()
				f := cmd.Flag("service-account-namespace")
				g.Expect(f).NotTo(BeNil())
				g.Expect(f.DefValue).To(Equal("kube-system"))
			},
		},
		{
			name: "When token-minter command is created, it should default token-audience to openshift",
			test: func(t *testing.T, g Gomega) {
				cmd := NewStartCommand()
				f := cmd.Flag("token-audience")
				g.Expect(f).NotTo(BeNil())
				g.Expect(f.DefValue).To(Equal("openshift"))
			},
		},
		{
			name: "When token-minter command is created, it should default token-file to /var/run/secrets/openshift/serviceaccount/token",
			test: func(t *testing.T, g Gomega) {
				cmd := NewStartCommand()
				f := cmd.Flag("token-file")
				g.Expect(f).NotTo(BeNil())
				g.Expect(f.DefValue).To(Equal("/var/run/secrets/openshift/serviceaccount/token"))
			},
		},
		{
			name: "When token-minter command is created, it should default kubeconfig to /etc/kubernetes/kubeconfig",
			test: func(t *testing.T, g Gomega) {
				cmd := NewStartCommand()
				f := cmd.Flag("kubeconfig")
				g.Expect(f).NotTo(BeNil())
				g.Expect(f.DefValue).To(Equal("/etc/kubernetes/kubeconfig"))
			},
		},
		{
			name: "When token-minter command is created, it should mark service-account-namespace as required",
			test: func(t *testing.T, g Gomega) {
				cmd := NewStartCommand()
				f := cmd.Flag("service-account-namespace")
				g.Expect(f).NotTo(BeNil())
				g.Expect(f.Annotations).To(HaveKey("cobra_annotation_bash_completion_one_required_flag"))
			},
		},
		{
			name: "When token-minter command is created, it should mark service-account-name as required",
			test: func(t *testing.T, g Gomega) {
				cmd := NewStartCommand()
				f := cmd.Flag("service-account-name")
				g.Expect(f).NotTo(BeNil())
				g.Expect(f.Annotations).To(HaveKey("cobra_annotation_bash_completion_one_required_flag"))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			tt.test(t, g)
		})
	}
}

func TestRenewDurationFromExpiration(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		test func(t *testing.T, g Gomega)
	}{
		{
			name: "When expiration is 100 seconds from now, it should return approximately 80 seconds",
			test: func(t *testing.T, g Gomega) {
				expiration := metav1.NewTime(time.Now().Add(100 * time.Second))
				result := renewDurationFromExpiration(expiration)
				g.Expect(result).To(BeNumerically("~", 80*time.Second, 1*time.Second))
			},
		},
		{
			name: "When expiration is in the past, it should return a negative duration",
			test: func(t *testing.T, g Gomega) {
				expiration := metav1.NewTime(time.Now().Add(-100 * time.Second))
				result := renewDurationFromExpiration(expiration)
				g.Expect(result).To(BeNumerically("<", 0))
			},
		},
		{
			name: "When expiration is exactly now, it should return zero",
			test: func(t *testing.T, g Gomega) {
				expiration := metav1.NewTime(time.Now())
				result := renewDurationFromExpiration(expiration)
				g.Expect(result).To(BeNumerically("~", 0, 1*time.Second))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			tt.test(t, g)
		})
	}
}

func TestValidateBootstrapOptions(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		opts        options
		wantEnabled bool
		wantErr     bool
	}{
		{
			name:        "When no bootstrap flags are set, it should disable offline bootstrap",
			opts:        options{},
			wantEnabled: false,
			wantErr:     false,
		},
		{
			name: "When all bootstrap flags are set, it should enable offline bootstrap",
			opts: options{
				bootstrapSigningKeySecretName:      "sa-signing-key",
				bootstrapSigningKeySecretNamespace: "clusters-test",
				bootstrapIssuerURL:                 "https://oidc.example.com/cluster-id",
			},
			wantEnabled: true,
			wantErr:     false,
		},
		{
			name: "When only signing key secret name is set, it should return an error",
			opts: options{
				bootstrapSigningKeySecretName: "sa-signing-key",
			},
			wantErr: true,
		},
		{
			name: "When issuer URL is missing, it should return an error",
			opts: options{
				bootstrapSigningKeySecretName:      "sa-signing-key",
				bootstrapSigningKeySecretNamespace: "clusters-test",
			},
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)

			enabled, err := tc.opts.validateBootstrapOptions()
			if tc.wantErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(enabled).To(Equal(tc.wantEnabled))
			}
		})
	}
}

func TestSignBootstrapJWT(t *testing.T) {
	t.Parallel()

	t.Run("When signing with PKCS1 RSA key, it should match OIDC JWKS kid and verify signature", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		privKey, err := certs.PrivateKey()
		g.Expect(err).NotTo(HaveOccurred())
		privPEM := certs.PrivateKeyToPem(privKey)
		pubPEM, err := certs.PublicKeyToPem(&privKey.PublicKey)
		g.Expect(err).NotTo(HaveOccurred())

		issuer := "https://oidc.example.com/test-cluster"
		jwksReader, err := oidc.GenerateJWKSDocument(oidc.OIDCGeneratorParams{
			IssuerURL: issuer,
			PubKey:    pubPEM,
		})
		g.Expect(err).NotTo(HaveOccurred())
		jwksBytes, err := io.ReadAll(jwksReader)
		g.Expect(err).NotTo(HaveOccurred())

		var jwks oidc.KeyResponse
		g.Expect(json.Unmarshal(jwksBytes, &jwks)).To(Succeed())
		g.Expect(jwks.Keys).To(HaveLen(1))

		now := time.Unix(1700000000, 0)
		ttl := time.Hour
		token, exp, err := signBootstrapJWT(privPEM, issuer, "kube-system", "capa-controller-manager", "openshift", now, ttl)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(exp).To(Equal(now.Add(ttl)))

		parts := strings.Split(token, ".")
		g.Expect(parts).To(HaveLen(3))

		headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
		g.Expect(err).NotTo(HaveOccurred())
		var header map[string]string
		g.Expect(json.Unmarshal(headerBytes, &header)).To(Succeed())
		g.Expect(header["alg"]).To(Equal("RS256"))
		g.Expect(header["typ"]).To(Equal("JWT"))
		g.Expect(header["kid"]).To(Equal(jwks.Keys[0].KeyID))

		claimsBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
		g.Expect(err).NotTo(HaveOccurred())
		var claims map[string]any
		g.Expect(json.Unmarshal(claimsBytes, &claims)).To(Succeed())
		g.Expect(claims["iss"]).To(Equal(issuer))
		g.Expect(claims["sub"]).To(Equal("system:serviceaccount:kube-system:capa-controller-manager"))
		g.Expect(claims["aud"]).To(Equal([]any{"openshift"}))
		g.Expect(claims["iat"]).To(BeNumerically("==", now.Unix()))
		g.Expect(claims["nbf"]).To(BeNumerically("==", now.Unix()))
		g.Expect(claims["exp"]).To(BeNumerically("==", now.Add(ttl).Unix()))

		// Verify RS256 signature using the public key from the JWKS document.
		sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
		g.Expect(err).NotTo(HaveOccurred())
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		jwksPubKey, ok := jwks.Keys[0].Key.(*rsa.PublicKey)
		g.Expect(ok).To(BeTrue())
		g.Expect(rsa.VerifyPKCS1v15(jwksPubKey, crypto.SHA256, digest[:], sigBytes)).To(Succeed())
	})

	t.Run("When signing with PKCS8 RSA key, it should produce a valid 3-part JWT", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		privKey, err := certs.PrivateKey()
		g.Expect(err).NotTo(HaveOccurred())
		pkcs8Bytes, err := x509.MarshalPKCS8PrivateKey(privKey)
		g.Expect(err).NotTo(HaveOccurred())
		pkcs8PEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8Bytes})

		token, _, err := signBootstrapJWT(pkcs8PEM, "https://issuer.example.com", "kube-system", "capi-provider", "openshift", time.Now(), time.Hour)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.Split(token, ".")).To(HaveLen(3))
	})
}

func TestWriteTokenFileAtomic(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)

	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "token")

	g.Expect(writeTokenFileAtomic(tokenPath, "first-token")).To(Succeed())
	data, err := os.ReadFile(tokenPath)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(string(data)).To(Equal("first-token"))

	info, err := os.Stat(tokenPath)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o644)))

	g.Expect(writeTokenFileAtomic(tokenPath, "second-token")).To(Succeed())
	data, err = os.ReadFile(tokenPath)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(string(data)).To(Equal("second-token"))

	entries, err := os.ReadDir(dir)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(entries).To(HaveLen(1), "should not leave temporary files behind")
}

func TestMinter_MintOnce(t *testing.T) {
	t.Parallel()

	privKey, err := certs.PrivateKey()
	if err != nil {
		t.Fatalf("failed to generate test key: %v", err)
	}
	privPEM := certs.PrivateKeyToPem(privKey)

	t.Run("When KAS is unreachable and bootstrap is enabled, it should mint a bootstrap token and later upgrade to KAS token", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		tokenPath := filepath.Join(t.TempDir(), "token")
		currentTime := time.Unix(1700000000, 0)
		kasReady := false
		bootstrapFetches := 0

		var fetchedKeyBuf []byte
		m := &minter{
			opts: options{
				serviceAccountNamespace:            "kube-system",
				serviceAccountName:                 "capa-controller-manager",
				tokenAudience:                      "openshift",
				tokenFile:                          tokenPath,
				bootstrapSigningKeySecretName:      "sa-signing-key",
				bootstrapSigningKeySecretNamespace: "clusters-test",
				bootstrapIssuerURL:                 "https://oidc.example.com/cluster",
			},
			now:          func() time.Time { return currentTime },
			bootstrapTTL: time.Hour,
			mintFromKAS: func(_ context.Context) (string, metav1.Time, error) {
				if !kasReady {
					return "", metav1.Time{}, errors.New("connection refused")
				}
				return "kas-minted-token", metav1.NewTime(currentTime.Add(time.Hour)), nil
			},
			fetchSigningKeySecret: func(_ context.Context) (*corev1.Secret, error) {
				bootstrapFetches++
				fetchedKeyBuf = slices.Clone(privPEM)
				return &corev1.Secret{
					Data: map[string][]byte{
						serviceSignerPrivateKeyKey: fetchedKeyBuf,
					},
				}, nil
			},
		}

		// First attempt: KAS down -> mints bootstrap JWT and schedules retry at ErrorRetryPeriod.
		delay, err := m.mintOnce(t.Context())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(delay).To(Equal(ErrorRetryPeriod))
		g.Expect(bootstrapFetches).To(Equal(1))
		g.Expect(fetchedKeyBuf).To(Equal(make([]byte, len(fetchedKeyBuf))), "signing key PEM bytes should be zeroed after minting")

		firstToken, err := os.ReadFile(tokenPath)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.Split(string(firstToken), ".")).To(HaveLen(3))

		// Second attempt 10s later: KAS still down -> keeps existing fresh bootstrap token without re-fetching secret.
		currentTime = currentTime.Add(10 * time.Second)
		delay, err = m.mintOnce(t.Context())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(delay).To(Equal(ErrorRetryPeriod))
		g.Expect(bootstrapFetches).To(Equal(1))

		// Third attempt past 80% of TTL (50m later) with KAS still down -> refreshes bootstrap token.
		currentTime = currentTime.Add(50 * time.Minute)
		delay, err = m.mintOnce(t.Context())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(delay).To(Equal(ErrorRetryPeriod))
		g.Expect(bootstrapFetches).To(Equal(2))

		// Fourth attempt: KAS becomes ready -> upgrades cleanly to KAS token and sets 80% renewal delay.
		kasReady = true
		delay, err = m.mintOnce(t.Context())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(delay).To(BeNumerically("~", 48*time.Minute, time.Second))

		upgradedToken, err := os.ReadFile(tokenPath)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(string(upgradedToken)).To(Equal("kas-minted-token"))
	})

	t.Run("When KAS is unreachable and bootstrap is disabled, it should return the KAS error", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		tokenPath := filepath.Join(t.TempDir(), "token")
		m := &minter{
			opts: options{
				serviceAccountNamespace: "kube-system",
				serviceAccountName:      "capa-controller-manager",
				tokenAudience:           "openshift",
				tokenFile:               tokenPath,
			},
			now:          time.Now,
			bootstrapTTL: time.Hour,
			mintFromKAS: func(_ context.Context) (string, metav1.Time, error) {
				return "", metav1.Time{}, errors.New("kas unreachable")
			},
		}

		delay, err := m.mintOnce(t.Context())
		g.Expect(err).To(MatchError(ContainSubstring("kas unreachable")))
		g.Expect(delay).To(Equal(ErrorRetryPeriod))
		_, statErr := os.Stat(tokenPath)
		g.Expect(os.IsNotExist(statErr)).To(BeTrue())
	})

	t.Run("When both KAS and bootstrap secret fetch fail, it should return an error wrapping both", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)

		tokenPath := filepath.Join(t.TempDir(), "token")
		m := &minter{
			opts: options{
				serviceAccountNamespace:            "kube-system",
				serviceAccountName:                 "capa-controller-manager",
				tokenAudience:                      "openshift",
				tokenFile:                          tokenPath,
				bootstrapSigningKeySecretName:      "sa-signing-key",
				bootstrapSigningKeySecretNamespace: "clusters-test",
				bootstrapIssuerURL:                 "https://oidc.example.com/cluster",
			},
			now:          time.Now,
			bootstrapTTL: time.Hour,
			mintFromKAS: func(_ context.Context) (string, metav1.Time, error) {
				return "", metav1.Time{}, errors.New("kas down")
			},
			fetchSigningKeySecret: func(_ context.Context) (*corev1.Secret, error) {
				return nil, errors.New("secret not found")
			},
		}

		delay, err := m.mintOnce(t.Context())
		g.Expect(err).To(MatchError(And(ContainSubstring("kas down"), ContainSubstring("secret not found"))))
		g.Expect(delay).To(Equal(BootstrapRetryPeriod))
	})
}
