package fromhub

import (
	"encoding/json"
	"fmt"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

type bundleSourceEnvelope struct {
	HostedCluster json.RawMessage   `json:"hostedCluster"`
	NodePools     []json.RawMessage `json:"nodePools"`
}

// finalizePutBundle filters the PUT payload to changed NodePools and merges the
// edited objects into the GET JSON so unknown API fields survive the round trip.
func finalizePutBundle(fetched *ResourceBundle, put *ResourceBundle, summary editChangeSummary) error {
	if put == nil || summary.Empty() {
		return nil
	}
	put.NodePools = filterNodePoolsForPut(put.NodePools, summary)
	if !summary.hostedCluster {
		put.HostedCluster = nil
		put.hostedClusterWire = nil
	}
	if len(fetched.getSource) == 0 {
		return nil
	}
	return mergePutBundleFromSource(fetched.getSource, put, summary)
}

func filterNodePoolsForPut(nodePools []hypershiftv1beta1.NodePool, summary editChangeSummary) []hypershiftv1beta1.NodePool {
	if len(summary.nodePools) == 0 {
		return nil
	}
	want := make(map[string]struct{}, len(summary.nodePools))
	for _, name := range summary.nodePools {
		want[name] = struct{}{}
	}
	var out []hypershiftv1beta1.NodePool
	for i := range nodePools {
		np := nodePools[i]
		if np.Name == "" {
			continue
		}
		if _, ok := want[np.Name]; ok {
			out = append(out, np)
		}
	}
	return out
}

func mergePutBundleFromSource(sourceGET []byte, put *ResourceBundle, summary editChangeSummary) error {
	var envelope bundleSourceEnvelope
	if err := json.Unmarshal(sourceGET, &envelope); err != nil {
		return fmt.Errorf("decode GET source for PUT merge: %w", err)
	}
	if summary.hostedCluster && len(envelope.HostedCluster) > 0 && put.HostedCluster != nil {
		edited, err := json.Marshal(put.HostedCluster)
		if err != nil {
			return fmt.Errorf("marshal edited HostedCluster: %w", err)
		}
		merged, err := mergeObjectJSON(envelope.HostedCluster, edited)
		if err != nil {
			return err
		}
		put.hostedClusterWire = append(json.RawMessage(nil), merged...)
		var hc hypershiftv1beta1.HostedCluster
		if err := json.Unmarshal(merged, &hc); err != nil {
			return fmt.Errorf("decode merged HostedCluster: %w", err)
		}
		put.HostedCluster = &hc
	}
	if len(summary.nodePools) == 0 {
		return nil
	}
	sourceNP := make(map[string]json.RawMessage, len(envelope.NodePools))
	for _, raw := range envelope.NodePools {
		var meta struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &meta); err != nil || meta.Metadata.Name == "" {
			continue
		}
		sourceNP[meta.Metadata.Name] = raw
	}
	for i := range put.NodePools {
		np := &put.NodePools[i]
		source, ok := sourceNP[np.Name]
		if !ok {
			continue
		}
		edited, err := json.Marshal(np)
		if err != nil {
			return fmt.Errorf("marshal edited NodePool %q: %w", np.Name, err)
		}
		merged, err := mergeObjectJSON(source, edited)
		if err != nil {
			return err
		}
		if put.nodePoolWire == nil {
			put.nodePoolWire = make(map[string]json.RawMessage)
		}
		put.nodePoolWire[np.Name] = append(json.RawMessage(nil), merged...)
		if err := json.Unmarshal(merged, np); err != nil {
			return fmt.Errorf("decode merged NodePool %q: %w", np.Name, err)
		}
	}
	return nil
}

func mergeObjectJSON(original, edited []byte) ([]byte, error) {
	var base, overlay map[string]any
	if err := json.Unmarshal(original, &base); err != nil {
		return nil, fmt.Errorf("decode original object: %w", err)
	}
	if err := json.Unmarshal(edited, &overlay); err != nil {
		return nil, fmt.Errorf("decode edited object: %w", err)
	}
	deepMergeJSONMaps(base, overlay)
	return json.Marshal(base)
}

func deepMergeJSONMaps(dst, src map[string]any) {
	for key, srcVal := range src {
		dstVal, ok := dst[key]
		if !ok {
			dst[key] = srcVal
			continue
		}
		dstMap, dstOK := dstVal.(map[string]any)
		srcMap, srcOK := srcVal.(map[string]any)
		if dstOK && srcOK {
			deepMergeJSONMaps(dstMap, srcMap)
			continue
		}
		dst[key] = srcVal
	}
}
