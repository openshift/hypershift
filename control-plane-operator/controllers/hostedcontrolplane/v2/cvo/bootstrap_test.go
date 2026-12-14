package cvo

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

const ordinaryManifest = `apiVersion: v1
kind: ConfigMap
metadata:
  name: ordinary
data:
  note: release.openshift.io/delete
`

const deleteManifest = `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: cluster-version-operator
  annotations:
    release.openshift.io/delete: "true"
`

func TestFilterBootstrapManifests(t *testing.T) {
	t.Parallel()

	const formatted = "# retained comment\r\n--- # retained separator comment\r\n" +
		"apiVersion: v1\r\nkind: ConfigMap\r\nmetadata:\r\n  name: formatted\r\n" +
		"data:\r\n  body: |-\r\n    line one\r\n    --- still inside scalar\r\n"
	const after = "---\napiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: after"
	const invalid = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: invalid\n"
	const annotation = invalid + "  annotations:\n    release.openshift.io/delete: "
	const list = `apiVersion: v1
kind: List
items:
- kind: ConfigMap
  apiVersion: v1
  metadata:
    name: obsolete-item
    annotations:
      release.openshift.io/delete: "true"
`
	const ordinaryJSON = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"keep"}}`
	const deleteJSON = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"delete","annotations":{"release.openshift.io/delete":"true"}}}`

	tests := []struct {
		name    string
		input   string
		want    string
		warning string
	}{
		{
			name:  "When documents include a delete marker, it should retain the other source bytes verbatim and in order",
			input: formatted + "---\n" + deleteManifest + after,
			want:  formatted + after,
		},
		{
			name:  "When every document is delete-marked, it should emit no output",
			input: deleteManifest + "---\n" + deleteManifest,
		},
		{
			name:  "When documents are empty or null, it should emit no output",
			input: "# empty\n---\nnull\n---\n",
		},
		{
			name:    "When a delete annotation is false, it should warn and retain the document",
			input:   annotation + "'false'\n",
			want:    annotation + "'false'\n",
			warning: "document 1: ConfigMap \"invalid\" has an unsupported value",
		},
		{
			name:    "When a delete annotation is capitalized, it should warn and retain the document",
			input:   annotation + "\"True\"\n",
			want:    annotation + "\"True\"\n",
			warning: "document 1: ConfigMap \"invalid\" has an unsupported value",
		},
		{
			name:    "When a delete annotation is a quoted number, it should warn and retain the document",
			input:   annotation + "\"1\"\n",
			want:    annotation + "\"1\"\n",
			warning: "document 1: ConfigMap \"invalid\" has an unsupported value",
		},
		{
			name:    "When a delete annotation is an unquoted boolean, it should warn and retain the document",
			input:   annotation + "true\n",
			want:    annotation + "true\n",
			warning: "field .annotations",
		},
		{
			name:    "When the labels contain a non-string value, it should warn and retain the document",
			input:   annotation + "\"true\"\n  labels:\n    version: 1.0\n",
			want:    annotation + "\"true\"\n  labels:\n    version: 1.0\n",
			warning: "field .labels",
		},
		{
			name:    "When the metadata field uses the wrong case, it should warn and retain the document",
			input:   strings.Replace(deleteManifest, "metadata:", "Metadata:", 1),
			want:    strings.Replace(deleteManifest, "metadata:", "Metadata:", 1),
			warning: `unexpected metadata field "Metadata"`,
		},
		{
			name:    "When the annotations field uses the wrong case, it should warn and retain the document",
			input:   strings.Replace(deleteManifest, "annotations:", "Annotations:", 1),
			want:    strings.Replace(deleteManifest, "annotations:", "Annotations:", 1),
			warning: `unexpected metadata field "Annotations"`,
		},
		{
			name:    "When a marked object's namespace is malformed, it should warn and retain the document",
			input:   deleteManifest + "  namespace: [bad]\n",
			want:    deleteManifest + "  namespace: [bad]\n",
			warning: ".namespace of type string",
		},
		{
			name:    "When a marked object has a null annotation, it should warn and retain the document",
			input:   deleteManifest + "    other: null\n",
			want:    deleteManifest + "    other: null\n",
			warning: `metadata.annotations "other" must be a string`,
		},
		{
			name:    "When a marked object has a null label, it should warn and retain the document",
			input:   deleteManifest + "  labels:\n    other: null\n",
			want:    deleteManifest + "  labels:\n    other: null\n",
			warning: `metadata.labels "other" must be a string`,
		},
		{
			name:    "When the marker appears twice, it should warn and retain the document",
			input:   deleteManifest + "    release.openshift.io/delete: 'false'\n",
			want:    deleteManifest + "    release.openshift.io/delete: 'false'\n",
			warning: "already set in map",
		},
		{
			name:    "When malformed content follows a document end marker without a new separator, it should warn and retain the source bytes",
			input:   deleteManifest + "...\nmetadata: [\n",
			want:    deleteManifest + "...\nmetadata: [\n",
			warning: "document 1:",
		},
		{
			name:    "When an unmarked YAML document follows a document end marker without a new separator, it should warn and retain the source bytes",
			input:   deleteManifest + "...\n" + ordinaryManifest,
			want:    deleteManifest + "...\n" + ordinaryManifest,
			warning: "expected <document start>",
		},
		{
			name:  "When a List item has a delete annotation, it should retain the List without filtering its items",
			input: list,
			want:  list,
		},
		{
			name:    "When the middle document is malformed, it should warn, retain it, and continue filtering",
			input:   ordinaryManifest + "---\nmetadata: [\n---\n" + deleteManifest + after,
			want:    ordinaryManifest + "---\nmetadata: [\n" + after,
			warning: "document 2:",
		},
		{
			name:  "When input is a JSON stream, it should retain each unmarked object with its source formatting",
			input: deleteJSON + "\n" + ordinaryJSON + "\n",
			want:  "\n" + ordinaryJSON + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			var warnings bytes.Buffer
			output := filterBootstrapManifests([]byte(tt.input), "input.yaml", &warnings)
			g.Expect(string(output)).To(Equal(tt.want))
			if tt.warning == "" {
				g.Expect(warnings.String()).To(BeEmpty())
				return
			}
			g.Expect(warnings.String()).To(ContainSubstring("Warning: bootstrap manifest input.yaml, document "))
			g.Expect(warnings.String()).To(ContainSubstring(tt.warning))
			g.Expect(warnings.String()).To(ContainSubstring("keeping document"))
		})
	}
}

func TestNewPrepareBootstrapManifestsCommand(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)
	payload := t.TempDir()
	inputDir := filepath.Join(payload, "manifests")
	releaseDir := filepath.Join(payload, "release-manifests")
	outputDir := t.TempDir()
	g.Expect(os.Mkdir(inputDir, 0755)).To(Succeed())
	g.Expect(os.Mkdir(releaseDir, 0755)).To(Succeed())
	g.Expect(os.Mkdir(filepath.Join(outputDir, "stale"), 0755)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(outputDir, "stale", "old.yaml"), []byte(ordinaryManifest), 0644)).To(Succeed())
	outputBefore, err := os.Stat(outputDir)
	g.Expect(err).To(Succeed())

	const crdName = "0000_00_cluster-version-operator_01_clusterversions.crd.yaml"
	const crd = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: clusterversions.config.openshift.io
`
	const obsoleteName = "0000_00_cluster-version-operator_90_roles-default.yaml"
	const cleanupName = "0000_01_cleanup.yaml"
	for name, content := range map[string]string{
		crdName:         crd,
		obsoleteName:    deleteManifest,
		"ordinary.yaml": ordinaryManifest,
		"unrelated.txt": "unrelated",
	} {
		g.Expect(os.WriteFile(filepath.Join(inputDir, name), []byte(content), 0644)).To(Succeed())
	}
	g.Expect(os.WriteFile(filepath.Join(releaseDir, cleanupName), []byte(deleteManifest), 0644)).To(Succeed())

	cmd := NewPrepareBootstrapManifestsCommand()
	cmd.SetArgs([]string{payload, outputDir})
	g.Expect(cmd.Execute()).To(Succeed())

	outputAfter, err := os.Stat(outputDir)
	g.Expect(err).To(Succeed())
	g.Expect(os.SameFile(outputBefore, outputAfter)).To(BeTrue())

	files, err := os.ReadDir(outputDir)
	g.Expect(err).To(Succeed())
	g.Expect(files).To(HaveLen(2))
	g.Expect(files[0].Name()).To(Equal(crdName))
	g.Expect(files[1].Name()).To(Equal("ordinary.yaml"))

	for _, path := range []string{filepath.Join(inputDir, obsoleteName), filepath.Join(releaseDir, cleanupName)} {
		original, err := os.ReadFile(path)
		g.Expect(err).To(Succeed())
		g.Expect(string(original)).To(Equal(deleteManifest))
	}
	_, err = os.Stat(filepath.Join(payload, "bootstrap-manifests"))
	g.Expect(err).To(MatchError(os.ErrNotExist))

	t.Run("When the manifests directory is missing, it should return a not-exist error", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		cmd := NewPrepareBootstrapManifestsCommand()
		cmd.SetArgs([]string{t.TempDir(), t.TempDir()})
		g.Expect(cmd.Execute()).To(MatchError(os.ErrNotExist))
	})

	t.Run("When the manifests directory contains subdirectories, it should skip their contents", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		dir := t.TempDir()
		outputDir := t.TempDir()
		inputDir := filepath.Join(dir, "manifests")
		for _, name := range []string{"nested", "nested.yaml"} {
			nestedDir := filepath.Join(inputDir, name)
			g.Expect(os.MkdirAll(nestedDir, 0755)).To(Succeed())
			g.Expect(os.WriteFile(filepath.Join(nestedDir, "ignored.yaml"), []byte(ordinaryManifest), 0644)).To(Succeed())
		}
		g.Expect(os.WriteFile(filepath.Join(inputDir, "ordinary.yaml"), []byte(ordinaryManifest), 0644)).To(Succeed())

		cmd := NewPrepareBootstrapManifestsCommand()
		cmd.SetArgs([]string{dir, outputDir})
		g.Expect(cmd.Execute()).To(Succeed())

		files, err := os.ReadDir(outputDir)
		g.Expect(err).To(Succeed())
		g.Expect(files).To(HaveLen(1))
		g.Expect(files[0].Name()).To(Equal("ordinary.yaml"))
	})

	t.Run("When a manifest cannot be parsed, it should warn with its filename and write it unchanged", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		dir := t.TempDir()
		outputDir := t.TempDir()
		inputDir := filepath.Join(dir, "manifests")
		const name = "malformed.yaml"
		const malformed = "metadata: [\n"
		g.Expect(os.Mkdir(inputDir, 0755)).To(Succeed())
		g.Expect(os.WriteFile(filepath.Join(inputDir, name), []byte(malformed), 0644)).To(Succeed())

		var warnings bytes.Buffer
		cmd := NewPrepareBootstrapManifestsCommand()
		cmd.SetArgs([]string{dir, outputDir})
		cmd.SetErr(&warnings)
		g.Expect(cmd.Execute()).To(Succeed())
		g.Expect(warnings.String()).To(ContainSubstring("malformed.yaml, document 1"))
		output, err := os.ReadFile(filepath.Join(outputDir, name))
		g.Expect(err).To(Succeed())
		g.Expect(string(output)).To(Equal(malformed))
	})

	t.Run("When every manifest is filtered, it should succeed with an empty output directory", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		dir := t.TempDir()
		output := t.TempDir()
		input := filepath.Join(dir, "manifests")
		g.Expect(os.Mkdir(input, 0755)).To(Succeed())
		g.Expect(os.WriteFile(filepath.Join(input, obsoleteName), []byte(deleteManifest), 0644)).To(Succeed())

		cmd := NewPrepareBootstrapManifestsCommand()
		cmd.SetArgs([]string{dir, output})
		g.Expect(cmd.Execute()).To(Succeed())
		files, err := os.ReadDir(output)
		g.Expect(err).To(Succeed())
		g.Expect(files).To(BeEmpty())
	})

	t.Run("When the output aliases the payload, it should reject the destination before removing files", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		alias := filepath.Join(t.TempDir(), "output")
		g.Expect(os.Symlink(payload, alias)).To(Succeed())
		cmd := NewPrepareBootstrapManifestsCommand()
		cmd.SetArgs([]string{payload, alias})
		g.Expect(cmd.Execute()).To(MatchError(ContainSubstring("must be separate from payload directory")))
		g.Expect(filepath.Join(inputDir, crdName)).To(BeAnExistingFile())
	})
}
