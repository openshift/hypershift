package fromhub

import (
	"encoding/json"
	"fmt"
	"reflect"

	hypershiftv1beta1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
)

type bundleSourceEnvelope struct {
	HostedCluster json.RawMessage   `json:"hostedCluster"`
	NodePools     []json.RawMessage `json:"nodePools"`
}

// finalizePutBundle filters the PUT payload to changed NodePools and applies
// the user's edits to the raw GET JSON so unknown API fields survive the round
// trip and fields deleted in the editor are dropped from the PUT wire.
func finalizePutBundle(fetched *ResourceBundle, put *ResourceBundle, summary editChangeSummary) error {
	if put == nil || fetched == nil || summary.Empty() {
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
	return mergePutBundleFromSource(fetched, put, summary)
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

// mergePutBundleFromSource applies the fetched → edited diff to the raw GET
// JSON of every changed object, so fields the CLI types do not model survive
// the PUT round trip while fields the user deleted are not silently restored
// from the GET.
func mergePutBundleFromSource(fetched *ResourceBundle, put *ResourceBundle, summary editChangeSummary) error {
	var envelope bundleSourceEnvelope
	if err := json.Unmarshal(fetched.getSource, &envelope); err != nil {
		return fmt.Errorf("decode GET source for PUT merge: %w", err)
	}
	if summary.hostedCluster && fetched.HostedCluster != nil && put.HostedCluster != nil && len(envelope.HostedCluster) > 0 {
		fetchedJSON, err := json.Marshal(fetched.HostedCluster)
		if err != nil {
			return fmt.Errorf("marshal fetched HostedCluster: %w", err)
		}
		editedJSON, err := json.Marshal(put.HostedCluster)
		if err != nil {
			return fmt.Errorf("marshal edited HostedCluster: %w", err)
		}
		merged, err := mergeEditedObjectJSON(envelope.HostedCluster, fetchedJSON, editedJSON)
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
	fetchedNP := make(map[string]*hypershiftv1beta1.NodePool, len(fetched.NodePools))
	for i := range fetched.NodePools {
		np := &fetched.NodePools[i]
		if np.Name != "" {
			fetchedNP[np.Name] = np
		}
	}
	for i := range put.NodePools {
		np := &put.NodePools[i]
		source, ok := sourceNP[np.Name]
		if !ok {
			continue
		}
		orig, ok := fetchedNP[np.Name]
		if !ok {
			continue
		}
		fetchedJSON, err := json.Marshal(orig)
		if err != nil {
			return fmt.Errorf("marshal fetched NodePool %q: %w", np.Name, err)
		}
		edited, err := json.Marshal(np)
		if err != nil {
			return fmt.Errorf("marshal edited NodePool %q: %w", np.Name, err)
		}
		merged, err := mergeEditedObjectJSON(source, fetchedJSON, edited)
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

// mergeEditedObjectJSON applies the changes that distinguish edited from
// fetched onto base, the raw GET object, in place. Untouched fields keep the
// GET value (so fields the CLI types do not model survive), changed fields
// take the edited value, and fields the edit deleted are removed.
func mergeEditedObjectJSON(base, fetched, edited []byte) ([]byte, error) {
	var baseMap, fetchedMap, editedMap map[string]any
	if err := json.Unmarshal(base, &baseMap); err != nil {
		return nil, fmt.Errorf("decode original object: %w", err)
	}
	if err := json.Unmarshal(fetched, &fetchedMap); err != nil {
		return nil, fmt.Errorf("decode fetched object: %w", err)
	}
	if err := json.Unmarshal(edited, &editedMap); err != nil {
		return nil, fmt.Errorf("decode edited object: %w", err)
	}
	applyEditedJSONFields(baseMap, fetchedMap, editedMap)
	return json.Marshal(baseMap)
}

// applyEditedJSONFields recursively merges the fetched → edited diff into
// base. Fields that only exist on the raw GET object (fields the CLI types do
// not model, which never appear in fetched or edited because the editor only
// renders typed objects) are left at their GET value.
func applyEditedJSONFields(base, fetched, edited map[string]any) {
	for key, editedVal := range edited {
		fetchedVal, inFetched := fetched[key]
		if !inFetched {
			// The edit added the field; the raw GET object cannot know it.
			if !reflect.DeepEqual(base[key], editedVal) {
				base[key] = editedVal
			}
			continue
		}
		fetchedMap, fetchedIsMap := fetchedVal.(map[string]any)
		editedMap, editedIsMap := editedVal.(map[string]any)
		if fetchedIsMap && editedIsMap {
			baseMap, baseIsMap := base[key].(map[string]any)
			if !baseIsMap {
				baseMap = map[string]any{}
				base[key] = baseMap
			}
			applyEditedJSONFields(baseMap, fetchedMap, editedMap)
			continue
		}
		if !reflect.DeepEqual(fetchedVal, editedVal) {
			base[key] = editedVal
		}
	}
	for key := range fetched {
		if _, inEdited := edited[key]; !inEdited {
			delete(base, key)
		}
	}
}
