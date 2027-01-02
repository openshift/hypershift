package fromhub

import (
	"encoding/json"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// CreateRequest is the wire format for POST .../hostedclusters.
// It matches the server-side CreateRequest in hcp_proxy.go.
type CreateRequest struct {
	// HostedCluster is required.
	HostedCluster *hypershiftv1beta1.HostedCluster `json:"hostedCluster"`

	// NodePools is the list of NodePools to create (--render may produce more than one).
	NodePools []*hypershiftv1beta1.NodePool `json:"nodePools,omitempty"`

	// Secrets holds every Secret that --render-sensitive outputs:
	// pull-secret, ssh-key, and any cloud-platform credential secrets.
	// Each Secret is created on the spoke before the HostedCluster.
	Secrets []corev1.Secret `json:"secrets,omitempty"`

	// ExtraObjects holds any other non-secret object emitted by a platform's
	// GenerateResources() (for example the user-ca-bundle ConfigMap from
	// --additional-trust-bundle) that doesn't have a dedicated field above.
	// The server creates each one verbatim on the hosting cluster, in the
	// given order, before the HostedCluster.
	ExtraObjects []runtime.RawExtension `json:"extraObjects,omitempty"`
}

// ResourceBundle is the wire format for GET/PUT .../hostedclusters/{name}.
// It matches the server-side ResourceBundle in hypershift-addon-operator hcp_proxy.go.
// Secrets are not included in GET responses.
type ResourceBundle struct {
	Namespace     *corev1.Namespace                `json:"namespace,omitempty"`
	HostedCluster *hypershiftv1beta1.HostedCluster `json:"hostedCluster"`
	NodePools     []hypershiftv1beta1.NodePool     `json:"nodePools,omitempty"`
	ExtraObjects  []runtime.RawExtension           `json:"extraObjects,omitempty"`

	// getSource holds the raw proxy GET body so PUT can preserve fields the CLI
	// types do not model. It is not part of the wire format.
	getSource []byte

	// hostedClusterWire and nodePoolWire hold merged GET JSON for PUT when present,
	// so unknown API fields survive without another typed round trip.
	hostedClusterWire json.RawMessage
	nodePoolWire      map[string]json.RawMessage
}

// MarshalJSON sends merged wire JSON when available so PUT preserves unmodeled fields.
func (b *ResourceBundle) MarshalJSON() ([]byte, error) {
	if b == nil {
		return []byte("null"), nil
	}
	type wire struct {
		Namespace     *corev1.Namespace      `json:"namespace,omitempty"`
		HostedCluster json.RawMessage        `json:"hostedCluster,omitempty"`
		NodePools     []json.RawMessage      `json:"nodePools,omitempty"`
		ExtraObjects  []runtime.RawExtension `json:"extraObjects,omitempty"`
	}
	out := wire{
		Namespace:    b.Namespace,
		ExtraObjects: b.ExtraObjects,
	}
	if len(b.hostedClusterWire) > 0 {
		out.HostedCluster = b.hostedClusterWire
	} else if b.HostedCluster != nil {
		raw, err := json.Marshal(b.HostedCluster)
		if err != nil {
			return nil, err
		}
		out.HostedCluster = raw
	}
	for i := range b.NodePools {
		np := b.NodePools[i]
		if b.nodePoolWire != nil {
			if raw, ok := b.nodePoolWire[np.Name]; ok && len(raw) > 0 {
				out.NodePools = append(out.NodePools, raw)
				continue
			}
		}
		raw, err := json.Marshal(np)
		if err != nil {
			return nil, err
		}
		out.NodePools = append(out.NodePools, raw)
	}
	return json.Marshal(out)
}
