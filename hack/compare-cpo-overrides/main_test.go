package main

import (
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega"
)

const baseTable = `platforms:
  azure:
    overrides:
      # 4.20 entries
      - version: "4.20.15"
        cpoImage: "quay.io/hypershift/control-plane-operator-azure:4.20.15"
      - version: "4.20.15-*"
        cpoImage: "quay.io/hypershift/control-plane-operator-azure:4.20.15-glob"
    testing:
      latest: quay.io/openshift-release-dev/ocp-release:4.20.15-x86_64
      previous: quay.io/openshift-release-dev/ocp-release:4.20.14-x86_64
      runTests: true
  aws:
    overrides:
      - version: 4.19.9
        cpoImage: quay.io/hypershift/control-plane-operator-aws:4.19.9
`

func TestDifferingPlatforms(t *testing.T) {
	tests := []struct {
		name          string
		head          string
		wantDiffering []string
		wantErr       string
	}{
		{
			name:          "When only comments change, it should report no differing platforms",
			head:          "# header comment\n" + baseTable + "  # trailing comment\n",
			wantDiffering: nil,
		},
		{
			name: "When an empty platform section is added, it should report no differing platforms",
			head: baseTable + `  gcp:
    # GCP entries are added per fix.
    overrides: []
`,
			wantDiffering: nil,
		},
		{
			name: "When only quoting and indentation change, it should report no differing platforms",
			head: `platforms:
    azure:
        overrides:
            - {version: 4.20.15, cpoImage: quay.io/hypershift/control-plane-operator-azure:4.20.15}
            - {version: 4.20.15-*, cpoImage: quay.io/hypershift/control-plane-operator-azure:4.20.15-glob}
    aws:
        overrides:
            - version: "4.19.9"
              cpoImage: "quay.io/hypershift/control-plane-operator-aws:4.19.9"
`,
			wantDiffering: nil,
		},
		{
			name: "When only the testing block changes, it should report no differing platforms",
			head: `platforms:
  azure:
    overrides:
      - version: "4.20.15"
        cpoImage: "quay.io/hypershift/control-plane-operator-azure:4.20.15"
      - version: "4.20.15-*"
        cpoImage: "quay.io/hypershift/control-plane-operator-azure:4.20.15-glob"
    testing:
      runTests: false
  aws:
    overrides:
      - version: 4.19.9
        cpoImage: quay.io/hypershift/control-plane-operator-aws:4.19.9
`,
			wantDiffering: nil,
		},
		{
			name: "When an image changes, it should report that platform",
			head: `platforms:
  azure:
    overrides:
      - version: "4.20.15"
        cpoImage: "quay.io/hypershift/control-plane-operator-azure:4.20.15"
      - version: "4.20.15-*"
        cpoImage: "quay.io/hypershift/control-plane-operator-azure:4.20.15-glob"
  aws:
    overrides:
      - version: 4.19.9
        cpoImage: quay.io/attacker/control-plane-operator-aws:4.19.9
`,
			wantDiffering: []string{"aws"},
		},
		{
			name: "When entries are reordered, it should report that platform",
			head: `platforms:
  azure:
    overrides:
      - version: "4.20.15-*"
        cpoImage: "quay.io/hypershift/control-plane-operator-azure:4.20.15-glob"
      - version: "4.20.15"
        cpoImage: "quay.io/hypershift/control-plane-operator-azure:4.20.15"
  aws:
    overrides:
      - version: 4.19.9
        cpoImage: quay.io/hypershift/control-plane-operator-aws:4.19.9
`,
			wantDiffering: []string{"azure"},
		},
		{
			name: "When an entry is added to a new platform, it should report that platform",
			head: baseTable + `  gcp:
    overrides:
      - version: "4.20.15"
        cpoImage: "quay.io/hypershift/control-plane-operator-gcp:4.20.15"
`,
			wantDiffering: []string{"gcp"},
		},
		{
			name: "When an entry is removed, it should report that platform",
			head: `platforms:
  azure:
    overrides:
      - version: "4.20.15"
        cpoImage: "quay.io/hypershift/control-plane-operator-azure:4.20.15"
      - version: "4.20.15-*"
        cpoImage: "quay.io/hypershift/control-plane-operator-azure:4.20.15-glob"
`,
			wantDiffering: []string{"aws"},
		},
		{
			name: "When an anchor and alias reproduce the same entries, it should report no differing platforms",
			head: `platforms:
  azure:
    overrides:
      - &exact
        version: "4.20.15"
        cpoImage: "quay.io/hypershift/control-plane-operator-azure:4.20.15"
      - version: "4.20.15-*"
        cpoImage: "quay.io/hypershift/control-plane-operator-azure:4.20.15-glob"
  aws:
    overrides:
      - version: 4.19.9
        cpoImage: quay.io/hypershift/control-plane-operator-aws:4.19.9
`,
			wantDiffering: nil,
		},
		{
			name:    "When a platform key is misspelled, it should return an error",
			head:    baseTable + "  gpc:\n    overrides: []\n",
			wantErr: "field gpc not found",
		},
		{
			name:    "When an entry has an unknown field, it should return an error",
			head:    baseTable + "  gcp:\n    overrides:\n      - version: 4.20.15\n        image: quay.io/x:y\n",
			wantErr: "field image not found",
		},
		{
			name:    "When the head is not valid YAML, it should return an error",
			head:    "platforms: [",
			wantErr: "decoding head overrides",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			differing, err := differingPlatforms([]byte(baseTable), []byte(tt.head))
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(differing).To(Equal(tt.wantDiffering))
		})
	}
}

func TestRun(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	base := write("base.yaml", baseTable)
	same := write("same.yaml", "# comment only\n"+baseTable)
	changed := write("changed.yaml", baseTable+"  gcp:\n    overrides:\n      - version: 4.20.15\n        cpoImage: quay.io/x:y\n")
	invalid := write("invalid.yaml", "platforms: [")

	tests := []struct {
		name string
		args []string
		want int
	}{
		{name: "When the override entries are identical, it should exit 0", args: []string{base, same}, want: exitEquivalent},
		{name: "When the override entries differ, it should exit 1", args: []string{base, changed}, want: exitDifferent},
		{name: "When a file cannot be decoded, it should exit 2", args: []string{base, invalid}, want: exitError},
		{name: "When a file does not exist, it should exit 2", args: []string{base, filepath.Join(dir, "missing.yaml")}, want: exitError},
		{name: "When the arguments are missing, it should exit 2", args: []string{base}, want: exitError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(run(tt.args)).To(Equal(tt.want))
		})
	}
}
