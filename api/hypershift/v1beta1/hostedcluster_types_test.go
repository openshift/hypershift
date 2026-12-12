package v1beta1

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// imageMirrorsNMinus1 is a shape probe for the N-1 version of the image mirror fields shared by
// HostedClusterSpec and HostedControlPlaneSpec, before imageTagMirrors was added. It is enough to
// prove that an older consumer can deserialize JSON written by the current types, and that the
// current types can deserialize JSON written by an older consumer.
type imageMirrorsNMinus1 struct {
	// imageContentSources is the only image mirror field the N-1 types have.
	ImageContentSources []ImageContentSource `json:"imageContentSources,omitempty"` //nolint:kubeapilinter // test-only N-1 compat struct
}

func TestImageTagMirrorsSerializationCompatibility(t *testing.T) {
	contentSources := []ImageContentSource{{Source: "quay.io/team", Mirrors: []string{"mirror.example.com/team"}}}
	tagMirrors := []ImageTagMirror{{Source: "quay.io/team", Mirrors: []string{"mirror-a.example.com/team", "mirror-b.example.com/team"}}}

	tests := []struct {
		name                string
		imageContentSources []ImageContentSource
		imageTagMirrors     []ImageTagMirror
		// expectedTagMirrorsJSON is the JSON the imageTagMirrors field must serialize to, or
		// empty when the key must be absent.
		expectedTagMirrorsJSON string
	}{
		{
			name:                "When imageTagMirrors is nil, it should be omitted from the JSON",
			imageContentSources: contentSources,
		},
		{
			name:                "When imageTagMirrors is empty, it should be omitted from the JSON",
			imageContentSources: contentSources,
			imageTagMirrors:     []ImageTagMirror{},
		},
		{
			name:                   "When imageTagMirrors is set, it should serialize next to imageContentSources",
			imageContentSources:    contentSources,
			imageTagMirrors:        tagMirrors,
			expectedTagMirrorsJSON: `"imageTagMirrors":[{"source":"quay.io/team","mirrors":["mirror-a.example.com/team","mirror-b.example.com/team"]}]`,
		},
		{
			name:                   "When only imageTagMirrors is set, it should serialize without imageContentSources",
			imageTagMirrors:        tagMirrors,
			expectedTagMirrorsJSON: `"imageTagMirrors":[{"source":"quay.io/team","mirrors":["mirror-a.example.com/team","mirror-b.example.com/team"]}]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			specs := map[string]any{
				"HostedClusterSpec":      HostedClusterSpec{ImageContentSources: tt.imageContentSources, ImageTagMirrors: tt.imageTagMirrors},
				"HostedControlPlaneSpec": HostedControlPlaneSpec{ImageContentSources: tt.imageContentSources, ImageTagMirrors: tt.imageTagMirrors},
			}
			for typeName, spec := range specs {
				data, err := json.Marshal(spec)
				if err != nil {
					t.Fatalf("%s: failed to marshal the current type: %v", typeName, err)
				}

				// N: the field is omitted unless it holds entries, so a spec that does not use
				// it serializes exactly as it did before the field existed.
				hasKey := strings.Contains(string(data), `"imageTagMirrors"`)
				if tt.expectedTagMirrorsJSON == "" && hasKey {
					t.Errorf("%s: expected no imageTagMirrors key, got %s", typeName, data)
				}
				if tt.expectedTagMirrorsJSON != "" && !strings.Contains(string(data), tt.expectedTagMirrorsJSON) {
					t.Errorf("%s: expected JSON to contain %s, got %s", typeName, tt.expectedTagMirrorsJSON, data)
				}

				// N -> N-1 (rollback): the previous type ignores the new key and still reads
				// imageContentSources.
				var previous imageMirrorsNMinus1
				if err := json.Unmarshal(data, &previous); err != nil {
					t.Fatalf("%s: N-1 failed to unmarshal JSON written by the current type: %v", typeName, err)
				}
				if !reflect.DeepEqual(previous.ImageContentSources, tt.imageContentSources) {
					t.Errorf("%s: N-1 imageContentSources = %+v, want %+v", typeName, previous.ImageContentSources, tt.imageContentSources)
				}
			}
		})
	}

	t.Run("When JSON was written by N-1, it should deserialize with no imageTagMirrors", func(t *testing.T) {
		data, err := json.Marshal(imageMirrorsNMinus1{ImageContentSources: contentSources})
		if err != nil {
			t.Fatalf("failed to marshal the N-1 type: %v", err)
		}

		var hc HostedClusterSpec
		if err := json.Unmarshal(data, &hc); err != nil {
			t.Fatalf("HostedClusterSpec failed to unmarshal JSON written by N-1: %v", err)
		}
		if hc.ImageTagMirrors != nil {
			t.Errorf("HostedClusterSpec imageTagMirrors = %+v, want nil", hc.ImageTagMirrors)
		}
		if !reflect.DeepEqual(hc.ImageContentSources, contentSources) {
			t.Errorf("HostedClusterSpec imageContentSources = %+v, want %+v", hc.ImageContentSources, contentSources)
		}

		var hcp HostedControlPlaneSpec
		if err := json.Unmarshal(data, &hcp); err != nil {
			t.Fatalf("HostedControlPlaneSpec failed to unmarshal JSON written by N-1: %v", err)
		}
		if hcp.ImageTagMirrors != nil {
			t.Errorf("HostedControlPlaneSpec imageTagMirrors = %+v, want nil", hcp.ImageTagMirrors)
		}
		if !reflect.DeepEqual(hcp.ImageContentSources, contentSources) {
			t.Errorf("HostedControlPlaneSpec imageContentSources = %+v, want %+v", hcp.ImageContentSources, contentSources)
		}
	})
}
