package fromhub

import (
	"net/http"
	"strings"

	"github.com/openshift/hypershift/support/supportedversion"
)

func isHostingVersionMetadataRequest(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/version")
}

func writeHostingVersionMetadataOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"serverVersion":"` + supportedversion.GetRevision() + `"}`))
}
