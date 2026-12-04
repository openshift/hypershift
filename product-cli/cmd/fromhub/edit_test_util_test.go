package fromhub

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/openshift/hypershift/support/supportedversion"
)

const editedHostedClusterYAML = `apiVersion: hypershift.openshift.io/v1beta1
kind: HostedCluster
metadata:
  name: example
  namespace: clusters
spec:
  infraID: changed-infra
`

func stubOpenInEditor(t *testing.T, edited []byte, changed bool) {
	t.Helper()
	orig := openInEditorFn
	t.Cleanup(func() { openInEditorFn = orig })
	openInEditorFn = func(_ context.Context, content []byte) ([]byte, bool, error) {
		if !changed {
			return content, false, nil
		}
		return edited, true, nil
	}
}

func isHostingVersionMetadataRequest(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/version")
}

func writeHostingVersionMetadataOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"serverVersion":"` + supportedversion.GetRevision() + `"}`))
}
