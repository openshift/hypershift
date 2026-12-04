//go:build e2ev2

package azureperformance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

func TestWriteResults(t *testing.T) {
	const scaleUp = "nodepool_scale_up_duration_seconds"
	const scaleDown = "nodepool_scale_down_duration_seconds"
	samples := []Sample{
		{Metric: scaleUp, Value: 464, Timestamp: 1796235959},
		{Metric: scaleDown, Value: 16, Timestamp: 1796235975},
	}
	for _, tt := range []struct {
		name  string
		count int
	}{
		{name: "When both scale stages finish, it should publish both results", count: 2},
		{name: "When scale-down fails, it should preserve the scale-up result", count: 1},
		{name: "When no stage finishes, it should publish an empty sample list", count: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			dir := t.TempDir()
			g.Expect(WriteResults(dir, "scale-guest", samples[:tt.count])).To(Succeed())
			ndjson, err := os.ReadFile(filepath.Join(dir, "performance-results", "metrics.json"))
			g.Expect(err).NotTo(HaveOccurred())
			text, err := os.ReadFile(filepath.Join(dir, "performance-results", "metrics.txt"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(string(text)).To(ContainSubstring("# Cluster: scale-guest"))
			g.Expect(strings.Count(string(ndjson), "\n")).To(Equal(tt.count))
			g.Expect(strings.Count(string(text), "_duration_seconds:")).To(Equal(tt.count))
			if tt.count > 0 {
				g.Expect(strings.SplitN(string(ndjson), "\n", 2)[0]).To(MatchJSON(`{"metric":"nodepool_scale_up_duration_seconds","value":464,"timestamp":1796235959}`))
				g.Expect(string(text)).To(ContainSubstring(scaleUp + ": 464"))
			}
			if tt.count == 2 {
				g.Expect(string(ndjson)).To(ContainSubstring(scaleDown))
				g.Expect(string(text)).To(ContainSubstring(scaleDown + ": 16"))
			}
		})
	}

	t.Run("When the artifact directory is empty, it should report the missing configuration", func(t *testing.T) {
		NewWithT(t).Expect(WriteResults("", "scale-guest", samples)).To(MatchError(ContainSubstring("ARTIFACT_DIR")))
	})
}
