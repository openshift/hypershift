package cmd

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/ignition-server/attest"
	"github.com/openshift/hypershift/ignition-server/controllers"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ignitionapi "github.com/coreos/ignition/v2/config/v3_2/types"
	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestNewHTTPMux(t *testing.T) {
	basePayload, err := json.Marshal(ignitionapi.Config{
		Ignition: ignitionapi.Ignition{Version: "3.2.0"},
	})
	if err != nil {
		t.Fatalf("failed to marshal base payload: %v", err)
	}

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)

	tokenSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "token-np-1-hash123",
			Namespace:   "clusters-test",
			Annotations: map[string]string{},
		},
	}

	rawToken := "my-secret-nodepool-token"
	encodedToken := base64.StdEncoding.EncodeToString([]byte(rawToken))
	caPEM := []byte("-----BEGIN CERTIFICATE-----\nTESTCA\n-----END CERTIFICATE-----\n")

	makeStore := func() *controllers.ExpiringCache {
		s := controllers.NewPayloadStore()
		s.Set(rawToken, controllers.CacheValue{Payload: basePayload})
		return s
	}

	t.Run("When node attestation is disabled, it should serve raw ignition payload and return 404 for /attest", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tokenSecret.DeepCopy()).Build()
		mux := newHTTPMux(serverMuxConfig{
			Namespace:             "clusters-test",
			Platform:              hyperv1.AWSPlatform,
			Client:                c,
			PayloadStore:          makeStore(),
			EventRecorder:         record.NewFakeRecorder(10),
			EnableNodeAttestation: false,
		})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://ignition.example.com/ignition", nil)
		req.Header.Set("Authorization", "Bearer "+encodedToken)
		req.Header.Set("NodePool", "clusters/np-1")
		req.Header.Set("TargetConfigVersionHash", "hash123")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		g.Expect(rec.Code).To(Equal(http.StatusOK))
		g.Expect(rec.Body.Bytes()).To(Equal(basePayload))

		attestReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://ignition.example.com/attest", bytes.NewReader([]byte(`{}`)))
		attestRec := httptest.NewRecorder()
		mux.ServeHTTP(attestRec, attestReq)
		g.Expect(attestRec.Code).To(Equal(http.StatusNotFound))
	})

	t.Run("When node attestation is enabled, it should inject hypershift-node-attest.service on GET /ignition and route POST /attest", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tokenSecret.DeepCopy()).Build()
		attestCalled := false
		stubAttestHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attestCalled = true
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(attest.AttestResponse{
				CertPEM:   "CERT",
				NodeName:  "worker-0",
				ExpiresAt: time.Now().UTC(),
			})
		})

		mux := newHTTPMux(serverMuxConfig{
			Namespace:             "clusters-test",
			Platform:              hyperv1.AWSPlatform,
			Client:                c,
			PayloadStore:          makeStore(),
			EventRecorder:         record.NewFakeRecorder(10),
			EnableNodeAttestation: true,
			AttestHandler:         stubAttestHandler,
			AttestationAudience:   "https://hypershift.openshift.io/attest/cluster-test",
			CACertProvider: func(_ context.Context) ([]byte, error) {
				return caPEM, nil
			},
		})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://ignition.example.com:443/ignition", nil)
		req.Header.Set("Authorization", "Bearer "+encodedToken)
		req.Header.Set("NodePool", "clusters/np-1")
		req.Header.Set("TargetConfigVersionHash", "hash123")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		g.Expect(rec.Code).To(Equal(http.StatusOK))

		var ign ignitionapi.Config
		g.Expect(json.Unmarshal(rec.Body.Bytes(), &ign)).To(Succeed())
		foundUnit := false
		for _, u := range ign.Systemd.Units {
			if u.Name == attest.AttestationUnitName {
				foundUnit = true
			}
		}
		g.Expect(foundUnit).To(BeTrue(), "expected %s unit to be injected", attest.AttestationUnitName)

		// Verify POST /attest is routed to AttestHandler
		attestReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://ignition.example.com/attest", bytes.NewReader([]byte(`{}`)))
		attestRec := httptest.NewRecorder()
		mux.ServeHTTP(attestRec, attestReq)
		g.Expect(attestRec.Code).To(Equal(http.StatusOK))
		g.Expect(attestCalled).To(BeTrue())
	})

	t.Run("When CA cert lookup fails on GET /ignition, it should fail open and serve the unmodified Ignition payload", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tokenSecret.DeepCopy()).Build()
		mux := newHTTPMux(serverMuxConfig{
			Namespace:             "clusters-test",
			Platform:              hyperv1.AWSPlatform,
			Client:                c,
			PayloadStore:          makeStore(),
			EventRecorder:         record.NewFakeRecorder(10),
			EnableNodeAttestation: true,
			AttestHandler:         http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
			CACertProvider: func(_ context.Context) ([]byte, error) {
				return nil, fmt.Errorf("secret not found")
			},
		})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://ignition.example.com/ignition", nil)
		req.Header.Set("Authorization", "Bearer "+encodedToken)
		req.Header.Set("NodePool", "clusters/np-1")
		req.Header.Set("TargetConfigVersionHash", "hash123")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		g.Expect(rec.Code).To(Equal(http.StatusOK))
		g.Expect(rec.Body.Bytes()).To(Equal(basePayload))
	})

	t.Run("When node attestation is enabled but no AttestHandler is registered for the platform, it should skip injection and return 404 for /attest", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tokenSecret.DeepCopy()).Build()
		mux := newHTTPMux(serverMuxConfig{
			Namespace:             "clusters-test",
			Platform:              hyperv1.KubevirtPlatform,
			Client:                c,
			PayloadStore:          makeStore(),
			EventRecorder:         record.NewFakeRecorder(10),
			EnableNodeAttestation: true,
			AttestHandler:         nil,
			CACertProvider: func(_ context.Context) ([]byte, error) {
				return caPEM, nil
			},
		})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://ignition.example.com/ignition", nil)
		req.Header.Set("Authorization", "Bearer "+encodedToken)
		req.Header.Set("NodePool", "clusters/np-1")
		req.Header.Set("TargetConfigVersionHash", "hash123")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		g.Expect(rec.Code).To(Equal(http.StatusOK))
		g.Expect(rec.Body.Bytes()).To(Equal(basePayload))

		attestReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://ignition.example.com/attest", bytes.NewReader([]byte(`{}`)))
		attestRec := httptest.NewRecorder()
		mux.ServeHTTP(attestRec, attestReq)
		g.Expect(attestRec.Code).To(Equal(http.StatusNotFound))
	})

	t.Run("When HCP configures an HTTPS proxy, GET /ignition should propagate proxy settings into node-attest.env", func(t *testing.T) {
		g := NewWithT(t)
		hcpScheme := runtime.NewScheme()
		_ = corev1.AddToScheme(hcpScheme)
		_ = hyperv1.AddToScheme(hcpScheme)

		hcp := &hyperv1.HostedControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "hcp", Namespace: "clusters-test"},
			Spec: hyperv1.HostedControlPlaneSpec{
				Platform: hyperv1.PlatformSpec{
					Type: hyperv1.AWSPlatform,
					AWS:  &hyperv1.AWSPlatformSpec{Region: "us-east-1"},
				},
				Configuration: &hyperv1.ClusterConfiguration{
					Proxy: &configv1.ProxySpec{
						HTTPSProxy: "http://proxy.corp.example.com:3128",
						NoProxy:    ".corp.internal",
					},
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(hcpScheme).WithObjects(tokenSecret.DeepCopy(), hcp).Build()
		mux := newHTTPMux(serverMuxConfig{
			BaseContext:           t.Context(),
			Namespace:             "clusters-test",
			Platform:              hyperv1.AWSPlatform,
			Client:                c,
			PayloadStore:          makeStore(),
			EventRecorder:         record.NewFakeRecorder(10),
			EnableNodeAttestation: true,
			AttestHandler:         http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
			AttestationAudience:   "https://hypershift.openshift.io/attest/cluster-test",
			CACertProvider:        func(_ context.Context) ([]byte, error) { return caPEM, nil },
			ProxyConfigProvider: func(reqCtx context.Context) (string, string, error) {
				return proxyConfigFromHCP(reqCtx, c, "clusters-test")
			},
		})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://ignition.example.com/ignition", nil)
		req.Header.Set("Authorization", "Bearer "+encodedToken)
		req.Header.Set("NodePool", "clusters/np-1")
		req.Header.Set("TargetConfigVersionHash", "hash123")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		g.Expect(rec.Code).To(Equal(http.StatusOK))
		var ign ignitionapi.Config
		g.Expect(json.Unmarshal(rec.Body.Bytes(), &ign)).To(Succeed())

		var envContent string
		for _, f := range ign.Storage.Files {
			if f.Path == attest.AttestationEnvPath {
				raw, decErr := base64.StdEncoding.DecodeString(strings.TrimPrefix(*f.Contents.Source, "data:text/plain;base64,"))
				g.Expect(decErr).ToNot(HaveOccurred())
				envContent = string(raw)
			}
		}
		g.Expect(envContent).To(ContainSubstring("ATTEST_HTTPS_PROXY='http://proxy.corp.example.com:3128'"))
		g.Expect(envContent).To(ContainSubstring("ATTEST_NO_PROXY='"))
		g.Expect(envContent).To(ContainSubstring(".corp.internal"))
		g.Expect(envContent).To(ContainSubstring("169.254.169.254"))
	})

	t.Run("When writing the Ignition payload fails, it should not emit GetPayload, increment metrics, or mark tokenSecret as reached", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tokenSecret.DeepCopy()).Build()
		recorder := record.NewFakeRecorder(10)
		mux := newHTTPMux(serverMuxConfig{
			BaseContext:   t.Context(),
			Namespace:     "clusters-test",
			Platform:      hyperv1.AWSPlatform,
			Client:        c,
			PayloadStore:  makeStore(),
			EventRecorder: recorder,
		})

		nodePoolHeader := "clusters/np-write-fail"
		beforeMetric := testutil.ToFloat64(getRequestsPerNodePool.WithLabelValues(nodePoolHeader))

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://ignition.example.com/ignition", nil)
		req.Header.Set("Authorization", "Bearer "+encodedToken)
		req.Header.Set("NodePool", nodePoolHeader)
		req.Header.Set("TargetConfigVersionHash", "hash123")
		fw := &failingHTTPResponseWriter{header: make(http.Header)}
		mux.ServeHTTP(fw, req)

		g.Expect(testutil.ToFloat64(getRequestsPerNodePool.WithLabelValues(nodePoolHeader))).To(Equal(beforeMetric))
		g.Expect(recorder.Events).To(BeEmpty())

		updated := &corev1.Secret{}
		g.Expect(c.Get(t.Context(), client.ObjectKey{Namespace: "clusters-test", Name: "token-np-1-hash123"}, updated)).To(Succeed())
		g.Expect(updated.Annotations).ToNot(HaveKey(TokenSecretIgnitionReachedAnnotation))
	})

	t.Run("When client disconnects immediately after payload write, tokenSecret status update should still finish using a detached bounded context", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tokenSecret.DeepCopy()).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return cl.Get(ctx, key, obj, opts...)
			},
			Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return cl.Update(ctx, obj, opts...)
			},
		}).Build()

		reqCtx, cancelReq := context.WithCancel(t.Context())
		var caCtxErr error
		mux := newHTTPMux(serverMuxConfig{
			BaseContext:           t.Context(),
			Namespace:             "clusters-test",
			Platform:              hyperv1.AWSPlatform,
			Client:                c,
			PayloadStore:          makeStore(),
			EventRecorder:         record.NewFakeRecorder(10),
			EnableNodeAttestation: true,
			AttestHandler:         http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
			CACertProvider: func(ctx context.Context) ([]byte, error) {
				caCtxErr = ctx.Err()
				return caPEM, nil
			},
		})

		req := httptest.NewRequestWithContext(reqCtx, http.MethodGet, "https://ignition.example.com/ignition", nil)
		req.Header.Set("Authorization", "Bearer "+encodedToken)
		req.Header.Set("NodePool", "clusters/np-1")
		req.Header.Set("TargetConfigVersionHash", "hash123")
		cw := &cancelOnWriteResponseWriter{
			ResponseRecorder: httptest.NewRecorder(),
			onWrite:          cancelReq,
		}
		mux.ServeHTTP(cw, req)

		g.Expect(caCtxErr).ToNot(HaveOccurred())
		g.Expect(cw.Code).To(Equal(http.StatusOK))

		updated := &corev1.Secret{}
		g.Expect(c.Get(t.Context(), client.ObjectKey{Namespace: "clusters-test", Name: "token-np-1-hash123"}, updated)).To(Succeed())
		g.Expect(updated.Annotations[TokenSecretIgnitionReachedAnnotation]).To(Equal("True"))
	})
}

type failingHTTPResponseWriter struct {
	header http.Header
	code   int
}

func (f *failingHTTPResponseWriter) Header() http.Header { return f.header }
func (f *failingHTTPResponseWriter) WriteHeader(code int) {
	f.code = code
}
func (f *failingHTTPResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("connection reset by peer")
}

type cancelOnWriteResponseWriter struct {
	*httptest.ResponseRecorder
	onWrite func()
}

func (c *cancelOnWriteResponseWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseRecorder.Write(p)
	if c.onWrite != nil {
		c.onWrite()
	}
	return n, err
}

func TestStartNodeAttestation(t *testing.T) {
	basePayload, err := json.Marshal(ignitionapi.Config{
		Ignition: ignitionapi.Ignition{Version: "3.2.0"},
	})
	if err != nil {
		t.Fatalf("failed to marshal base payload: %v", err)
	}

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = hyperv1.AddToScheme(scheme)

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("failed to generate ECDSA key: %v", err)
	}
	ecDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "ecdsa-override"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}, &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "ecdsa-override"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}, &ecKey.PublicKey, ecKey)
	if err != nil {
		t.Fatalf("failed to create ECDSA cert: %v", err)
	}
	ecPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ecDER}))

	hcp := &hyperv1.HostedControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hcp",
			Namespace: "clusters-test",
		},
		Spec: hyperv1.HostedControlPlaneSpec{
			ClusterID: "cluster-1234",
			Platform: hyperv1.PlatformSpec{
				Type: hyperv1.AWSPlatform,
				AWS: &hyperv1.AWSPlatformSpec{
					Region: "us-east-1",
				},
			},
		},
	}

	tokenSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "token-np-1-hash123",
			Namespace: "clusters-test",
		},
	}
	rawToken := "my-secret-token"
	encodedToken := base64.StdEncoding.EncodeToString([]byte(rawToken))

	t.Run("When AWS IMDS override ConfigMap contains an invalid ECDSA cert, it should disable attestation and keep legacy /ignition available", func(t *testing.T) {
		g := NewWithT(t)
		invalidCM := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "aws-imds-certs",
				Namespace: "clusters-test",
			},
			Data: map[string]string{
				"us-west-2": ecPEM,
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, tokenSecret, invalidCM).Build()
		store := controllers.NewPayloadStore()
		store.Set(rawToken, controllers.CacheValue{Payload: basePayload, NodePool: "clusters/np-1"})

		state := startNodeAttestation(t.Context(), nodeAttestationInitConfig{
			Enabled:               true,
			Namespace:             "clusters-test",
			Platform:              hyperv1.AWSPlatform,
			AWSIMDSCertsConfigMap: "aws-imds-certs",
			CertValidity:          24 * time.Hour,
			Client:                c,
			APIReader:             c,
			PayloadStore:          store,
			Logger:                logr.Discard(),
			AuditLogger:           logr.Discard(),
		})
		rt, initializing := state.get()
		g.Expect(rt).To(BeNil())
		g.Expect(initializing).To(BeFalse())

		mux := newHTTPMux(serverMuxConfig{
			BaseContext:      t.Context(),
			Namespace:        "clusters-test",
			Platform:         hyperv1.AWSPlatform,
			Client:           c,
			PayloadStore:     store,
			EventRecorder:    record.NewFakeRecorder(10),
			AttestationState: state,
		})

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://ignition.example.com/ignition", nil)
		req.Header.Set("Authorization", "Bearer "+encodedToken)
		req.Header.Set("NodePool", "clusters/np-1")
		req.Header.Set("TargetConfigVersionHash", "hash123")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		g.Expect(rec.Code).To(Equal(http.StatusOK))
		g.Expect(rec.Body.Bytes()).To(Equal(basePayload))

		attestReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://ignition.example.com/attest", bytes.NewReader([]byte(`{}`)))
		attestRec := httptest.NewRecorder()
		mux.ServeHTTP(attestRec, attestReq)
		g.Expect(attestRec.Code).To(Equal(http.StatusNotFound))
	})

	t.Run("When AWS attestation initializes cleanly, it should enable /attest and attestation injection", func(t *testing.T) {
		g := NewWithT(t)
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, tokenSecret).Build()
		store := controllers.NewPayloadStore()
		store.Set(rawToken, controllers.CacheValue{Payload: basePayload, NodePool: "clusters/np-1"})

		state := startNodeAttestation(t.Context(), nodeAttestationInitConfig{
			Enabled:      true,
			Namespace:    "clusters-test",
			Platform:     hyperv1.AWSPlatform,
			CertValidity: 24 * time.Hour,
			Client:       c,
			APIReader:    c,
			PayloadStore: store,
			Logger:       logr.Discard(),
			AuditLogger:  logr.Discard(),
		})
		rt, initializing := state.get()
		g.Expect(initializing).To(BeFalse())
		g.Expect(rt).ToNot(BeNil())
		g.Expect(rt.handler).ToNot(BeNil())
		g.Expect(rt.audience).To(Equal("https://hypershift.openshift.io/attest/cluster-1234"))
	})

	t.Run("When HCP API returns a transient error at startup, it should serve legacy /ignition immediately and enable attestation once the API recovers", func(t *testing.T) {
		g := NewWithT(t)
		var failList atomic.Bool
		failList.Store(true)
		var listCalls atomic.Int32

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hcp, tokenSecret.DeepCopy()).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				listCalls.Add(1)
				if failList.Load() {
					return errors.New("temporary apiserver outage")
				}
				return cl.List(ctx, list, opts...)
			},
		}).Build()
		store := controllers.NewPayloadStore()
		store.Set(rawToken, controllers.CacheValue{Payload: basePayload, NodePool: "clusters/np-1"})
		caPEM := []byte("-----BEGIN CERTIFICATE-----\nTESTCA\n-----END CERTIFICATE-----\n")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		state := startNodeAttestation(ctx, nodeAttestationInitConfig{
			Enabled:             true,
			Namespace:           "clusters-test",
			Platform:            hyperv1.AWSPlatform,
			CertValidity:        24 * time.Hour,
			Client:              c,
			APIReader:           c,
			PayloadStore:        store,
			Logger:              logr.Discard(),
			AuditLogger:         logr.Discard(),
			RetryInitialBackoff: 10 * time.Millisecond,
			RetryMaxBackoff:     20 * time.Millisecond,
		})

		mux := newHTTPMux(serverMuxConfig{
			BaseContext:      ctx,
			Namespace:        "clusters-test",
			Platform:         hyperv1.AWSPlatform,
			Client:           c,
			PayloadStore:     store,
			EventRecorder:    record.NewFakeRecorder(10),
			AttestationState: state,
			CACertProvider:   func(_ context.Context) ([]byte, error) { return caPEM, nil },
		})

		// While API is failing, legacy /ignition serves unmodified payload and /attest returns 503.
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "https://ignition.example.com/ignition", nil)
		req.Header.Set("Authorization", "Bearer "+encodedToken)
		req.Header.Set("NodePool", "clusters/np-1")
		req.Header.Set("TargetConfigVersionHash", "hash123")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		g.Expect(rec.Code).To(Equal(http.StatusOK))
		g.Expect(rec.Body.Bytes()).To(Equal(basePayload))

		attestReq := httptest.NewRequestWithContext(ctx, http.MethodPost, "https://ignition.example.com/attest", bytes.NewReader([]byte(`{}`)))
		attestRec := httptest.NewRecorder()
		mux.ServeHTTP(attestRec, attestReq)
		g.Expect(attestRec.Code).To(Equal(http.StatusServiceUnavailable))

		// Recover HCP API; background retry should transition state to ready.
		failList.Store(false)
		g.Eventually(func() bool {
			rt, initializing := state.get()
			return !initializing && rt != nil && rt.handler != nil
		}, 2*time.Second, 10*time.Millisecond).Should(BeTrue())
		g.Expect(listCalls.Load()).To(BeNumerically(">=", int32(2)))

		// Now GET /ignition injects hypershift-node-attest.service and POST /attest routes to the handler (401 without bearer token).
		req2 := httptest.NewRequestWithContext(ctx, http.MethodGet, "https://ignition.example.com/ignition", nil)
		req2.Header.Set("Authorization", "Bearer "+encodedToken)
		req2.Header.Set("NodePool", "clusters/np-1")
		req2.Header.Set("TargetConfigVersionHash", "hash123")
		rec2 := httptest.NewRecorder()
		mux.ServeHTTP(rec2, req2)
		g.Expect(rec2.Code).To(Equal(http.StatusOK))
		var ign ignitionapi.Config
		g.Expect(json.Unmarshal(rec2.Body.Bytes(), &ign)).To(Succeed())
		foundUnit := false
		for _, u := range ign.Systemd.Units {
			if u.Name == attest.AttestationUnitName {
				foundUnit = true
			}
		}
		g.Expect(foundUnit).To(BeTrue())

		attestReq2 := httptest.NewRequestWithContext(ctx, http.MethodPost, "https://ignition.example.com/attest", bytes.NewReader([]byte(`{}`)))
		attestRec2 := httptest.NewRecorder()
		mux.ServeHTTP(attestRec2, attestReq2)
		g.Expect(attestRec2.Code).To(Equal(http.StatusUnauthorized))
	})
}
