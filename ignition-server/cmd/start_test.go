package cmd

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/openshift/hypershift/ignition-server/controllers"
	hyperapi "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/manifests"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// nodePoolGetRequests returns the value of the ign_server_get_request counter for
// the given nodePool label, and whether a sample exists for it at all. It reads the
// collected samples rather than calling WithLabelValues so that asserting the
// absence of a sample does not itself create one.
func nodePoolGetRequests(t *testing.T, nodePool string) (float64, bool) {
	t.Helper()

	ch := make(chan prometheus.Metric, 64)
	getRequestsPerNodePool.Collect(ch)
	close(ch)

	for metric := range ch {
		var parsed dto.Metric
		if err := metric.Write(&parsed); err != nil {
			t.Fatalf("failed to read ign_server_get_request sample: %v", err)
		}
		for _, label := range parsed.GetLabel() {
			if label.GetName() == "nodePool" && label.GetValue() == nodePool {
				return parsed.GetCounter().GetValue(), true
			}
		}
	}

	return 0, false
}

// TestIgnitionPayloadHandler covers the two signals the OCP-60744 e2e test relies on
// to tell a NodePool that cannot talk to the management side apart from a healthy
// one: the per-NodePool ign_server_get_request metric, and the ignition-reached
// annotation on the token Secret that drives the NodePool ReachedIgnitionEndpoint
// condition. Both must only appear once a Machine actually fetched its payload.
func TestIgnitionPayloadHandler(t *testing.T) {
	const (
		namespace       = "clusters-hosted"
		configVersion   = "abcdef"
		token           = "a-valid-token"
		ignitionPayload = `{"ignition":{"version":"3.2.0"}}`
	)

	tests := []struct {
		name string
		path string
		// authHeader is the raw Authorization header value. Empty means unset.
		authHeader string
		// storedToken is seeded into the payload store. Empty means the store is empty,
		// which is what a Machine sees before its payload has been cached.
		storedToken string
		// storedPayload is the payload cached for storedToken.
		storedPayload  string
		expectedStatus int
		// expectGetRequestMetric is whether an ign_server_get_request sample is
		// expected for the requesting NodePool.
		expectGetRequestMetric bool
		// expectIgnitionReached is whether the token Secret is expected to carry
		// TokenSecretIgnitionReachedAnnotation after the request.
		expectIgnitionReached bool
	}{
		{
			name:                   "When a Machine fetches its payload, it should serve it, record the get request metric and mark ignition as reached",
			path:                   "/ignition",
			authHeader:             "Bearer " + base64.StdEncoding.EncodeToString([]byte(token)),
			storedToken:            token,
			storedPayload:          ignitionPayload,
			expectedStatus:         http.StatusOK,
			expectGetRequestMetric: true,
			expectIgnitionReached:  true,
		},
		{
			name:                   "When the payload is not cached for the token, it should return 511 without recording the get request metric nor marking ignition as reached",
			path:                   "/ignition",
			authHeader:             "Bearer " + base64.StdEncoding.EncodeToString([]byte(token)),
			expectedStatus:         http.StatusNetworkAuthenticationRequired,
			expectGetRequestMetric: false,
			expectIgnitionReached:  false,
		},
		{
			name:                   "When the Authorization header is missing, it should return 401 without recording the get request metric nor marking ignition as reached",
			path:                   "/ignition",
			storedToken:            token,
			storedPayload:          ignitionPayload,
			expectedStatus:         http.StatusUnauthorized,
			expectGetRequestMetric: false,
			expectIgnitionReached:  false,
		},
		{
			name:                   "When the bearer token is not valid base64, it should return 401 without recording the get request metric nor marking ignition as reached",
			path:                   "/ignition",
			authHeader:             "Bearer not-base64!!",
			storedToken:            token,
			storedPayload:          ignitionPayload,
			expectedStatus:         http.StatusUnauthorized,
			expectGetRequestMetric: false,
			expectIgnitionReached:  false,
		},
		{
			name:                   "When the request path is not the ignition endpoint, it should return 404 without recording the get request metric nor marking ignition as reached",
			path:                   "/not-ignition",
			authHeader:             "Bearer " + base64.StdEncoding.EncodeToString([]byte(token)),
			storedToken:            token,
			storedPayload:          ignitionPayload,
			expectedStatus:         http.StatusNotFound,
			expectGetRequestMetric: false,
			expectIgnitionReached:  false,
		},
		{
			name:                   "When the cached payload is not valid ignition, it should return 500 without recording the get request metric nor marking ignition as reached",
			path:                   "/ignition",
			authHeader:             "Bearer " + base64.StdEncoding.EncodeToString([]byte(token)),
			storedToken:            token,
			storedPayload:          "not-ignition",
			expectedStatus:         http.StatusInternalServerError,
			expectGetRequestMetric: false,
			expectIgnitionReached:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			t.Setenv(namespaceEnvVariableName, namespace)

			// getRequestsPerNodePool is a process-wide collector, so drop any sample
			// left behind by a previous case to keep the assertions below absolute.
			getRequestsPerNodePool.Reset()

			const (
				nodePoolName   = "test-nodepool"
				nodePoolHeader = "clusters/" + nodePoolName
			)

			tokenSecret := manifests.TokenSecret(namespace, nodePoolName, configVersion)
			// The NodePool controller always creates the token Secret with
			// annotations, so mirror that here.
			tokenSecret.Annotations = map[string]string{
				"hypershift.openshift.io/ignition-config": "true",
			}
			c := fake.NewClientBuilder().
				WithScheme(hyperapi.Scheme).
				WithObjects(tokenSecret).
				Build()

			store := controllers.NewPayloadStore()
			if tt.storedToken != "" {
				store.Set(tt.storedToken, controllers.CacheValue{
					Payload:    []byte(tt.storedPayload),
					SecretName: tokenSecret.Name,
				})
			}

			handler := ignitionPayloadHandler(t.Context(), c, record.NewFakeRecorder(10), store)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.path, nil)
			req.Header.Set("NodePool", nodePoolHeader)
			req.Header.Set("TargetConfigVersionHash", configVersion)
			if tt.authHeader != "" {
				req.Header.Set("Authorization", tt.authHeader)
			}

			recorder := httptest.NewRecorder()
			handler(recorder, req)

			g.Expect(recorder.Code).To(Equal(tt.expectedStatus))
			if tt.expectedStatus == http.StatusOK {
				g.Expect(recorder.Body.String()).To(Equal(tt.storedPayload))
			}

			count, found := nodePoolGetRequests(t, nodePoolHeader)
			g.Expect(found).To(Equal(tt.expectGetRequestMetric))
			if tt.expectGetRequestMetric {
				g.Expect(count).To(Equal(float64(1)))
			}

			updated := &corev1.Secret{}
			g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(tokenSecret), updated)).To(Succeed())
			if tt.expectIgnitionReached {
				g.Expect(updated.Annotations).To(HaveKeyWithValue(TokenSecretIgnitionReachedAnnotation, "True"))
			} else {
				g.Expect(updated.Annotations).NotTo(HaveKey(TokenSecretIgnitionReachedAnnotation))
			}
		})
	}

	// The e2e test asserts that once the management side is unreachable the metric
	// stays exposed for the NodePool that did reach ignition and is never exposed for
	// the one that did not. Assert that per-NodePool isolation explicitly.
	t.Run("When one NodePool reaches ignition, it should not record a get request for another NodePool", func(t *testing.T) {
		g := NewWithT(t)
		t.Setenv(namespaceEnvVariableName, namespace)

		getRequestsPerNodePool.Reset()

		const (
			reachableNodePool   = "clusters/reachable-nodepool"
			unreachableNodePool = "clusters/unreachable-nodepool"
		)

		tokenSecret := manifests.TokenSecret(namespace, "reachable-nodepool", configVersion)
		tokenSecret.Annotations = map[string]string{
			"hypershift.openshift.io/ignition-config": "true",
		}
		c := fake.NewClientBuilder().
			WithScheme(hyperapi.Scheme).
			WithObjects(tokenSecret).
			Build()

		store := controllers.NewPayloadStore()
		store.Set(token, controllers.CacheValue{
			Payload:    []byte(ignitionPayload),
			SecretName: tokenSecret.Name,
		})

		handler := ignitionPayloadHandler(t.Context(), c, record.NewFakeRecorder(10), store)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ignition", nil)
		req.Header.Set("NodePool", reachableNodePool)
		req.Header.Set("TargetConfigVersionHash", configVersion)
		req.Header.Set("Authorization", "Bearer "+base64.StdEncoding.EncodeToString([]byte(token)))

		recorder := httptest.NewRecorder()
		handler(recorder, req)
		g.Expect(recorder.Code).To(Equal(http.StatusOK))

		count, found := nodePoolGetRequests(t, reachableNodePool)
		g.Expect(found).To(BeTrue())
		g.Expect(count).To(Equal(float64(1)))

		_, found = nodePoolGetRequests(t, unreachableNodePool)
		g.Expect(found).To(BeFalse())
	})
}
