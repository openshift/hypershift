package cvo

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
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
	const after = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: after
`
	tests := []struct {
		name    string
		input   string
		want    []string
		wantErr string
	}{
		{
			name:  "When ordinary and delete-marked documents share a file, it should retain ordinary documents in order",
			input: "# comment\n---\n" + ordinaryManifest + "---\n" + deleteManifest + "---\n---\n" + after,
			want:  []string{"ordinary", "after"},
		},
		{
			name:  "When every document is delete-marked, it should emit no output",
			input: deleteManifest,
		},
		{
			name: "When a file is empty, it should emit no output",
		},
		{
			name:    "When a delete annotation is false, it should report invalid deletion metadata",
			input:   ordinaryManifest + "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: invalid\n  annotations:\n    release.openshift.io/delete: 'false'\n",
			wantErr: `invalid delete annotation "release.openshift.io/delete" value: "false"`,
		},
		{
			name:    "When a delete annotation has a non-string value, it should report invalid metadata",
			input:   "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: invalid\n  annotations:\n    release.openshift.io/delete: true\n",
			wantErr: "document 1 metadata",
		},
		{
			name:    "When a document is malformed, it should identify the document",
			input:   ordinaryManifest + "---\nmetadata: [\n",
			wantErr: "document 2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			output, err := filterBootstrapManifests([]byte(tt.input))
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
				g.Expect(output).To(BeEmpty())
				return
			}
			g.Expect(err).To(Succeed())
			decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(output), 4096)
			var names []string
			for {
				var obj metav1.PartialObjectMetadata
				err := decoder.Decode(&obj)
				if errors.Is(err, io.EOF) {
					break
				}
				g.Expect(err).To(Succeed())
				names = append(names, obj.Name)
			}
			g.Expect(names).To(Equal(tt.want))
		})
	}
}

func TestNewPrepareBootstrapManifestsCommand(t *testing.T) {
	t.Parallel()
	g := NewWithT(t)
	dir := t.TempDir()
	inputDir := filepath.Join(dir, "manifests")
	outputDir := filepath.Join(dir, "bootstrap-manifests")
	g.Expect(os.Mkdir(inputDir, 0755)).To(Succeed())
	g.Expect(os.Mkdir(outputDir, 0755)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(outputDir, "stale.yaml"), []byte(ordinaryManifest), 0644)).To(Succeed())

	const crdName = "0000_00_cluster-version-operator_01_clusterversions.crd.yaml"
	const crd = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: clusterversions.config.openshift.io
`
	const obsoleteName = "0000_00_cluster-version-operator_90_roles-default.yaml"
	for name, content := range map[string]string{
		crdName:         crd,
		obsoleteName:    deleteManifest,
		"ordinary.yaml": ordinaryManifest,
		"unrelated.txt": "unrelated",
	} {
		g.Expect(os.WriteFile(filepath.Join(inputDir, name), []byte(content), 0644)).To(Succeed())
	}
	cmd := NewPrepareBootstrapManifestsCommand()
	cmd.SetArgs([]string{dir})
	g.Expect(cmd.Execute()).To(Succeed())

	files, err := os.ReadDir(outputDir)
	g.Expect(err).To(Succeed())
	g.Expect(files).To(HaveLen(2))
	g.Expect(files[0].Name()).To(Equal(crdName))
	g.Expect(files[1].Name()).To(Equal("ordinary.yaml"))

	original, err := os.ReadFile(filepath.Join(inputDir, obsoleteName))
	g.Expect(err).To(Succeed())
	g.Expect(string(original)).To(Equal(deleteManifest))

	t.Run("When the manifests directory is missing, it should return a not-exist error", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		cmd := NewPrepareBootstrapManifestsCommand()
		cmd.SetArgs([]string{t.TempDir()})
		g.Expect(cmd.Execute()).To(MatchError(os.ErrNotExist))
	})

	t.Run("When the manifests directory contains subdirectories, it should skip their contents", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		dir := t.TempDir()
		inputDir := filepath.Join(dir, "manifests")
		for _, name := range []string{"nested", "nested.yaml"} {
			nestedDir := filepath.Join(inputDir, name)
			g.Expect(os.MkdirAll(nestedDir, 0755)).To(Succeed())
			g.Expect(os.WriteFile(filepath.Join(nestedDir, "ignored.yaml"), []byte(ordinaryManifest), 0644)).To(Succeed())
		}
		g.Expect(os.WriteFile(filepath.Join(inputDir, "ordinary.yaml"), []byte(ordinaryManifest), 0644)).To(Succeed())

		cmd := NewPrepareBootstrapManifestsCommand()
		cmd.SetArgs([]string{dir})
		g.Expect(cmd.Execute()).To(Succeed())

		files, err := os.ReadDir(filepath.Join(dir, "bootstrap-manifests"))
		g.Expect(err).To(Succeed())
		g.Expect(files).To(HaveLen(1))
		g.Expect(files[0].Name()).To(Equal("ordinary.yaml"))
	})

	t.Run("When filtering a manifest fails, it should identify the source filename", func(t *testing.T) {
		t.Parallel()
		g := NewWithT(t)
		dir := t.TempDir()
		inputDir := filepath.Join(dir, "manifests")
		const name = "malformed.yaml"
		g.Expect(os.Mkdir(inputDir, 0755)).To(Succeed())
		g.Expect(os.WriteFile(filepath.Join(inputDir, name), []byte("metadata: [\n"), 0644)).To(Succeed())

		cmd := NewPrepareBootstrapManifestsCommand()
		cmd.SetArgs([]string{dir})
		g.Expect(cmd.Execute()).To(MatchError(ContainSubstring("filter bootstrap manifest " + name + ": document 1")))
	})
}
