package fromhub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openshift/hypershift/support/supportedversion"

	"github.com/stretchr/testify/require"
)

func TestEnsureCLIVersionMatchesHostingMeta(t *testing.T) {
	t.Run("When serverVersion matches the CLI revision, it should return nil", func(t *testing.T) {
		require.NoError(t, ensureCLIVersionMatchesHostingMeta(hostingVersionMetadata{
			ServerVersion: supportedversion.GetRevision(),
		}))
	})

	t.Run("When serverVersion is empty, it should return an error", func(t *testing.T) {
		err := ensureCLIVersionMatchesHostingMeta(hostingVersionMetadata{})
		require.Error(t, err)
		require.Contains(t, err.Error(), "serverVersion")
	})

	t.Run("When serverVersion differs, it should return a version mismatch error", func(t *testing.T) {
		err := ensureCLIVersionMatchesHostingMeta(hostingVersionMetadata{ServerVersion: "other-build"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "version mismatch")
	})
}

func TestEnsureCLIVersionMatchesHosting(t *testing.T) {
	t.Run("When the proxy returns matching metadata, it should return nil", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"serverVersion":"` + supportedversion.GetRevision() + `"}`))
		}))
		defer server.Close()
		require.NoError(t, ensureCLIVersionMatchesHosting(context.Background(), &Options{
			testProxyURL:   server.URL,
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		}))
	})

	t.Run("When the proxy is unreachable, it should return an error", func(t *testing.T) {
		err := ensureCLIVersionMatchesHosting(context.Background(), &Options{
			testProxyURL:   "http://127.0.0.1:1",
			HostingCluster: "local-cluster",
			Namespace:      "clusters",
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "version metadata")
	})
}
