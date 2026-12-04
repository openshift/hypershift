package cvo

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/spf13/cobra"
)

const deleteAnnotation = "release.openshift.io/delete"

// NewPrepareBootstrapManifestsCommand builds the CVO bootstrap manifest directory.
func NewPrepareBootstrapManifestsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "prepare-cvo-bootstrap-manifests PAYLOAD_DIR",
		Short: "Prepare the manifests to apply during CVO bootstrap",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			return prepareBootstrapManifests(args[0])
		},
	}
}

func prepareBootstrapManifests(payloadDir string) error {
	inputDir := filepath.Join(payloadDir, "manifests")
	outputDir := filepath.Join(payloadDir, "bootstrap-manifests")
	files, err := os.ReadDir(inputDir)
	if err != nil {
		return err
	}

	// Rebuild the output on retries. The bootstrap container starts only after
	// this command succeeds, and the CVO reads the original payload directories.
	if err := os.RemoveAll(outputDir); err != nil {
		return err
	}
	if err := os.Mkdir(outputDir, 0755); err != nil {
		return err
	}
	for _, file := range files {
		if file.IsDir() {
			continue
		}
		switch filepath.Ext(file.Name()) {
		case ".yaml", ".yml", ".json":
		default:
			continue
		}

		input, err := os.ReadFile(filepath.Join(inputDir, file.Name()))
		if err != nil {
			return err
		}
		filtered, err := filterBootstrapManifests(input)
		if err != nil {
			return fmt.Errorf("filter bootstrap manifest %s: %w", file.Name(), err)
		}

		if len(filtered) == 0 {
			continue
		}
		// Keep original filenames for the bootstrap script's CRD selection and apply order.
		if err := os.WriteFile(filepath.Join(outputDir, file.Name()), filtered, 0644); err != nil {
			return err
		}
	}

	return nil
}

func filterBootstrapManifests(input []byte) ([]byte, error) {
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(input), 4096)
	var output bytes.Buffer
	for document := 1; ; document++ {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				return output.Bytes(), nil
			}
			return nil, fmt.Errorf("document %d: %w", document, err)
		}
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			continue
		}
		var obj metav1.PartialObjectMetadata
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, fmt.Errorf("document %d metadata: %w", document, err)
		}
		if value, found := obj.Annotations[deleteAnnotation]; found {
			// Match CVO's resourcedelete.ValidDeleteAnnotation, which accepts only "true".
			if value != "true" {
				return nil, fmt.Errorf("document %d (%s %s): invalid delete annotation %q value: %q",
					document, obj.Kind, obj.Name, deleteAnnotation, value)
			}
			continue
		}
		output.WriteString("---\n")
		output.Write(raw)
		output.WriteByte('\n')
	}
}
