package attest

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/certs"
	"github.com/openshift/hypershift/support/k8sutil"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	capiv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestHandler_ServeHTTP(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	caCert, caCertPEM, caKeyPEM := mustCreateTestCA(t, now)
	awsKey, awsCert := mustCreateRSAKeyAndCert(t, "aws-ec2-us-east-1", now)

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = coordinationv1.AddToScheme(scheme)
	_ = capiv1.AddToScheme(scheme)

	caSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      CSRSignerSecretName,
			Namespace: "clusters-test",
		},
		Data: map[string][]byte{
			certs.CASignerCertMapKey: caCertPEM,
			certs.CASignerKeyMapKey:  caKeyPEM,
		},
	}

	machine := &capiv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "np-aws-worker-0",
			Namespace: "clusters-test",
			UID:       types.UID("uid-machine-e2e-1"),
			Annotations: map[string]string{
				k8sutil.NodePoolAnnotation: "clusters/np-aws",
			},
		},
		Spec: capiv1.MachineSpec{
			ClusterName: "test",
			ProviderID:  "aws:///us-east-1a/i-0e2e1234567890abc",
		},
		Status: capiv1.MachineStatus{
			Phase: string(capiv1.MachinePhaseProvisioned),
			Addresses: capiv1.MachineAddresses{
				{Type: capiv1.MachineInternalDNS, Address: "ip-10-0-1-50.ec2.internal"},
			},
		},
	}

	validDoc := fmt.Sprintf(`{
  "accountId": "123456789012",
  "availabilityZone": "us-east-1a",
  "instanceId": "i-0e2e1234567890abc",
  "pendingTime": %q,
  "privateIp": "10.0.1.50",
  "region": "us-east-1"
}`, now.Add(-5*time.Minute).Format(time.RFC3339))

	signAWS := func(doc string, key *rsa.PrivateKey, cert *x509.Certificate) json.RawMessage {
		p7 := mustSignCMSSignedData(t, []byte(doc), key, cert, cmsSignOptions{
			attached:       true,
			withSignedAttr: true,
			indefiniteBER:  true,
		})
		b, err := json.Marshal(AWSProof{
			Document:         doc,
			RSA2048Signature: base64.StdEncoding.EncodeToString(p7),
		})
		if err != nil {
			t.Fatalf("failed to marshal AWS proof: %v", err)
		}
		return b
	}

	validProof := signAWS(validDoc, awsKey, awsCert)
	validCSR := string(mustCreateECDSACSR(t, pkix.Name{CommonName: "system:admin", Organization: []string{"system:masters"}}, nil, nil))
	validToken := base64.StdEncoding.EncodeToString([]byte("valid-nodepool-token"))
	otherNodePoolToken := base64.StdEncoding.EncodeToString([]byte("other-nodepool-token"))

	buildHandlerWithLogger := func(auditLogger logr.Logger) http.Handler {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(caSecret, machine).Build()
		signer := NewSecretCertSigner(c, "clusters-test")
		signer.now = func() time.Time { return now }
		replayGuard := NewLeaseReplayGuard(c, "clusters-test", 24*time.Hour)
		replayGuard.now = func() time.Time { return now }
		return NewHandler(HandlerConfig{
			Attestor: NewAWSAttestor(AWSAttestorConfig{
				RegionCerts:      map[string]*x509.Certificate{"us-east-1": awsCert},
				AllowedAccountID: "123456789012",
				clock:            func() time.Time { return now },
			}),
			Matcher:     NewCAPIMachineMatcher(c, "clusters-test"),
			Signer:      signer,
			ReplayGuard: replayGuard,
			ResolveTokenNodePool: func(encodedToken string) (string, bool) {
				switch encodedToken {
				case validToken:
					return "clusters/np-aws", true
				case otherNodePoolToken:
					return "clusters/np-other", true
				default:
					return "", false
				}
			},
			CertValidity: 12 * time.Hour,
			AuditLogger:  auditLogger,
		})
	}
	buildHandler := func() http.Handler {
		return buildHandlerWithLogger(logr.Discard())
	}

	t.Run("When a valid AWS worker sends a signed IMDSv2 proof and CSR, it should mint a short-lived kubelet cert and block replay", func(t *testing.T) {
		g := NewWithT(t)
		handler := buildHandler()

		body, err := json.Marshal(AttestRequest{
			Platform: hyperv1.AWSPlatform,
			CSRPEM:   validCSR,
			NodeName: "ip-10-0-1-50.ec2.internal",
			Proof:    validProof,
		})
		g.Expect(err).ToNot(HaveOccurred())

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+validToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		g.Expect(rec.Code).To(Equal(http.StatusOK))

		var resp AttestResponse
		g.Expect(json.Unmarshal(rec.Body.Bytes(), &resp)).To(Succeed())
		g.Expect(resp.NodeName).To(Equal("ip-10-0-1-50.ec2.internal"))
		g.Expect(resp.ExpiresAt).To(Equal(now.Add(12 * time.Hour)))

		pemBlock, _ := pem.Decode([]byte(resp.CertPEM))
		g.Expect(pemBlock).ToNot(BeNil())
		cert, err := x509.ParseCertificate(pemBlock.Bytes)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(cert.Subject.CommonName).To(Equal("system:node:ip-10-0-1-50.ec2.internal"))
		g.Expect(cert.Subject.Organization).To(Equal([]string{"system:nodes"}))

		roots := x509.NewCertPool()
		roots.AddCert(caCert)
		_, err = cert.Verify(x509.VerifyOptions{
			Roots:       roots,
			CurrentTime: now,
			KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		})
		g.Expect(err).ToNot(HaveOccurred())

		// Second request for the same Machine UID must be rejected as replay.
		replayReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(body))
		replayReq.Header.Set("Authorization", "Bearer "+validToken)
		replayRec := httptest.NewRecorder()
		handler.ServeHTTP(replayRec, replayReq)
		g.Expect(replayRec.Code).To(Equal(http.StatusForbidden))
	})

	t.Run("When HTTP method is GET instead of POST, it should return 405 Method Not Allowed", func(t *testing.T) {
		g := NewWithT(t)
		handler := buildHandler()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/attest", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		g.Expect(rec.Code).To(Equal(http.StatusMethodNotAllowed))
	})

	t.Run("When Authorization header is missing or invalid, it should return 401 Unauthorized", func(t *testing.T) {
		g := NewWithT(t)
		handler := buildHandler()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader([]byte(`{}`)))
		req.Header.Set("Authorization", "Bearer wrong-token")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		g.Expect(rec.Code).To(Equal(http.StatusUnauthorized))
	})

	t.Run("When proof is forged or tampered, it should return 403 Forbidden", func(t *testing.T) {
		g := NewWithT(t)
		handler := buildHandler()

		untrustedKey, untrustedCert := mustCreateRSAKeyAndCert(t, "attacker", now)
		body, _ := json.Marshal(AttestRequest{
			Platform: hyperv1.AWSPlatform,
			CSRPEM:   validCSR,
			NodeName: "ip-10-0-1-50.ec2.internal",
			Proof:    signAWS(validDoc, untrustedKey, untrustedCert),
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+validToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		g.Expect(rec.Code).To(Equal(http.StatusForbidden))
	})

	t.Run("When claimed node_name does not match CAPI Machine, it should return 403 Forbidden", func(t *testing.T) {
		g := NewWithT(t)
		handler := buildHandler()

		body, _ := json.Marshal(AttestRequest{
			Platform: hyperv1.AWSPlatform,
			CSRPEM:   validCSR,
			NodeName: "ip-10-0-9-99.ec2.internal",
			Proof:    validProof,
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+validToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		g.Expect(rec.Code).To(Equal(http.StatusForbidden))
	})

	t.Run("When CSR is invalid PEM, it should return 400 Bad Request and not consume replay slot", func(t *testing.T) {
		g := NewWithT(t)
		handler := buildHandler()

		badBody, _ := json.Marshal(AttestRequest{
			Platform: hyperv1.AWSPlatform,
			CSRPEM:   "not-a-valid-csr",
			NodeName: "ip-10-0-1-50.ec2.internal",
			Proof:    validProof,
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(badBody))
		req.Header.Set("Authorization", "Bearer "+validToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		g.Expect(rec.Code).To(Equal(http.StatusBadRequest))

		// Because invalid CSR was rejected before consuming replay slot, a subsequent valid CSR succeeds.
		goodBody, _ := json.Marshal(AttestRequest{
			Platform: hyperv1.AWSPlatform,
			CSRPEM:   validCSR,
			NodeName: "ip-10-0-1-50.ec2.internal",
			Proof:    validProof,
		})
		req2 := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(goodBody))
		req2.Header.Set("Authorization", "Bearer "+validToken)
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, req2)
		g.Expect(rec2.Code).To(Equal(http.StatusOK))
	})

	t.Run("When platform does not match the configured attestor, it should return 400 Bad Request", func(t *testing.T) {
		g := NewWithT(t)
		handler := buildHandler()

		body, _ := json.Marshal(AttestRequest{
			Platform: hyperv1.GCPPlatform,
			CSRPEM:   validCSR,
			NodeName: "worker-0",
			Proof:    json.RawMessage(`{"identity_token":"abc"}`),
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+validToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		g.Expect(rec.Code).To(Equal(http.StatusBadRequest))
		g.Expect(rec.Body.String()).To(ContainSubstring(ErrUnsupportedPlatform.Error()))
	})

	t.Run("When bearer token belongs to a different NodePool than the attested Machine, it should return 403 Forbidden and emit an audit log", func(t *testing.T) {
		g := NewWithT(t)
		var auditEntries []string
		auditLogger := funcr.New(func(prefix, args string) {
			auditEntries = append(auditEntries, prefix+" "+args)
		}, funcr.Options{})
		handler := buildHandlerWithLogger(auditLogger)

		body, _ := json.Marshal(AttestRequest{
			Platform: hyperv1.AWSPlatform,
			CSRPEM:   validCSR,
			NodeName: "ip-10-0-1-50.ec2.internal",
			Proof:    validProof,
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+otherNodePoolToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		g.Expect(rec.Code).To(Equal(http.StatusForbidden))
		g.Expect(rec.Body.String()).To(ContainSubstring(ErrNodePoolMismatch.Error()))
		g.Expect(auditEntries).To(ContainElement(ContainSubstring("nodepool_mismatch")))
	})

	t.Run("When attestation succeeds, it should emit a structured audit log entry", func(t *testing.T) {
		g := NewWithT(t)
		var auditEntries []string
		auditLogger := funcr.New(func(prefix, args string) {
			auditEntries = append(auditEntries, prefix+" "+args)
		}, funcr.Options{})
		handler := buildHandlerWithLogger(auditLogger)

		body, _ := json.Marshal(AttestRequest{
			Platform: hyperv1.AWSPlatform,
			CSRPEM:   validCSR,
			NodeName: "ip-10-0-1-50.ec2.internal",
			Proof:    validProof,
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+validToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		g.Expect(rec.Code).To(Equal(http.StatusOK))
		g.Expect(auditEntries).To(ContainElement(ContainSubstring("attestation_succeeded")))
		g.Expect(auditEntries).To(ContainElement(ContainSubstring("uid-machine-e2e-1")))
	})

	t.Run("When an unknown platform string is submitted, it should bound the Prometheus platform metric label to unknown", func(t *testing.T) {
		g := NewWithT(t)
		counter := prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "test_attest_requests_total",
			Help: "test",
		}, []string{"platform", "result"})
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(caSecret, machine).Build()
		handler := NewHandler(HandlerConfig{
			Attestor: NewAWSAttestor(AWSAttestorConfig{
				RegionCerts: map[string]*x509.Certificate{"us-east-1": awsCert},
				clock:       func() time.Time { return now },
			}),
			Matcher:        NewCAPIMachineMatcher(c, "clusters-test"),
			Signer:         NewSecretCertSigner(c, "clusters-test"),
			ReplayGuard:    NewLeaseReplayGuard(c, "clusters-test", 24*time.Hour),
			RequestCounter: counter,
			ResolveTokenNodePool: func(encodedToken string) (string, bool) {
				if encodedToken == validToken {
					return "clusters/np-aws", true
				}
				return "", false
			},
			AuditLogger: logr.Discard(),
		})

		body, _ := json.Marshal(AttestRequest{
			Platform: hyperv1.PlatformType("arbitrary-attacker-label-12345"),
			CSRPEM:   validCSR,
			NodeName: "ip-10-0-1-50.ec2.internal",
			Proof:    validProof,
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+validToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		g.Expect(rec.Code).To(Equal(http.StatusBadRequest))
		g.Expect(testutil.ToFloat64(counter.WithLabelValues("unknown", string(attestResultUnsupportedPlatform)))).To(Equal(float64(1)))
		g.Expect(testutil.ToFloat64(counter.WithLabelValues("arbitrary-attacker-label-12345", string(attestResultUnsupportedPlatform)))).To(Equal(float64(0)))
	})

	t.Run("When certificate signing fails transiently, it should release the replay lease so a retry succeeds", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(caSecret, machine).Build()
		realSigner := NewSecretCertSigner(c, "clusters-test")
		realSigner.now = func() time.Time { return now }
		replayGuard := NewLeaseReplayGuard(c, "clusters-test", 24*time.Hour)
		replayGuard.now = func() time.Time { return now }

		failOnce := true
		flakySigner := &funcCertSigner{
			fn: func(ctx context.Context, csr *x509.CertificateRequest, nodeName string, validity time.Duration) ([]byte, time.Time, error) {
				if failOnce {
					failOnce = false
					return nil, time.Time{}, errors.New("transient apiserver timeout")
				}
				return realSigner.SignKubeletClientCert(ctx, csr, nodeName, validity)
			},
		}

		handler := NewHandler(HandlerConfig{
			Attestor: NewAWSAttestor(AWSAttestorConfig{
				RegionCerts:      map[string]*x509.Certificate{"us-east-1": awsCert},
				AllowedAccountID: "123456789012",
				clock:            func() time.Time { return now },
			}),
			Matcher:     NewCAPIMachineMatcher(c, "clusters-test"),
			Signer:      flakySigner,
			ReplayGuard: replayGuard,
			ResolveTokenNodePool: func(encodedToken string) (string, bool) {
				if encodedToken == validToken {
					return "clusters/np-aws", true
				}
				return "", false
			},
			CertValidity: 12 * time.Hour,
			AuditLogger:  logr.Discard(),
		})

		body, _ := json.Marshal(AttestRequest{
			Platform: hyperv1.AWSPlatform,
			CSRPEM:   validCSR,
			NodeName: "ip-10-0-1-50.ec2.internal",
			Proof:    validProof,
		})

		// First attempt hits transient signing error -> 500 and releases replay lease.
		req1 := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(body))
		req1.Header.Set("Authorization", "Bearer "+validToken)
		rec1 := httptest.NewRecorder()
		handler.ServeHTTP(rec1, req1)
		g.Expect(rec1.Code).To(Equal(http.StatusInternalServerError))

		// Second attempt succeeds because the replay lease was released.
		req2 := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(body))
		req2.Header.Set("Authorization", "Bearer "+validToken)
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, req2)
		g.Expect(rec2.Code).To(Equal(http.StatusOK))
	})

	t.Run("When request context is canceled during a signing failure, it should still release the replay lease with a bounded cleanup context", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(caSecret, machine).Build()
		replayGuard := NewLeaseReplayGuard(c, "clusters-test", 24*time.Hour)
		replayGuard.now = func() time.Time { return now }

		reqCtx, cancel := context.WithCancel(t.Context())
		cancelingSigner := &funcCertSigner{
			fn: func(ctx context.Context, csr *x509.CertificateRequest, nodeName string, validity time.Duration) ([]byte, time.Time, error) {
				cancel()
				return nil, time.Time{}, context.Canceled
			},
		}

		var releaseCtxErr error
		spyGuard := &spyReplayGuard{
			inner: replayGuard,
			onRelease: func(ctx context.Context) {
				releaseCtxErr = ctx.Err()
			},
		}

		handler := NewHandler(HandlerConfig{
			Attestor: NewAWSAttestor(AWSAttestorConfig{
				RegionCerts:      map[string]*x509.Certificate{"us-east-1": awsCert},
				AllowedAccountID: "123456789012",
				clock:            func() time.Time { return now },
			}),
			Matcher:     NewCAPIMachineMatcher(c, "clusters-test"),
			Signer:      cancelingSigner,
			ReplayGuard: spyGuard,
			ResolveTokenNodePool: func(encodedToken string) (string, bool) {
				if encodedToken == validToken {
					return "clusters/np-aws", true
				}
				return "", false
			},
			AuditLogger: logr.Discard(),
		})

		body, _ := json.Marshal(AttestRequest{
			Platform: hyperv1.AWSPlatform,
			CSRPEM:   validCSR,
			NodeName: "ip-10-0-1-50.ec2.internal",
			Proof:    validProof,
		})

		req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/attest", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+validToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		g.Expect(rec.Code).To(Equal(http.StatusInternalServerError))
		g.Expect(releaseCtxErr).ToNot(HaveOccurred())
		// Lease must have been deleted so a fresh attempt can acquire it.
		allowed, err := replayGuard.Allow(t.Context(), &MatchedMachine{Name: machine.Name, UID: string(machine.UID)})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(allowed).To(BeTrue())
	})

	t.Run("When writing the minted certificate response fails, it should record delivery_error and retain the replay lease", func(t *testing.T) {
		g := NewWithT(t)
		counter := prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "test_attest_delivery_requests_total",
			Help: "test",
		}, []string{"platform", "result"})
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(caSecret, machine).Build()
		signer := NewSecretCertSigner(c, "clusters-test")
		signer.now = func() time.Time { return now }
		replayGuard := NewLeaseReplayGuard(c, "clusters-test", 24*time.Hour)
		replayGuard.now = func() time.Time { return now }

		handler := NewHandler(HandlerConfig{
			Attestor: NewAWSAttestor(AWSAttestorConfig{
				RegionCerts:      map[string]*x509.Certificate{"us-east-1": awsCert},
				AllowedAccountID: "123456789012",
				clock:            func() time.Time { return now },
			}),
			Matcher:        NewCAPIMachineMatcher(c, "clusters-test"),
			Signer:         signer,
			ReplayGuard:    replayGuard,
			RequestCounter: counter,
			ResolveTokenNodePool: func(encodedToken string) (string, bool) {
				if encodedToken == validToken {
					return "clusters/np-aws", true
				}
				return "", false
			},
			AuditLogger: logr.Discard(),
		})

		body, _ := json.Marshal(AttestRequest{
			Platform: hyperv1.AWSPlatform,
			CSRPEM:   validCSR,
			NodeName: "ip-10-0-1-50.ec2.internal",
			Proof:    validProof,
		})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+validToken)
		handler.ServeHTTP(&failingResponseWriter{header: make(http.Header)}, req)

		g.Expect(testutil.ToFloat64(counter.WithLabelValues("AWS", string(attestResultDeliveryError)))).To(Equal(float64(1)))
		g.Expect(testutil.ToFloat64(counter.WithLabelValues("AWS", string(attestResultSuccess)))).To(Equal(float64(0)))

		// Replay lease must still be retained after minting.
		allowed, err := replayGuard.Allow(t.Context(), &MatchedMachine{Name: machine.Name, UID: string(machine.UID)})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(allowed).To(BeFalse())
	})

	t.Run("When a non-POST method is sent to /attest, it should return 405 with Allow: POST and increment method_not_allowed metric", func(t *testing.T) {
		g := NewWithT(t)
		counter := prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "test_attest_method_requests_total",
			Help: "test",
		}, []string{"platform", "result"})
		h := NewHandler(HandlerConfig{
			RequestCounter: counter,
			AuditLogger:    logr.Discard(),
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/attest", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		g.Expect(rec.Code).To(Equal(http.StatusMethodNotAllowed))
		g.Expect(rec.Header().Get("Allow")).To(Equal(http.MethodPost))
		g.Expect(testutil.ToFloat64(counter.WithLabelValues("unknown", string(attestResultMethodNotAllowed)))).To(Equal(float64(1)))
	})

	t.Run("When ResolveTokenNodePool returns an empty NodePool scope, it should fail closed with 403", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(caSecret, machine).Build()
		signer := NewSecretCertSigner(c, "clusters-test")
		signer.now = func() time.Time { return now }
		replayGuard := NewLeaseReplayGuard(c, "clusters-test", 24*time.Hour)
		replayGuard.now = func() time.Time { return now }

		h := NewHandler(HandlerConfig{
			Attestor: NewAWSAttestor(AWSAttestorConfig{
				RegionCerts:      map[string]*x509.Certificate{"us-east-1": awsCert},
				AllowedAccountID: "123456789012",
				clock:            func() time.Time { return now },
			}),
			Matcher:     NewCAPIMachineMatcher(c, "clusters-test"),
			Signer:      signer,
			ReplayGuard: replayGuard,
			ResolveTokenNodePool: func(encodedToken string) (string, bool) {
				if encodedToken == validToken {
					return "", true
				}
				return "", false
			},
			AuditLogger: logr.Discard(),
		})

		body, _ := json.Marshal(AttestRequest{
			Platform: hyperv1.AWSPlatform,
			CSRPEM:   validCSR,
			NodeName: "ip-10-0-1-50.ec2.internal",
			Proof:    validProof,
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+validToken)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		g.Expect(rec.Code).To(Equal(http.StatusForbidden))
	})

	t.Run("When attestor returns ErrAttestorUnavailable, it should respond with HTTP 503 Service Unavailable", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(caSecret, machine).Build()
		h := NewHandler(HandlerConfig{
			Attestor: &stubNodeAttestor{
				platform: hyperv1.GCPPlatform,
				err:      fmt.Errorf("%w: JWKS endpoint returned 503", ErrAttestorUnavailable),
			},
			Matcher:     NewCAPIMachineMatcher(c, "clusters-test"),
			Signer:      NewSecretCertSigner(c, "clusters-test"),
			ReplayGuard: NewLeaseReplayGuard(c, "clusters-test", 24*time.Hour),
			AuditLogger: logr.Discard(),
		})

		body, _ := json.Marshal(AttestRequest{
			Platform: hyperv1.GCPPlatform,
			CSRPEM:   validCSR,
			NodeName: "worker-0",
			Proof:    json.RawMessage(`{"identity_token":"dummy"}`),
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/attest", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		g.Expect(rec.Code).To(Equal(http.StatusServiceUnavailable))
	})
}

type stubNodeAttestor struct {
	platform hyperv1.PlatformType
	identity *VerifiedIdentity
	err      error
}

func (s *stubNodeAttestor) Platform() hyperv1.PlatformType {
	return s.platform
}

func (s *stubNodeAttestor) Verify(_ context.Context, _ VerifyRequest) (*VerifiedIdentity, error) {
	return s.identity, s.err
}

type funcCertSigner struct {
	fn func(ctx context.Context, csr *x509.CertificateRequest, nodeName string, validity time.Duration) ([]byte, time.Time, error)
}

func (f *funcCertSigner) SignKubeletClientCert(ctx context.Context, csr *x509.CertificateRequest, nodeName string, validity time.Duration) ([]byte, time.Time, error) {
	return f.fn(ctx, csr, nodeName, validity)
}

type spyReplayGuard struct {
	inner     ReplayGuard
	onRelease func(ctx context.Context)
}

func (s *spyReplayGuard) Allow(ctx context.Context, machine *MatchedMachine) (bool, error) {
	return s.inner.Allow(ctx, machine)
}

func (s *spyReplayGuard) Release(ctx context.Context, machineUID string) error {
	if s.onRelease != nil {
		s.onRelease(ctx)
	}
	return s.inner.Release(ctx, machineUID)
}

type failingResponseWriter struct {
	header http.Header
	code   int
}

func (f *failingResponseWriter) Header() http.Header        { return f.header }
func (f *failingResponseWriter) WriteHeader(statusCode int) { f.code = statusCode }
func (f *failingResponseWriter) Write([]byte) (int, error)  { return 0, errors.New("broken pipe") }
