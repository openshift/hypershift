//go:build e2ev2

// Package azureperformance writes artifacts from the Azure scaling spec.
package azureperformance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Sample is a completed scale measurement in whole seconds.
type Sample struct {
	Metric    string `json:"metric"`
	Value     int64  `json:"value"`
	Timestamp int64  `json:"timestamp"`
}

// WriteResults publishes the collected samples in text and NDJSON, even if
// the spec stopped before completing both scale stages.
func WriteResults(artifactDir, clusterName string, samples []Sample) error {
	if artifactDir == "" {
		return errors.New("ARTIFACT_DIR is required for Azure performance results")
	}
	dir := filepath.Join(artifactDir, "performance-results")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("creating performance artifact directory: %w", err)
	}

	var text, ndjson bytes.Buffer
	encoder := json.NewEncoder(&ndjson)
	fmt.Fprintf(&text, "# Azure Self-Managed HCP Performance Metrics\n# Cluster: %s\n\n", clusterName)
	for _, sample := range samples {
		fmt.Fprintf(&text, "%s: %d\n", sample.Metric, sample.Value)
		if err := encoder.Encode(sample); err != nil {
			return fmt.Errorf("encoding performance metric %s: %w", sample.Metric, err)
		}
	}
	return errors.Join(
		os.WriteFile(filepath.Join(dir, "metrics.txt"), text.Bytes(), 0644),
		os.WriteFile(filepath.Join(dir, "metrics.json"), ndjson.Bytes(), 0644),
	)
}
