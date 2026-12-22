package cvowithchecker

import (
	"github.com/openshift/hypershift/control-plane-operator/controllers/hostedcontrolplane/manifests"
	api "github.com/openshift/hypershift/support/api"
	"github.com/openshift/hypershift/support/config"
	component "github.com/openshift/hypershift/support/controlplane-component"

	"k8s.io/client-go/tools/clientcmd"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// guestClient uses the service-network API so discovery and preparation do not
// depend on guest workers or a ready CVO.
func guestClient(cp component.ControlPlaneContext) (client.Client, error) {
	secret := manifests.KASServiceKubeconfigSecret(cp.HCP.Namespace)
	if err := cp.Client.Get(cp, client.ObjectKeyFromObject(secret), secret); err != nil {
		return nil, err
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(secret.Data[config.KubeconfigKey])
	if err != nil {
		return nil, err
	}
	return client.New(cfg, client.Options{Scheme: api.Scheme})
}
