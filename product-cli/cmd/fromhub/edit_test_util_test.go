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
	stubOpenInEditorSequence(t, []openInEditorStubCall{{edited: edited, changed: changed}})
}

type openInEditorStubCall struct {
	edited  []byte
	changed bool
}

func stubOpenInEditorSequence(t *testing.T, calls []openInEditorStubCall) {
	t.Helper()
	orig := openInEditorFn
	t.Cleanup(func() { openInEditorFn = orig })
	call := 0
	openInEditorFn = func(_ context.Context, content []byte) ([]byte, bool, error) {
		if call >= len(calls) {
			return content, false, nil
		}
		c := calls[call]
		call++
		if !c.changed {
			return content, false, nil
		}
		return c.edited, true, nil
	}
}

func isHostingVersionMetadataRequest(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/version")
}

func writeHostingVersionMetadataOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"serverVersion":"` + supportedversion.GetRevision() + `"}`))
}
