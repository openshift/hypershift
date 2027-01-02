package fromhub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestBundleForPut(t *testing.T) {
	original := &ResourceBundle{
		HostedCluster: &hypershiftv1beta1.HostedCluster{
			TypeMeta: metav1.TypeMeta{APIVersion: "hypershift.openshift.io/v1beta1", Kind: "HostedCluster"},
			ObjectMeta: metav1.ObjectMeta{
				Name:            "example",
				Namespace:       "clusters",
				ResourceVersion: "9",
			},
			Spec: hypershiftv1beta1.HostedClusterSpec{InfraID: "infra-1"},
		},
		NodePools: []hypershiftv1beta1.NodePool{
			{
				TypeMeta: metav1.TypeMeta{APIVersion: "hypershift.openshift.io/v1beta1", Kind: "NodePool"},
				ObjectMeta: metav1.ObjectMeta{
					Name:            "example-workers",
					Namespace:       "clusters",
					ResourceVersion: "4",
				},
				Spec: hypershiftv1beta1.NodePoolSpec{
					ClusterName: "example",
					Replicas:    int32Ptr(2),
				},
			},
		},
	}

	t.Run("When only NodePool replicas change, it should keep resourceVersions and report nodepool change", func(t *testing.T) {
		edited := []byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
spec:
  infraID: infra-1
---
apiVersion: hypershift.openshift.io/v1beta1
kind: NodePool
metadata:
  name: example-workers
  namespace: clusters
spec:
  clusterName: example
  replicas: 3
`)
		updated, summary, err := bundleForPut(original, edited, "clusters")
		require.NoError(t, err)
		require.False(t, summary.hostedCluster)
		require.Equal(t, []string{"example-workers"}, summary.nodePools)
		require.Equal(t, "9", updated.HostedCluster.ResourceVersion)
		require.Equal(t, "4", updated.NodePools[0].ResourceVersion)
		require.Equal(t, int32(3), *updated.NodePools[0].Spec.Replicas)
	})

	t.Run("When the edited YAML omits resourceVersion, it should keep the fetched resourceVersion", func(t *testing.T) {
		edited := []byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
spec:
  infraID: infra-1
`)
		updated, summary, err := bundleForPut(original, edited, "clusters")
		require.NoError(t, err)
		require.True(t, summary.Empty())
		require.Equal(t, "9", updated.HostedCluster.ResourceVersion)
		require.Equal(t, "infra-1", updated.HostedCluster.Spec.InfraID)
	})

	t.Run("When a HostedCluster spec field changes, it should keep resourceVersion and the new value", func(t *testing.T) {
		edited := []byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
  resourceVersion: "1"
spec:
  infraID: changed-infra
`)
		updated, summary, err := bundleForPut(original, edited, "clusters")
		require.NoError(t, err)
		require.True(t, summary.hostedCluster)
		require.Equal(t, "9", updated.HostedCluster.ResourceVersion)
		require.Equal(t, "changed-infra", updated.HostedCluster.Spec.InfraID)
	})

	t.Run("When the YAML is invalid, it should return an error", func(t *testing.T) {
		_, _, err := bundleForPut(original, []byte("metadata: [\n"), "clusters")
		require.Error(t, err)
	})

	t.Run("When a new NodePool name is introduced, it should return an error", func(t *testing.T) {
		edited := []byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
spec:
  infraID: infra-1
---
apiVersion: hypershift.openshift.io/v1beta1
kind: NodePool
metadata:
  name: example-new
  namespace: clusters
spec:
  clusterName: example
  replicas: 1
`)
		_, _, err := bundleForPut(original, edited, "clusters")
		require.Error(t, err)
		require.Contains(t, err.Error(), "cannot add NodePool")
	})

	t.Run("When a NodePool document is omitted, it should exclude that pool from the PUT payload", func(t *testing.T) {
		twoPools := &ResourceBundle{
			HostedCluster: original.HostedCluster.DeepCopy(),
			NodePools: []hypershiftv1beta1.NodePool{
				original.NodePools[0],
				{
					TypeMeta: metav1.TypeMeta{APIVersion: "hypershift.openshift.io/v1beta1", Kind: "NodePool"},
					ObjectMeta: metav1.ObjectMeta{
						Name:            "example-infra",
						Namespace:       "clusters",
						ResourceVersion: "7",
					},
					Spec: hypershiftv1beta1.NodePoolSpec{
						ClusterName: "example",
						Replicas:    int32Ptr(1),
					},
				},
			},
		}
		edited := []byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
spec:
  infraID: infra-1
---
apiVersion: hypershift.openshift.io/v1beta1
kind: NodePool
metadata:
  name: example-workers
  namespace: clusters
spec:
  clusterName: example
  replicas: 3
`)
		updated, summary, err := bundleForPut(twoPools, edited, "clusters")
		require.NoError(t, err)
		require.Equal(t, []string{"example-workers"}, summary.nodePools)
		require.NoError(t, finalizePutBundle(twoPools, updated, summary))
		require.Len(t, updated.NodePools, 1)
		require.Equal(t, "example-workers", updated.NodePools[0].Name)
		require.Equal(t, int32(3), *updated.NodePools[0].Spec.Replicas)
	})

	t.Run("When the draft includes duplicate NodePool names, it should return an error", func(t *testing.T) {
		edited := []byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
spec:
  infraID: infra-1
---
apiVersion: hypershift.openshift.io/v1beta1
kind: NodePool
metadata:
  name: example-workers
  namespace: clusters
spec:
  clusterName: example
  replicas: 2
---
apiVersion: hypershift.openshift.io/v1beta1
kind: NodePool
metadata:
  name: example-workers
  namespace: clusters
spec:
  clusterName: example
  replicas: 3
`)
		_, _, err := bundleForPut(original, edited, "clusters")
		require.Error(t, err)
		require.Contains(t, err.Error(), "more than one NodePool")
	})

	t.Run("When ExtraObjects are on the GET bundle, it should copy them onto the PUT bundle", func(t *testing.T) {
		withExtras := &ResourceBundle{
			Namespace:     &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "clusters"}},
			HostedCluster: original.HostedCluster.DeepCopy(),
			NodePools:     original.NodePools,
			ExtraObjects: []runtime.RawExtension{{
				Raw: []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"user-ca-bundle","namespace":"clusters"}}`),
			}},
		}
		edited := []byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
spec:
  infraID: infra-1
`)
		updated, _, err := bundleForPut(withExtras, edited, "clusters")
		require.NoError(t, err)
		require.Equal(t, withExtras.ExtraObjects, updated.ExtraObjects)
		require.Equal(t, withExtras.Namespace.Name, updated.Namespace.Name)
	})

	t.Run("When the HostedCluster namespace changes, it should return an error", func(t *testing.T) {
		edited := []byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: other
spec:
  infraID: infra-1
`)
		_, _, err := bundleForPut(original, edited, "clusters")
		require.Error(t, err)
		require.Contains(t, err.Error(), "namespace")
		require.Contains(t, err.Error(), "other")
	})

	t.Run("When a NodePool namespace changes, it should return an error", func(t *testing.T) {
		edited := []byte(`apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
spec:
  infraID: infra-1
---
apiVersion: hypershift.openshift.io/v1beta1
kind: NodePool
metadata:
  name: example-workers
  namespace: other
spec:
  clusterName: example
  replicas: 2
`)
		_, _, err := bundleForPut(original, edited, "clusters")
		require.Error(t, err)
		require.Contains(t, err.Error(), "NodePool")
		require.Contains(t, err.Error(), "namespace")
	})

	t.Run("When a literal YAML block contains a hash line, it should keep that line", func(t *testing.T) {
		edited := []byte(`# Edit HostedCluster and NodePool objects below.
apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
  annotations:
    example.com/ca: |
      # keep this hash
      -----BEGIN CERTIFICATE-----
spec:
  infraID: infra-1
`)
		updated, summary, err := bundleForPut(original, edited, "clusters")
		require.NoError(t, err)
		require.True(t, summary.hostedCluster)
		require.Contains(t, updated.HostedCluster.Annotations["example.com/ca"], "# keep this hash")
	})
}

func TestRequireEditNamespace(t *testing.T) {
	t.Run("When the edited namespace is empty, it should keep the GET namespace", func(t *testing.T) {
		ns, err := requireEditNamespace("HostedCluster", "example", "", "clusters", "clusters")
		require.NoError(t, err)
		require.Equal(t, "clusters", ns)
	})

	t.Run("When the edited namespace matches GET and --namespace, it should return that namespace", func(t *testing.T) {
		ns, err := requireEditNamespace("HostedCluster", "example", "clusters", "clusters", "clusters")
		require.NoError(t, err)
		require.Equal(t, "clusters", ns)
	})

	t.Run("When the edited namespace differs from GET, it should return an error", func(t *testing.T) {
		_, err := requireEditNamespace("HostedCluster", "example", "other", "clusters", "clusters")
		require.Error(t, err)
		require.Contains(t, err.Error(), "cannot be changed")
	})

	t.Run("When the edited namespace differs from --namespace, it should return an error", func(t *testing.T) {
		_, err := requireEditNamespace("NodePool", "example-workers", "clusters", "clusters", "guest")
		require.Error(t, err)
		require.Contains(t, err.Error(), "--namespace")
	})
}

func int32Ptr(v int32) *int32 { return &v }

func TestEditChangeSummary_Empty(t *testing.T) {
	t.Run("When the summary has no changes, it should return true", func(t *testing.T) {
		require.True(t, editChangeSummary{}.Empty())
	})
}

func TestEditChangeSummary_Lines(t *testing.T) {
	t.Run("When node pools changed, it should name each pool", func(t *testing.T) {
		lines := editChangeSummary{hostedCluster: true, nodePools: []string{"a", "b"}}.Lines()
		require.Contains(t, lines, "hostedcluster edited")
		require.Contains(t, lines, "nodepool/a edited")
		require.Contains(t, lines, "nodepool/b edited")
	})
}

func TestCommentErrorLines(t *testing.T) {
	t.Run("When the error has multiple lines, it should prefix every line", func(t *testing.T) {
		got := commentErrorLines("first\nsecond")
		require.Contains(t, got, "# ERROR applying last save:\n")
		require.Contains(t, got, "# first\n")
		require.Contains(t, got, "# second\n")
	})
}

func TestSplitEditorArgs(t *testing.T) {
	t.Run("When the editor path is quoted and contains spaces, it should stay one argument", func(t *testing.T) {
		parts, err := splitEditorArgs(`"/Applications/Visual Studio Code.app/Contents/Resources/app/bin/code" --wait`)
		require.NoError(t, err)
		require.Equal(t, []string{"/Applications/Visual Studio Code.app/Contents/Resources/app/bin/code", "--wait"}, parts)
	})

	t.Run("When the editor is whitespace, it should return an error", func(t *testing.T) {
		_, err := splitEditorArgs("   ")
		require.Error(t, err)
	})

	t.Run("When the editor command has repeated spaces, it should not produce empty arguments", func(t *testing.T) {
		parts, err := splitEditorArgs("code  --wait")
		require.NoError(t, err)
		require.Equal(t, []string{"code", "--wait"}, parts)
	})
}

func TestLookupAllowedEditor(t *testing.T) {
	t.Run("When the editor is on PATH, it should resolve to an absolute path", func(t *testing.T) {
		path, err := lookupAllowedEditor("true")
		require.NoError(t, err)
		require.FileExists(t, path)
	})

	t.Run("When the editor is not allowlisted, it should return an error", func(t *testing.T) {
		_, err := lookupAllowedEditor("editor.sh")
		require.Error(t, err)
		require.Contains(t, err.Error(), "not allowed")
	})
}

func TestValidateEditorExtraArgs(t *testing.T) {
	t.Run("When the editor flags are allowlisted, it should return nil", func(t *testing.T) {
		require.NoError(t, validateEditorExtraArgs([]string{"--wait"}))
	})

	t.Run("When the editor argv contains a path-like argument, it should return an error", func(t *testing.T) {
		err := validateEditorExtraArgs([]string{"/tmp/evil"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "not an allowed flag")
	})

	t.Run("When the editor argv contains a newline, it should return an error", func(t *testing.T) {
		err := validateEditorExtraArgs([]string{"--wait\n"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid characters")
	})
}

func TestResolveEditor(t *testing.T) {
	t.Run("When VISUAL is set, it should use VISUAL", func(t *testing.T) {
		t.Setenv("VISUAL", "code --wait")
		t.Setenv("EDITOR", "vi")
		require.Equal(t, "code --wait", resolveEditor())
	})

	t.Run("When VISUAL is whitespace, it should use EDITOR", func(t *testing.T) {
		t.Setenv("VISUAL", "  ")
		t.Setenv("EDITOR", "nano")
		require.Equal(t, "nano", resolveEditor())
	})

	t.Run("When VISUAL and EDITOR are unset, it should use the platform default", func(t *testing.T) {
		t.Setenv("VISUAL", "")
		t.Setenv("EDITOR", "")
		if goruntime.GOOS == "windows" {
			require.Equal(t, "notepad", resolveEditor())
			return
		}
		require.Equal(t, "vi", resolveEditor())
	})
}

func TestRoundTripHostedCluster(t *testing.T) {
	t.Run("When the HostedCluster round-trips through YAML, it should preserve name", func(t *testing.T) {
		hc := &hypershiftv1beta1.HostedCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
			Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "infra-1"},
		}
		got, err := roundTripHostedCluster(hc)
		require.NoError(t, err)
		require.Equal(t, "example", got.Name)
		require.Equal(t, "infra-1", got.Spec.InfraID)
	})
}

func TestRoundTripNodePool(t *testing.T) {
	t.Run("When the NodePool round-trips through YAML, it should preserve replicas", func(t *testing.T) {
		np := &hypershiftv1beta1.NodePool{
			ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: "clusters"},
			Spec: hypershiftv1beta1.NodePoolSpec{
				ClusterName: "example",
				Replicas:    int32Ptr(2),
			},
		}
		got, err := roundTripNodePool(np)
		require.NoError(t, err)
		require.Equal(t, int32(2), *got.Spec.Replicas)
	})
}

func TestMarshalBundleForEdit(t *testing.T) {
	t.Run("When the bundle has a HostedCluster and NodePool, it should render both documents", func(t *testing.T) {
		out, err := marshalBundleForEdit(&ResourceBundle{
			HostedCluster: &hypershiftv1beta1.HostedCluster{
				TypeMeta:   metav1.TypeMeta{Kind: "HostedCluster", APIVersion: "hypershift.openshift.io/v1beta1"},
				ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters"},
			},
			NodePools: []hypershiftv1beta1.NodePool{{
				TypeMeta:   metav1.TypeMeta{Kind: "NodePool", APIVersion: "hypershift.openshift.io/v1beta1"},
				ObjectMeta: metav1.ObjectMeta{Name: "example-workers", Namespace: "clusters"},
			}},
		}, "local-cluster")
		require.NoError(t, err)
		require.Contains(t, string(out), "kind: HostedCluster")
		require.Contains(t, string(out), "kind: NodePool")
		require.Contains(t, string(out), "---")
		require.Contains(t, string(out), "local-cluster")
	})

	t.Run("When the bundle is missing hostedCluster, it should return an error", func(t *testing.T) {
		_, err := marshalBundleForEdit(&ResourceBundle{}, "local-cluster")
		require.Error(t, err)
	})
}

func TestOpenInEditor(t *testing.T) {
	t.Run("When the editor makes no changes, it should report unchanged", func(t *testing.T) {
		t.Setenv("VISUAL", "")
		t.Setenv("EDITOR", "true")
		edited, changed, err := openInEditor(context.Background(), []byte("hello\n"))
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, []byte("hello\n"), edited)
	})

	t.Run("When the editor exits with an error, it should return that error", func(t *testing.T) {
		t.Setenv("VISUAL", "")
		t.Setenv("EDITOR", "false")
		_, _, err := openInEditor(context.Background(), []byte("hello\n"))
		require.Error(t, err)
		require.Contains(t, err.Error(), "editor")
	})
}

func TestSaveEditDraft(t *testing.T) {
	t.Run("When content is written, it should return a readable path", func(t *testing.T) {
		path, err := saveEditDraft([]byte("draft\n"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.Remove(path) })
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, []byte("draft\n"), got)
	})
}

func TestConflictWithDraft(t *testing.T) {
	t.Run("When a conflict occurs, it should include the draft path", func(t *testing.T) {
		edited := []byte("apiVersion: hypershift.openshift.io/v1beta1\nkind: HostedCluster\n")
		err := conflictWithDraft("example", edited, &conflictError{name: "example", detail: "changed"})
		draftPath := readConflictDraftPath(t, err)
		require.Contains(t, err.Error(), "HTTP 409")
		t.Cleanup(func() { _ = os.Remove(draftPath) })
		got, readErr := os.ReadFile(draftPath)
		require.NoError(t, readErr)
		require.Equal(t, edited, got)
	})
}

func TestNewEditCommand(t *testing.T) {
	t.Run("When --version-check is omitted, it should default to false", func(t *testing.T) {
		cmd := newEditCommand(&Options{})
		require.NoError(t, cmd.ParseFlags(nil))
		val, err := cmd.Flags().GetBool("version-check")
		require.NoError(t, err)
		require.False(t, val)
	})
}

func TestRunEdit(t *testing.T) {
	t.Run("When hosting-cluster is omitted, it should return an error", func(t *testing.T) {
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		err := runEdit(cmd, &Options{Namespace: "clusters"}, "example", true)
		require.Error(t, err)
		require.Contains(t, err.Error(), "--hosting-cluster")
	})

	t.Run("When version-check is enabled and the operator version differs, it should return an error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isHostingVersionMetadataRequest(r) {
				_, _ = w.Write([]byte(`{"serverVersion":"operator-other-build"}`))
				return
			}
			http.Error(w, "unexpected", http.StatusBadRequest)
		}))
		defer server.Close()
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		err := runEdit(cmd, &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", true)
		require.Error(t, err)
		require.Contains(t, err.Error(), "version mismatch")
	})

	t.Run("When the HostedCluster is not found, it should return an error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isHostingVersionMetadataRequest(r) {
				writeHostingVersionMetadataOK(w)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		err := runEdit(cmd, &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", true)
		require.Error(t, err)
		require.Contains(t, err.Error(), "was not found")
	})

	t.Run("When the editor makes no changes, it should cancel", func(t *testing.T) {
		t.Setenv("VISUAL", "")
		t.Setenv("EDITOR", "true")
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isHostingVersionMetadataRequest(r) {
				writeHostingVersionMetadataOK(w)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hostedCluster": map[string]any{"metadata": map[string]any{"name": "example", "namespace": "clusters", "resourceVersion": "9"}},
			})
		}))
		defer server.Close()
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetContext(context.Background())
		cmd.SetOut(&out)
		err := runEdit(cmd, &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", true)
		require.NoError(t, err)
		require.Contains(t, out.String(), "canceled")
	})

	t.Run("When the editor changes the HostedCluster, it should PUT the bundle", func(t *testing.T) {
		stubOpenInEditor(t, []byte(editedHostedClusterYAML), true)

		var putBody ResourceBundle
		var putDecodeErr error
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isHostingVersionMetadataRequest(r) {
				writeHostingVersionMetadataOK(w)
				return
			}
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"hostedCluster": map[string]any{
						"apiVersion": "hypershift.openshift.io/v1beta1",
						"kind":       "HostedCluster",
						"metadata":   map[string]any{"name": "example", "namespace": "clusters", "resourceVersion": "9"},
						"spec":       map[string]any{"infraID": "infra-1"},
					},
				})
			case http.MethodPut:
				if err := json.NewDecoder(r.Body).Decode(&putBody); err != nil {
					putDecodeErr = err
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusOK)
			default:
				http.Error(w, "unexpected", http.StatusBadRequest)
			}
		}))
		defer server.Close()

		var out bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := &cobra.Command{}
		cmd.SetContext(ctx)
		cmd.SetOut(&out)
		err := runEdit(cmd, &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}, "example", true)
		require.NoError(t, err)
		require.NoError(t, putDecodeErr)
		require.Equal(t, "changed-infra", putBody.HostedCluster.Spec.InfraID)
		require.Equal(t, "9", putBody.HostedCluster.ResourceVersion)
		require.Contains(t, out.String(), "hostedcluster edited")
	})

	t.Run("When the proxy returns a conflict, it should save a draft", testRunEditConflict)
	t.Run("When version-check is disabled, it should skip version metadata", testRunEditVersionCheckDisabled)
	t.Run("When the proxy PUT fails once with a client error, it should re-GET and retry after showing the error", testRunEditProxyPUTRetry)
	t.Run("When the proxy PUT fails with 5xx, it should fail fast without re-GET retries", testRunEditPut5xxFailsFast)
	t.Run("When the user closes the editor after a rejected PUT, it should return an error", testRunEditCloseAfterPUTRejection)
	t.Run("When the edited file has no effective changes, it should stop", testRunEditNoEffectiveChanges)
	t.Run("When the editor deletes a field, it should stay deleted in the PUT wire", testRunEditDeletedFieldStaysDeleted)
}

func testRunEditDeletedFieldStaysDeleted(t *testing.T) {
	// The fetched HostedCluster has two labels; the user deletes "team" and
	// keeps "keep". The PUT wire must drop "team", keep "keep", keep the
	// resourceVersion, and still preserve the unknown-to-the-CLI field.
	editedYAML := `apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
  labels:
    keep: "yes"
spec:
  infraID: infra-1
`
	stubOpenInEditor(t, []byte(editedYAML), true)

	var putHostedCluster string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHostingVersionMetadataRequest(r) {
			writeHostingVersionMetadataOK(w)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hostedCluster": map[string]any{
					"apiVersion": "hypershift.openshift.io/v1beta1",
					"kind":       "HostedCluster",
					"metadata": map[string]any{
						"name":            "example",
						"namespace":       "clusters",
						"resourceVersion": "9",
						"labels":          map[string]any{"team": "x", "keep": "yes"},
					},
					"spec": map[string]any{"infraID": "infra-1", "unknownFuture": "stay"},
				},
			})
		case http.MethodPut:
			var body map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			putHostedCluster = string(body["hostedCluster"])
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	err := runEdit(cmd, &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, "example", true)
	require.NoError(t, err)
	require.NotEmpty(t, putHostedCluster)
	require.NotContains(t, putHostedCluster, `"team"`)
	require.Contains(t, putHostedCluster, `"keep":"yes"`)
	require.Contains(t, putHostedCluster, `"unknownFuture":"stay"`)
	require.Contains(t, putHostedCluster, `"resourceVersion":"9"`)
	require.Contains(t, out.String(), "hostedcluster edited")
}

func readConflictDraftPath(t *testing.T, err error) string {
	t.Helper()
	require.Error(t, err)
	require.Contains(t, err.Error(), "written to ")
	parts := strings.Split(err.Error(), "written to ")
	require.Len(t, parts, 2)
	return strings.TrimSpace(parts[1])
}

func testRunEditVersionCheckDisabled(t *testing.T) {
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "true")
	versionCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHostingVersionMetadataRequest(r) {
			versionCalls++
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"hostedCluster": map[string]any{"metadata": map[string]any{"name": "example", "namespace": "clusters", "resourceVersion": "9"}},
		})
	}))
	defer server.Close()
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := runEdit(cmd, &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, "example", false)
	require.NoError(t, err)
	require.Zero(t, versionCalls)
	require.Contains(t, out.String(), "canceled")
}

func testRunEditProxyPUTRetry(t *testing.T) {
	stubOpenInEditorSequence(t, []openInEditorStubCall{
		{edited: []byte(editedHostedClusterYAML), changed: true},
		{edited: []byte(editedHostedClusterYAML), changed: true},
	})

	putAttempts := 0
	getAttempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHostingVersionMetadataRequest(r) {
			writeHostingVersionMetadataOK(w)
			return
		}
		switch r.Method {
		case http.MethodGet:
			getAttempts++
			rv := "9"
			if getAttempts > 1 {
				rv = "10"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hostedCluster": map[string]any{
					"apiVersion": "hypershift.openshift.io/v1beta1",
					"kind":       "HostedCluster",
					"metadata":   map[string]any{"name": "example", "namespace": "clusters", "resourceVersion": rv},
					"spec":       map[string]any{"infraID": "infra-1"},
				},
			})
		case http.MethodPut:
			putAttempts++
			if putAttempts == 1 {
				http.Error(w, "bad field", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	err := runEdit(cmd, &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, "example", true)
	require.NoError(t, err)
	require.Equal(t, 2, putAttempts)
	require.GreaterOrEqual(t, getAttempts, 2)
	require.Contains(t, out.String(), "hostedcluster edited")
}

func testRunEditPut5xxFailsFast(t *testing.T) {
	stubOpenInEditor(t, []byte(editedHostedClusterYAML), true)

	putAttempts := 0
	getAttempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHostingVersionMetadataRequest(r) {
			writeHostingVersionMetadataOK(w)
			return
		}
		switch r.Method {
		case http.MethodGet:
			getAttempts++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hostedCluster": map[string]any{
					"apiVersion": "hypershift.openshift.io/v1beta1",
					"kind":       "HostedCluster",
					"metadata":   map[string]any{"name": "example", "namespace": "clusters", "resourceVersion": "9"},
					"spec":       map[string]any{"infraID": "infra-1"},
				},
			})
		case http.MethodPut:
			putAttempts++
			http.Error(w, "temporary", http.StatusBadGateway)
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runEdit(cmd, &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, "example", true)
	require.Error(t, err)
	require.Equal(t, 1, putAttempts)
	require.Equal(t, 1, getAttempts)
	require.Contains(t, err.Error(), "502")
	require.Contains(t, err.Error(), "re-run `hcp from-hub edit")
	// The edited YAML must survive as a draft, same as the 409 path.
	require.Contains(t, err.Error(), "unsaved draft written to")
	draftPath := strings.SplitN(err.Error(), "unsaved draft written to ", 2)[1]
	draft, readErr := os.ReadFile(draftPath)
	require.NoError(t, readErr)
	require.Contains(t, string(draft), "kind: HostedCluster")
	t.Cleanup(func() {
		_ = os.Remove(draftPath)
	})
}

func testRunEditCloseAfterPUTRejection(t *testing.T) {
	stubOpenInEditorSequence(t, []openInEditorStubCall{
		{edited: []byte(editedHostedClusterYAML), changed: true},
		{changed: false},
	})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHostingVersionMetadataRequest(r) {
			writeHostingVersionMetadataOK(w)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hostedCluster": map[string]any{
					"apiVersion": "hypershift.openshift.io/v1beta1",
					"kind":       "HostedCluster",
					"metadata":   map[string]any{"name": "example", "namespace": "clusters", "resourceVersion": "9"},
					"spec":       map[string]any{"infraID": "infra-1"},
				},
			})
		case http.MethodPut:
			http.Error(w, "bad field", http.StatusBadRequest)
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	err := runEdit(cmd, &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, "example", true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "rejected the last save")
	require.Contains(t, err.Error(), "400")
	require.Contains(t, err.Error(), "unsaved draft written to")
	draftPath := strings.SplitN(err.Error(), "unsaved draft written to ", 2)[1]
	t.Cleanup(func() {
		_ = os.Remove(draftPath)
	})
}

func testRunEditNoEffectiveChanges(t *testing.T) {
	bundle := &ResourceBundle{
		HostedCluster: &hypershiftv1beta1.HostedCluster{
			TypeMeta:   metav1.TypeMeta{APIVersion: "hypershift.openshift.io/v1beta1", Kind: "HostedCluster"},
			ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "clusters", ResourceVersion: "9"},
			Spec:       hypershiftv1beta1.HostedClusterSpec{InfraID: "infra-1"},
		},
	}
	fixtureYAML, err := marshalBundleForEdit(bundle, "local-cluster")
	require.NoError(t, err)
	editedYAML := append(slices.Clone(fixtureYAML), '\n', '#', ' ', 'E', 'x', 't', 'r', 'a', '\n')
	stubOpenInEditor(t, editedYAML, true)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHostingVersionMetadataRequest(r) {
			writeHostingVersionMetadataOK(w)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"hostedCluster": map[string]any{
				"apiVersion": "hypershift.openshift.io/v1beta1",
				"kind":       "HostedCluster",
				"metadata":   map[string]any{"name": "example", "namespace": "clusters", "resourceVersion": "9"},
				"spec":       map[string]any{"infraID": "infra-1"},
			},
		})
	}))
	defer server.Close()

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	err = runEdit(cmd, &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, "example", true)
	require.NoError(t, err)
	require.Contains(t, out.String(), "No effective changes")
}

func testRunEditConflict(t *testing.T) {
	stubOpenInEditor(t, []byte(editedHostedClusterYAML), true)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHostingVersionMetadataRequest(r) {
			writeHostingVersionMetadataOK(w)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hostedCluster": map[string]any{
					"apiVersion": "hypershift.openshift.io/v1beta1",
					"kind":       "HostedCluster",
					"metadata":   map[string]any{"name": "example", "namespace": "clusters", "resourceVersion": "9"},
					"spec":       map[string]any{"infraID": "infra-1"},
				},
			})
		case http.MethodPut:
			http.Error(w, "object modified", http.StatusConflict)
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	err := runEdit(cmd, &Options{
		testProxyURL:   server.URL,
		HostingCluster: "local-cluster",
		Namespace:      "clusters",
	}, "example", true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "HTTP 409")
	draftPath := readConflictDraftPath(t, err)
	t.Cleanup(func() { _ = os.Remove(draftPath) })
	got, readErr := os.ReadFile(draftPath)
	require.NoError(t, readErr)
	require.Contains(t, string(got), "changed-infra")
}
