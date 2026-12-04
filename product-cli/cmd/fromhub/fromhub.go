// Package fromhub implements hcp from-hub (create, edit, delete via the HCP proxy).
//
// Implementation and tests for this feature belong in this directory only.
// Do not change cmd/cluster/aws, product-cli/cmd/cluster/aws, or other shared
// create paths; from-hub-specific behavior (for example AWS OIDC S3 flags) is
// wired here via fromHubOIDCClientProvider and local flags.
package fromhub

import "github.com/spf13/cobra"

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
}

// NewCommand returns the cobra.Command for 'hcp from-hub'.
func NewCommand() *cobra.Command {
	opts := &Options{Namespace: "clusters"}

	cmd := &cobra.Command{
		Use:          "from-hub",
		Short:        "Manage HostedClusters via the hub proxy API (hcp.ocm.io/v1alpha1)",
		SilenceUsage: true,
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

	return cmd
}
