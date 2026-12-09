package observer

import (
	"context"
	"fmt"
	"os"

	hyperapi "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/pdbdrain"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/spf13/cobra"
)

type options struct {
	namespace             string
	hostedControlPlane    string
	hostedControlPlaneUID string
	targetKubeconfig      string
}

// NewCommand runs one diagnostics observer for a hosted control plane.
func NewCommand() *cobra.Command {
	opts := options{}
	cmd := &cobra.Command{
		Use:   commandName,
		Short: "Collect data plane diagnostics for one hosted cluster",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return opts.run(ctrl.SetupSignalHandler())
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&opts.namespace, "namespace", "", "Namespace of the hosted control plane on the management cluster")
	flags.StringVar(&opts.hostedControlPlane, "hosted-control-plane", "", "Name of the hosted control plane")
	flags.StringVar(&opts.hostedControlPlaneUID, "hosted-control-plane-uid", "", "UID of the hosted control plane")
	flags.StringVar(&opts.targetKubeconfig, "target-kubeconfig", "", "Path to the guest cluster kubeconfig")
	return cmd
}

func (o options) run(ctx context.Context) error {
	if o.namespace == "" || o.hostedControlPlane == "" || o.hostedControlPlaneUID == "" || o.targetKubeconfig == "" {
		return fmt.Errorf("--namespace, --hosted-control-plane, --hosted-control-plane-uid, and --target-kubeconfig are required")
	}

	managementConfig, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("load management cluster configuration: %w", err)
	}
	managementConfig.UserAgent = commandName
	managementConfig.Timeout = requestTimeout
	management, err := crclient.New(managementConfig, crclient.Options{Scheme: hyperapi.Scheme})
	if err != nil {
		return fmt.Errorf("construct management cluster client: %w", err)
	}

	// Load the guest endpoint and trust configuration once per pod. Client-go
	// refreshes the bearer token from the mounted token file.
	kubeconfig, err := os.ReadFile(o.targetKubeconfig)
	if err != nil {
		return fmt.Errorf("read guest kubeconfig: %w", err)
	}
	guestConfig, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return fmt.Errorf("load guest kubeconfig: %w", err)
	}
	guestConfig.UserAgent = commandName
	guestConfig.Timeout = requestTimeout
	guest, err := crclient.New(guestConfig, crclient.Options{})
	if err != nil {
		return fmt.Errorf("construct guest cluster client: %w", err)
	}

	worker := observer{
		managementReader:        management,
		managementWriter:        management.Status(),
		guestReader:             guest,
		hostedControlPlane:      types.NamespacedName{Namespace: o.namespace, Name: o.hostedControlPlane},
		expectedControlPlaneUID: types.UID(o.hostedControlPlaneUID),
		excludedNamespaces:      pdbdrain.PlatformNamespacePrefixes("redhat-,open-cluster-management"),
	}
	return worker.Start(ctx)
}
