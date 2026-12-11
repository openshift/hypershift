// Package fromhub implements hcp from-hub (create, edit, delete via the HCP proxy).
//
// It is shipped as the standalone hcp-from-hub binary, which the hcp CLI
// dispatches to as a plugin when a user runs "hcp from-hub ...".
//
// Implementation and tests for this feature belong in this directory only.
// Do not change cmd/cluster/aws, product-cli/cmd/cluster/aws, or other shared
// create paths; from-hub-specific behavior (for example AWS OIDC S3 flags) is
// wired here via fromHubOIDCClientProvider and local flags.
package fromhub

import (
	"net/http"

	cliversion "github.com/openshift/hypershift/cmd/version"

	"github.com/spf13/cobra"
)

// Options holds the shared flags for all hcp from-hub subcommands.
type Options struct {
	Kubeconfig     string
	HostingCluster string
	Namespace      string
	Context        string

	// testProxyURL, when set, sends requests to this URL with a default HTTP
	// client instead of the hub kube-apiserver. Unit tests use this with
	// httptest.Server.
	testProxyURL string

	// httpClient and proxyHost cache the built proxy client, so poll loops and
	// edit retries reuse one connection pool instead of re-reading the
	// kubeconfig and rebuilding the TLS transport (which re-runs exec
	// credential plugins) on every request. Built lazily by buildHTTPClient.
	httpClient *http.Client
	proxyHost  string
}

// NewCommand returns the cobra.Command for 'hcp from-hub'.
func NewCommand() *cobra.Command {
	opts := &Options{Namespace: "clusters"}

	cmd := &cobra.Command{
		Use:          "hcp-from-hub",
		Short:        "Manage HostedClusters via the hub proxy API (hcp.ocm.io/v1alpha1)",
		SilenceUsage: true,
		Annotations: map[string]string{
			// Invoked as "hcp from-hub" through the hcp plugin mechanism, so
			// render help and usage with that command path.
			cobra.CommandDisplayNameAnnotation: "hcp from-hub",
		},
		Run: func(cmd *cobra.Command, args []string) {
			_ = cmd.Help()
		},
	}

	// Persistent flags scoped to this group only — not on the root hcp command
	f := cmd.PersistentFlags()
	f.StringVar(&opts.Kubeconfig, "hub-kubeconfig", "",
		"Path to hub kubeconfig (defaults to $KUBECONFIG or ~/.kube/config)")
	f.StringVar(&opts.HostingCluster, "hosting-cluster", "",
		"Name of the hosting ManagedCluster (required for most commands)")
	f.StringVar(&opts.Namespace, "namespace", "clusters",
		"Namespace for HostedCluster resources")
	f.StringVar(&opts.Context, "context", "",
		"Kubeconfig context to use")

	cmd.AddCommand(newCreateCommand(opts))
	cmd.AddCommand(newDeleteCommand(opts))
	cmd.AddCommand(newEditCommand(opts))
	cmd.AddCommand(cliversion.NewVersionCommand())

	return cmd
}
