package fromhub

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/stretchr/testify/require"
)

func TestBuildHTTPClient(t *testing.T) {
	t.Run("When options are nil, it should return an error", func(t *testing.T) {
		_, _, err := buildHTTPClient(nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "from-hub options")
	})

	t.Run("When testProxyURL is set, it should use that host without hub kubeconfig", func(t *testing.T) {
		client, host, err := buildHTTPClient(&Options{testProxyURL: "http://127.0.0.1:8443/"})
		require.NoError(t, err)
		require.NotNil(t, client)
		require.Equal(t, "http://127.0.0.1:8443", host)
	})

	t.Run("When called twice with the same options, it should reuse the same client", func(t *testing.T) {
		opts := &Options{testProxyURL: "http://127.0.0.1:8443"}
		first, firstHost, err := buildHTTPClient(opts)
		require.NoError(t, err)
		second, secondHost, err := buildHTTPClient(opts)
		require.NoError(t, err)
		require.Same(t, first, second)
		require.Equal(t, firstHost, secondHost)
	})

	t.Run("When testProxyURL is empty, it should load hub kubeconfig", func(t *testing.T) {
		_, _, err := buildHTTPClient(&Options{Kubeconfig: "/no/such/kubeconfig"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "load kubeconfig")
	})

	t.Run("When hub kubeconfig is valid, it should return a client for that host", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "kubeconfig")
		require.NoError(t, os.WriteFile(path, []byte(`apiVersion: v1
kind: Config
clusters:
- cluster:
    server: https://hub.example.com:6443
    insecure-skip-tls-verify: true
  name: test
contexts:
- context:
    cluster: test
    user: test
  name: test
current-context: test
users:
- name: test
  user:
    token: fake
`), 0o600))
		client, host, err := buildHTTPClient(&Options{Kubeconfig: path, Context: "test"})
		require.NoError(t, err)
		require.NotNil(t, client)
		require.Equal(t, "https://hub.example.com:6443", host)
	})
}

func TestDecodeHostedCluster(t *testing.T) {
	t.Run("When the body is empty, it should return an error", func(t *testing.T) {
		_, err := decodeHostedCluster(nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "empty")
	})

	t.Run("When the body wraps hostedCluster, it should return the inner object", func(t *testing.T) {
		body := []byte(`{"hostedCluster":{"apiVersion":"hypershift.openshift.io/v1beta1","kind":"HostedCluster","metadata":{"name":"example","namespace":"clusters","resourceVersion":"7"}}}`)
		hc, err := decodeHostedCluster(body)
		require.NoError(t, err)
		require.Equal(t, "example", hc.Name)
		require.Equal(t, "clusters", hc.Namespace)
		require.Equal(t, "7", hc.ResourceVersion)
	})

	t.Run("When the body is a raw HostedCluster, it should return it", func(t *testing.T) {
		body := []byte(`{"apiVersion":"hypershift.openshift.io/v1beta1","kind":"HostedCluster","metadata":{"name":"example","namespace":"clusters"}}`)
		hc, err := decodeHostedCluster(body)
		require.NoError(t, err)
		require.Equal(t, "example", hc.Name)
	})

	t.Run("When the wrapped object has no name, it should return an error", func(t *testing.T) {
		_, err := decodeHostedCluster([]byte(`{"hostedCluster":{}}`))
		require.Error(t, err)
	})

	t.Run("When the body is invalid JSON, it should return an error", func(t *testing.T) {
		_, err := decodeHostedCluster([]byte(`not-json`))
		require.Error(t, err)
	})

	t.Run("When the raw HostedCluster has no name, it should return an error", func(t *testing.T) {
		_, err := decodeHostedCluster([]byte(`{"metadata":{}}`))
		require.Error(t, err)
	})
}

func TestFetchHostingVersionMetadata(t *testing.T) {
	t.Run("When the proxy returns a version list, it should decode serverVersion and supportedVersions", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, "local-cluster", r.URL.Query().Get("hostingCluster"))
			_, _ = w.Write([]byte(`{"serverVersion":"abc123","supportedVersions":["4.18","4.19"]}`))
		}))
		defer server.Close()

		meta, err := fetchHostingVersionMetadata(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		})
		require.NoError(t, err)
		require.Equal(t, "abc123", meta.ServerVersion)
		require.Equal(t, supportedVersionList{"4.18", "4.19"}, meta.SupportedVersions)
	})

	t.Run("When the proxy returns supportedVersions as an object, it should decode the versions field", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"serverVersion":"abc123","supportedVersions":{"versions":["4.18"]}}`))
		}))
		defer server.Close()

		meta, err := fetchHostingVersionMetadata(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		})
		require.NoError(t, err)
		require.Equal(t, supportedVersionList{"4.18"}, meta.SupportedVersions)
	})

	t.Run("When the proxy returns an error, it should include the proxy status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "metadata unavailable", http.StatusBadGateway)
		}))
		defer server.Close()

		_, err := fetchHostingVersionMetadata(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "proxy")
	})

	t.Run("When hosting-cluster is omitted, it should return an error", func(t *testing.T) {
		_, err := fetchHostingVersionMetadata(context.Background(), &Options{Namespace: "clusters"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "--hosting-cluster")
	})

	t.Run("When the proxy returns invalid JSON, it should return a decode error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`not-json`))
		}))
		defer server.Close()
		_, err := fetchHostingVersionMetadata(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "decode hosting version metadata")
	})
}

func TestDecodeResourceBundle(t *testing.T) {
	t.Run("When the body includes hostedCluster, it should decode the bundle", func(t *testing.T) {
		body := []byte(`{"hostedCluster":{"metadata":{"name":"example","resourceVersion":"9"}},"nodePools":[{"metadata":{"name":"example-workers"}}]}`)
		bundle, err := decodeResourceBundle(body)
		require.NoError(t, err)
		require.Equal(t, "example", bundle.HostedCluster.Name)
		require.Len(t, bundle.NodePools, 1)
		require.Equal(t, "example-workers", bundle.NodePools[0].Name)
	})

	t.Run("When the body is empty, it should return an error", func(t *testing.T) {
		_, err := decodeResourceBundle(nil)
		require.Error(t, err)
	})

	t.Run("When hostedCluster name is missing, it should return an error", func(t *testing.T) {
		_, err := decodeResourceBundle([]byte(`{"hostedCluster":{"metadata":{}}}`))
		require.Error(t, err)
	})

	t.Run("When the body is invalid JSON, it should return an error", func(t *testing.T) {
		_, err := decodeResourceBundle([]byte(`{`))
		require.Error(t, err)
	})
}

func TestPutResourceBundle(t *testing.T) {
	hc := &hypershiftv1beta1.HostedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters", ResourceVersion: "9"},
	}
	np := hypershiftv1beta1.NodePool{
		ObjectMeta: metav1.ObjectMeta{Name: "example-workers", Namespace: "clusters", ResourceVersion: "3"},
	}

	t.Run("When the proxy accepts the update, it should PUT hostedCluster and nodePools with resourceVersion", func(t *testing.T) {
		var method, contentType string
		var got ResourceBundle
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method = r.Method
			contentType = r.Header.Get("Content-Type")
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(body, &got))
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		err := putResourceBundle(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", &ResourceBundle{HostedCluster: hc, NodePools: []hypershiftv1beta1.NodePool{np}})
		require.NoError(t, err)
		require.Equal(t, http.MethodPut, method)
		require.Equal(t, "application/json", contentType)
		require.Equal(t, "9", got.HostedCluster.ResourceVersion)
		require.Equal(t, "3", got.NodePools[0].ResourceVersion)
	})

	t.Run("When ExtraObjects are present, it should PUT them with the bundle", func(t *testing.T) {
		var got ResourceBundle
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(body, &got))
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		extra := runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"user-ca-bundle"}}`)}
		err := putResourceBundle(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", &ResourceBundle{HostedCluster: hc, NodePools: []hypershiftv1beta1.NodePool{np}, ExtraObjects: []runtime.RawExtension{extra}})
		require.NoError(t, err)
		require.Len(t, got.ExtraObjects, 1)
		require.Contains(t, string(got.ExtraObjects[0].Raw), "user-ca-bundle")
	})

	t.Run("When the proxy returns a non-conflict error status, it should return a proxyHTTPError", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "nope", http.StatusBadRequest)
		}))
		defer server.Close()

		err := putResourceBundle(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", &ResourceBundle{HostedCluster: hc})
		require.Error(t, err)
		var proxyErr *proxyHTTPError
		require.ErrorAs(t, err, &proxyErr)
		require.Equal(t, http.StatusBadRequest, proxyErr.StatusCode())
	})

	t.Run("When the proxy returns 409, it should return a conflict error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "conflict", http.StatusConflict)
		}))
		defer server.Close()

		err := putResourceBundle(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", &ResourceBundle{HostedCluster: hc})
		require.Error(t, err)
		var conflict *conflictError
		require.ErrorAs(t, err, &conflict)
		require.Contains(t, err.Error(), "409")
	})

	t.Run("When the bundle name does not match, it should return an error", func(t *testing.T) {
		err := putResourceBundle(context.Background(), &Options{}, "example", &ResourceBundle{
			HostedCluster: &hypershiftv1beta1.HostedCluster{ObjectMeta: metav1.ObjectMeta{Name: "other"}},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "does not match")
	})

	t.Run("When the bundle is nil, it should return an error", func(t *testing.T) {
		err := putResourceBundle(context.Background(), &Options{}, "example", nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "resource bundle is required")
	})

	t.Run("When the bundle has only NodePools, it should send a PUT", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPut, r.Method)
			var body map[string]json.RawMessage
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			_, hasHC := body["hostedCluster"]
			require.False(t, hasHC)
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		np := hypershiftv1beta1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "workers"}}
		bundle := &ResourceBundle{
			NodePools: []hypershiftv1beta1.NodePool{np},
			nodePoolWire: map[string]json.RawMessage{
				"workers": []byte(`{"metadata":{"name":"workers"},"spec":{"replicas":2}}`),
			},
		}
		err := putResourceBundle(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", bundle)
		require.NoError(t, err)
	})
}

func TestHostingClusterQuery(t *testing.T) {
	t.Run("When the name contains reserved characters, it should query-escape the value", func(t *testing.T) {
		require.Equal(t, "hostingCluster=team%2Fprod", hostingClusterQuery("team/prod"))
	})

	t.Run("When the name contains a space, it should query-escape the value", func(t *testing.T) {
		require.Equal(t, "hostingCluster=my+cluster", hostingClusterQuery("my cluster"))
	})
}

func TestHostedClusterURL(t *testing.T) {
	t.Run("When hostingCluster contains reserved characters, it should encode the query parameter", func(t *testing.T) {
		got := hostedClusterURL("https://hub.example.com", "clusters", "example", "team/prod")
		require.Equal(t, "https://hub.example.com/apis/hcp.ocm.io/v1alpha1/namespaces/clusters/hostedclusters/example?hostingCluster=team%2Fprod", got)
	})

	t.Run("When namespace or name contain reserved characters, it should path-escape them", func(t *testing.T) {
		got := hostedClusterURL("https://hub.example.com", "guest/ns", "example/name", "local-cluster")
		require.Equal(t, "https://hub.example.com/apis/hcp.ocm.io/v1alpha1/namespaces/guest%2Fns/hostedclusters/example%2Fname?hostingCluster=local-cluster", got)
	})
}

func TestHostedClusterFinalizersURL(t *testing.T) {
	t.Run("When hostingCluster contains reserved characters, it should encode the query parameter", func(t *testing.T) {
		got := hostedClusterFinalizersURL("https://hub.example.com", "clusters", "example", "team/prod")
		require.Equal(t, "https://hub.example.com/apis/hcp.ocm.io/v1alpha1/namespaces/clusters/hostedclusters/example/finalizers?hostingCluster=team%2Fprod", got)
	})

	t.Run("When namespace or name contain reserved characters, it should path-escape them", func(t *testing.T) {
		got := hostedClusterFinalizersURL("https://hub.example.com", "guest/ns", "example/name", "local-cluster")
		require.Equal(t, "https://hub.example.com/apis/hcp.ocm.io/v1alpha1/namespaces/guest%2Fns/hostedclusters/example%2Fname/finalizers?hostingCluster=local-cluster", got)
	})
}

func TestVersionMetadataURL(t *testing.T) {
	t.Run("When hostingCluster contains reserved characters, it should encode the query parameter", func(t *testing.T) {
		got := versionMetadataURL("https://hub.example.com", "clusters", "team/prod")
		require.Equal(t, "https://hub.example.com/apis/hcp.ocm.io/v1alpha1/namespaces/clusters/version?hostingCluster=team%2Fprod", got)
	})

	t.Run("When namespace contains reserved characters, it should path-escape it", func(t *testing.T) {
		got := versionMetadataURL("https://hub.example.com", "guest/ns", "local-cluster")
		require.Equal(t, "https://hub.example.com/apis/hcp.ocm.io/v1alpha1/namespaces/guest%2Fns/version?hostingCluster=local-cluster", got)
	})
}

func TestEditUpdateError(t *testing.T) {
	t.Run("When the update conflicts, it should tell the user to re-run from-hub edit", func(t *testing.T) {
		err := editUpdateError("example", &conflictError{name: "example", detail: "object was changed"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "HTTP 409")
		require.Contains(t, err.Error(), "re-run from-hub edit")
	})

	t.Run("When the error is not a conflict, it should return the original error", func(t *testing.T) {
		err := editUpdateError("example", http.ErrServerClosed)
		require.ErrorIs(t, err, http.ErrServerClosed)
	})
}

func TestRemoveHostingFinalizer(t *testing.T) {
	t.Run("When the proxy accepts finalizer removal, it should PATCH the finalizers subresource", func(t *testing.T) {
		var method, operation string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method = r.Method
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"hostedCluster": map[string]any{
						"metadata": map[string]any{"name": "example", "finalizers": []string{cliDestroyFinalizer}},
					},
				})
				return
			case http.MethodPatch:
				require.Contains(t, r.URL.Path, "/hostedclusters/example/finalizers")
				require.Equal(t, "local-cluster", r.URL.Query().Get("hostingCluster"))
				var body finalizersRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				operation = body.Operation
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(map[string]any{"hostedCluster": map[string]any{"metadata": map[string]any{"name": "example"}}})
			default:
				http.Error(w, "unexpected", http.StatusBadRequest)
			}
		}))
		defer server.Close()

		err := removeHostingFinalizer(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", "")
		require.NoError(t, err)
		require.Equal(t, http.MethodPatch, method)
		require.Equal(t, "remove", operation)
	})

	t.Run("When the UID does not match, it should return an error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"hostedCluster": map[string]any{
						"metadata": map[string]any{"name": "example", "uid": "other-uid", "finalizers": []string{cliDestroyFinalizer}},
					},
				})
			}
		}))
		defer server.Close()
		err := removeHostingFinalizer(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", "uid-example")
		require.Error(t, err)
		require.Contains(t, err.Error(), "UID")
	})

	t.Run("When the proxy returns an error, it should return that error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"hostedCluster": map[string]any{
						"metadata": map[string]any{"name": "example", "finalizers": []string{cliDestroyFinalizer}},
					},
				})
				return
			}
			http.Error(w, "cleanup failed", http.StatusInternalServerError)
		}))
		defer server.Close()

		err := removeHostingFinalizer(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", "")
		require.Error(t, err)
		require.Contains(t, err.Error(), "finalizer removal failed")
		require.Contains(t, err.Error(), "500")
	})

	t.Run("When the HostedCluster is already gone on GET, it should succeed without PATCH", func(t *testing.T) {
		patchCalled := false
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				w.WriteHeader(http.StatusNotFound)
			case http.MethodPatch:
				patchCalled = true
				http.Error(w, "unexpected", http.StatusBadRequest)
			default:
				http.Error(w, "unexpected", http.StatusBadRequest)
			}
		}))
		defer server.Close()

		err := removeHostingFinalizer(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", "")
		require.NoError(t, err)
		require.False(t, patchCalled)
	})

	t.Run("When the HostedCluster UID changed before removal, it should return an error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"hostedCluster": map[string]any{
						"metadata": map[string]any{"name": "example", "uid": "other-uid", "finalizers": []string{cliDestroyFinalizer}},
					},
				})
			default:
				http.Error(w, "unexpected", http.StatusBadRequest)
			}
		}))
		defer server.Close()

		err := removeHostingFinalizer(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", "uid-example")
		require.Error(t, err)
		require.Contains(t, err.Error(), "UID changed")
	})

	t.Run("When finalizer removal PATCH returns 404, it should succeed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodGet:
				hc := map[string]any{
					"metadata": map[string]any{"name": "example", "finalizers": []string{cliDestroyFinalizer}},
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"hostedCluster": hc})
			case http.MethodPatch:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"HostedCluster not found"}`))
			default:
				http.Error(w, "unexpected", http.StatusBadRequest)
			}
		}))
		defer server.Close()

		err := removeHostingFinalizer(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", "")
		require.NoError(t, err)
	})
}

func TestGetHostedClusterFromProxy(t *testing.T) {
	t.Run("When the proxy returns a wrapped HostedCluster, it should decode it", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodGet, r.Method)
			_, _ = w.Write([]byte(`{"hostedCluster":{"metadata":{"name":"example","namespace":"clusters"}}}`))
		}))
		defer server.Close()
		hc, err := getHostedClusterFromProxy(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example")
		require.NoError(t, err)
		require.Equal(t, "example", hc.Name)
	})

	t.Run("When the proxy returns 404, it should return nil", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()
		hc, err := getHostedClusterFromProxy(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example")
		require.NoError(t, err)
		require.Nil(t, hc)
	})

	t.Run("When the proxy returns an error, it should include the status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusBadGateway)
		}))
		defer server.Close()
		_, err := getHostedClusterFromProxy(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example")
		require.Error(t, err)
		require.Contains(t, err.Error(), "502")
	})
}

func TestGetResourceBundleFromProxy(t *testing.T) {
	t.Run("When the proxy returns a ResourceBundle, it should decode nodePools", func(t *testing.T) {
		raw := []byte(`{"hostedCluster":{"metadata":{"name":"example"}},"nodePools":[{"metadata":{"name":"example-workers"}}]}`)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(raw)
		}))
		defer server.Close()
		bundle, err := getResourceBundleFromProxy(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example")
		require.NoError(t, err)
		require.Equal(t, "example", bundle.HostedCluster.Name)
		require.Len(t, bundle.NodePools, 1)
		require.Equal(t, raw, bundle.getSource)
	})

	t.Run("When the proxy returns a raw HostedCluster, it should wrap it", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"metadata":{"name":"example"}}`))
		}))
		defer server.Close()
		bundle, err := getResourceBundleFromProxy(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example")
		require.NoError(t, err)
		require.Equal(t, "example", bundle.HostedCluster.Name)
	})

	t.Run("When the proxy returns 404, it should return nil", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()
		bundle, err := getResourceBundleFromProxy(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example")
		require.NoError(t, err)
		require.Nil(t, bundle)
	})

	t.Run("When the proxy returns non-JSON, it should return an error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`not-json`))
		}))
		defer server.Close()
		_, err := getResourceBundleFromProxy(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example")
		require.Error(t, err)
	})
}

func TestPatchHostedClusterFinalizers(t *testing.T) {
	t.Run("When the operation is invalid, it should return an error", func(t *testing.T) {
		err := patchHostedClusterFinalizers(context.Background(), &Options{}, "example", "nope")
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid finalizers operation")
	})

	t.Run("When the name is empty, it should return an error", func(t *testing.T) {
		err := patchHostedClusterFinalizers(context.Background(), &Options{}, "", "add")
		require.Error(t, err)
		require.Contains(t, err.Error(), "name is required")
	})

	t.Run("When the proxy accepts add, it should PATCH the finalizers subresource", func(t *testing.T) {
		var method, op string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method = r.Method
			var body finalizersRequest
			_ = json.NewDecoder(r.Body).Decode(&body)
			op = body.Operation
			_ = json.NewEncoder(w).Encode(map[string]any{"hostedCluster": map[string]any{"metadata": map[string]any{"name": "example"}}})
		}))
		defer server.Close()
		err := patchHostedClusterFinalizers(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", "add")
		require.NoError(t, err)
		require.Equal(t, http.MethodPatch, method)
		require.Equal(t, "add", op)
	})
}
