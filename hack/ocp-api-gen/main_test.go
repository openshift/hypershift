package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

const (
	testUpstream = `package v1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Widget is the resource.
type Widget struct {
	metav1.TypeMeta ` + "`json:\",inline\"`" + `

	Spec WidgetSpec ` + "`json:\"spec\"`" + `
}

// WidgetSpec is the root.
type WidgetSpec struct {
	// name is validated upstream.
	// +kubebuilder:validation:XValidation:rule="upstream(self)"
	Name string ` + "`json:\"name\"`" + `

	// Unrelated is a field named like a type the root does not use.
	Unrelated string ` + "`json:\"unrelated\"`" + `

	Mode WidgetMode ` + "`json:\"mode\"`" + `

	Parts []WidgetPart ` + "`json:\"parts\"`" + `
}

// WidgetPart is reached through a slice.
type WidgetPart struct {
	Ref *corev1.LocalObjectReference ` + "`json:\"ref\"`" + `
}

// WidgetMode is an enum.
type WidgetMode string

const (
	// WidgetModeOn is a typed constant.
	WidgetModeOn WidgetMode = "On"
)

// Unrelated is not reachable from the root.
type Unrelated struct {
	Meta metav1.ObjectMeta
}

// OldMode is an alias the root does not use.
type OldMode = WidgetMode

const OldModeOn = WidgetModeOn

func (w *Widget) Method() {}
`

	testPatch = `--- a/api/widget_types.go
+++ b/api/widget_types.go
@@ -14,3 +14,3 @@
 	// name is validated upstream.
-	// +kubebuilder:validation:XValidation:rule="upstream(self)"
+	// +kubebuilder:validation:XValidation:rule="hypershift(self)"
 	Name string ` + "`json:\"name\"`" + `
`

	testConfig = `vendorDir: vendor
copies:
- output: api/widget_types.go
  package: v1beta1
  source: example.com/api/v1
  roots: [WidgetSpec]
  patch: hack/widget_types.go.patch
`
)

// newTestRepo lays out a repository with an upstream package, a patch and a
// configuration, and generates the copy.
func newTestRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeTestFile(t, root, "vendor/example.com/api/v1/types.go", testUpstream)
	writeTestFile(t, root, "vendor/example.com/api/v1/zz_generated.deepcopy.go", "package v1\n\ntype Generated struct{}\n")
	writeTestFile(t, root, "hack/widget_types.go.patch", testPatch)
	writeTestFile(t, root, "config.yaml", testConfig)
	writeTestFile(t, root, "api/doc.go", "package v1beta1\n")
	if err := run(root, "config.yaml", modeGenerate); err != nil {
		t.Fatalf("generating the copy: %v", err)
	}
	return root
}

func writeTestFile(t *testing.T, root, name, content string) {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, root, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// replaceUpstream edits the upstream package of a test repository, as an
// openshift/api bump would.
func replaceUpstream(t *testing.T, root, old, new string) {
	t.Helper()
	if !strings.Contains(testUpstream, old) {
		t.Fatalf("test upstream does not contain %q", old)
	}
	writeTestFile(t, root, "vendor/example.com/api/v1/types.go", strings.Replace(testUpstream, old, new, 1))
}

func TestVerify(t *testing.T) {
	// This case guards the copies checked in to this repository: it fails when
	// the openshift/api vendored by the api module changes a copied type, until
	// the copy is regenerated with make api.
	t.Run("When the copies are generated from the vendored openshift/api, it should match the checked-in files", func(t *testing.T) {
		root := filepath.Join("..", "..")
		cfg, err := loadConfig(filepath.Join(root, defaultConfig))
		if err != nil {
			t.Fatal(err)
		}
		if err := verify(root, cfg); err != nil {
			t.Fatal(err)
		}
	})

	tests := []struct {
		name      string
		change    func(t *testing.T, root string)
		wantError string
	}{
		{
			name:   "When nothing changed since the copy was generated, it should pass",
			change: func(t *testing.T, root string) {},
		},
		{
			name: "When upstream changes a type the roots do not reach, it should pass",
			change: func(t *testing.T, root string) {
				replaceUpstream(t, root, "Meta metav1.ObjectMeta", "Meta metav1.ObjectMeta\n\tAdded string")
			},
		},
		{
			name: "When upstream adds a field to a copied type, it should report the copy as out of sync",
			change: func(t *testing.T, root string) {
				replaceUpstream(t, root, "Ref *corev1.LocalObjectReference", "Added string\n\tRef *corev1.LocalObjectReference")
			},
			wantError: "api/widget_types.go is out of sync with example.com/api/v1",
		},
		{
			name: "When upstream changes the documentation of a copied field, it should report the copy as out of sync",
			change: func(t *testing.T, root string) {
				replaceUpstream(t, root, "// WidgetPart is reached through a slice.", "// WidgetPart is a part.")
			},
			wantError: "api/widget_types.go is out of sync with example.com/api/v1",
		},
		{
			name: "When upstream changes a line the patch modifies, it should report that the patch no longer applies",
			change: func(t *testing.T, root string) {
				replaceUpstream(t, root, `rule="upstream(self)"`, `rule="upstream(self) || other(self)"`)
			},
			wantError: "hack/widget_types.go.patch no longer applies to WidgetSpec",
		},
		{
			name: "When the copy is edited by hand, it should report the copy as out of sync",
			change: func(t *testing.T, root string) {
				writeTestFile(t, root, "api/widget_types.go", readTestFile(t, root, "api/widget_types.go")+"\ntype Extra struct{}\n")
			},
			wantError: "api/widget_types.go is out of sync with example.com/api/v1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			root := newTestRepo(t)
			tt.change(t, root)
			cfg, err := loadConfig(filepath.Join(root, "config.yaml"))
			g.Expect(err).ToNot(HaveOccurred())

			err = verify(root, cfg)
			if tt.wantError == "" {
				g.Expect(err).ToNot(HaveOccurred())
				return
			}
			g.Expect(err).To(MatchError(ContainSubstring(tt.wantError)))
		})
	}
}

func TestRun(t *testing.T) {
	t.Run("When the copy is generated, it should hold the patched declarations reachable from the root", func(t *testing.T) {
		g := NewWithT(t)
		root := newTestRepo(t)

		g.Expect(readTestFile(t, root, "api/widget_types.go")).To(Equal(`// Code generated by hack/ocp-api-gen from example.com/api/v1. DO NOT EDIT.
//
// These are the upstream declarations reachable from WidgetSpec,
// with the HyperShift changes in hack/widget_types.go.patch applied.
// To change this file, see the documentation in hack/ocp-api-gen/main.go.

package v1beta1

import (
	corev1 "k8s.io/api/core/v1"
)

// WidgetSpec is the root.
type WidgetSpec struct {
	// name is validated upstream.
	// +kubebuilder:validation:XValidation:rule="hypershift(self)"
	Name string ` + "`json:\"name\"`" + `

	// Unrelated is a field named like a type the root does not use.
	Unrelated string ` + "`json:\"unrelated\"`" + `

	Mode WidgetMode ` + "`json:\"mode\"`" + `

	Parts []WidgetPart ` + "`json:\"parts\"`" + `
}

// WidgetPart is reached through a slice.
type WidgetPart struct {
	Ref *corev1.LocalObjectReference ` + "`json:\"ref\"`" + `
}

// WidgetMode is an enum.
type WidgetMode string

const (
	// WidgetModeOn is a typed constant.
	WidgetModeOn WidgetMode = "On"
)
`))
	})

	t.Run("When upstream moves the lines the patch modifies, it should still apply the patch", func(t *testing.T) {
		g := NewWithT(t)
		root := newTestRepo(t)
		replaceUpstream(t, root, "\t// name is validated upstream.", "\t// added is new upstream.\n\tAdded string\n\n\t// name is validated upstream.")

		g.Expect(run(root, "config.yaml", modeGenerate)).To(Succeed())
		copied := readTestFile(t, root, "api/widget_types.go")
		g.Expect(copied).To(ContainSubstring("Added string"))
		g.Expect(copied).To(ContainSubstring(`rule="hypershift(self)"`))
	})

	t.Run("When upstream changes a line the patch modifies, it should fail and leave the copy alone", func(t *testing.T) {
		g := NewWithT(t)
		root := newTestRepo(t)
		before := readTestFile(t, root, "api/widget_types.go")
		replaceUpstream(t, root, `rule="upstream(self)"`, `rule="upstream(self) || other(self)"`)

		g.Expect(run(root, "config.yaml", modeGenerate)).To(MatchError(ContainSubstring("no longer applies")))
		g.Expect(readTestFile(t, root, "api/widget_types.go")).To(Equal(before))
	})

	t.Run("When a hand edit is recorded with update-patches, it should be reproduced by the next generation", func(t *testing.T) {
		g := NewWithT(t)
		root := newTestRepo(t)
		edited := strings.Replace(readTestFile(t, root, "api/widget_types.go"),
			"// WidgetMode is an enum.", "// WidgetMode is an enum.\n// +kubebuilder:validation:Enum=On", 1)
		writeTestFile(t, root, "api/widget_types.go", edited)

		g.Expect(run(root, "config.yaml", modeUpdatePatches)).To(Succeed())
		g.Expect(readTestFile(t, root, "hack/widget_types.go.patch")).To(ContainSubstring("+// +kubebuilder:validation:Enum=On"))
		g.Expect(os.Remove(filepath.Join(root, "api", "widget_types.go"))).To(Succeed())
		g.Expect(run(root, "config.yaml", modeGenerate)).To(Succeed())
		g.Expect(readTestFile(t, root, "api/widget_types.go")).To(Equal(edited))
	})

	t.Run("When every hand edit is reverted and patches are updated, it should remove the patch and keep generating", func(t *testing.T) {
		g := NewWithT(t)
		root := newTestRepo(t)
		g.Expect(run(root, "config.yaml", modeWriteUpstream)).To(Succeed())
		upstream := readTestFile(t, root, "api/widget_types.go")

		g.Expect(run(root, "config.yaml", modeUpdatePatches)).To(Succeed())
		g.Expect(filepath.Join(root, "hack", "widget_types.go.patch")).ToNot(BeAnExistingFile())
		g.Expect(run(root, "config.yaml", modeGenerate)).To(Succeed())
		g.Expect(readTestFile(t, root, "api/widget_types.go")).To(Equal(upstream))
		g.Expect(run(root, "config.yaml", modeVerify)).To(Succeed())
	})

	t.Run("When a new copy has no patch file yet, it should start as upstream and get its patch from the first hand edit", func(t *testing.T) {
		g := NewWithT(t)
		root := newTestRepo(t)
		g.Expect(os.Remove(filepath.Join(root, "hack", "widget_types.go.patch"))).To(Succeed())

		g.Expect(run(root, "config.yaml", modeGenerate)).To(Succeed())
		copied := readTestFile(t, root, "api/widget_types.go")
		g.Expect(copied).To(ContainSubstring(`rule="upstream(self)"`))
		edited := strings.Replace(copied, `rule="upstream(self)"`, `rule="hypershift(self)"`, 1)
		writeTestFile(t, root, "api/widget_types.go", edited)
		g.Expect(run(root, "config.yaml", modeUpdatePatches)).To(Succeed())
		g.Expect(readTestFile(t, root, "hack/widget_types.go.patch")).To(And(
			ContainSubstring(`-	// +kubebuilder:validation:XValidation:rule="upstream(self)"`),
			ContainSubstring(`+	// +kubebuilder:validation:XValidation:rule="hypershift(self)"`),
		))
		g.Expect(run(root, "config.yaml", modeGenerate)).To(Succeed())
		g.Expect(readTestFile(t, root, "api/widget_types.go")).To(Equal(edited))
	})

	t.Run("When write-upstream is set, it should write the copy without the patch", func(t *testing.T) {
		g := NewWithT(t)
		root := newTestRepo(t)

		g.Expect(run(root, "config.yaml", modeWriteUpstream)).To(Succeed())
		g.Expect(readTestFile(t, root, "api/widget_types.go")).To(ContainSubstring(`rule="upstream(self)"`))
	})
}

func TestSelectMode(t *testing.T) {
	tests := []struct {
		name          string
		verifyOnly    bool
		updatePatches bool
		writeUpstream bool
		want          mode
		wantErr       string
	}{
		{name: "When no mode flag is set, it should generate", want: modeGenerate},
		{name: "When --verify is set, it should verify", verifyOnly: true, want: modeVerify},
		{name: "When --update-patches is set, it should update the patches", updatePatches: true, want: modeUpdatePatches},
		{name: "When --write-upstream is set, it should write the upstream declarations", writeUpstream: true, want: modeWriteUpstream},
		{
			name:          "When --verify and --update-patches are set, it should return an error",
			verifyOnly:    true,
			updatePatches: true,
			wantErr:       "--verify and --update-patches cannot be used together",
		},
		{
			name:          "When --verify and --write-upstream are set, it should return an error",
			verifyOnly:    true,
			writeUpstream: true,
			wantErr:       "--verify and --write-upstream cannot be used together",
		},
		{
			name:          "When all mode flags are set, it should return an error naming each of them",
			verifyOnly:    true,
			updatePatches: true,
			writeUpstream: true,
			wantErr:       "--verify and --update-patches and --write-upstream cannot be used together",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			got, err := selectMode(tt.verifyOnly, tt.updatePatches, tt.writeUpstream)
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(tt.wantErr))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(got).To(Equal(tt.want))
		})
	}
}

func TestExtractAll(t *testing.T) {
	tests := []struct {
		name      string
		upstream  string
		copies    []copySpec
		want      [][]string
		wantNot   [][]string
		wantError string
	}{
		{
			name: "When types refer to each other, it should terminate and copy each once",
			upstream: `package v1
type Root struct { Child *Child }
type Child struct { Parent *Root; Siblings []Child }`,
			copies: []copySpec{{Output: "api/a.go", Roots: []string{"Root"}}},
			want:   [][]string{{"type Root struct", "type Child struct"}},
		},
		{
			name: "When a field is named like an unrelated type, it should not copy that type",
			upstream: `package v1
type Root struct { Other string }
type Other struct{}`,
			copies:  []copySpec{{Output: "api/a.go", Roots: []string{"Root"}}},
			wantNot: [][]string{{"type Other"}},
		},
		{
			name: "When a type is reached through maps, slices, pointers and embedding, it should copy it",
			upstream: `package v1
type Root struct {
	Embedded
	M map[Key][]*Value
}
type Embedded struct{}
type Key string
type Value struct{}`,
			copies: []copySpec{{Output: "api/a.go", Roots: []string{"Root"}}},
			want:   [][]string{{"type Embedded struct", "type Key string", "type Value struct"}},
		},
		{
			name: "When a selected type is part of a grouped declaration, it should copy only that type",
			upstream: `package v1
type (
	// Root is the root.
	Root struct{}
	Other struct{}
)`,
			copies:  []copySpec{{Output: "api/a.go", Roots: []string{"Root"}}},
			want:    [][]string{{"// Root is the root.\ntype Root struct{}"}},
			wantNot: [][]string{{"Other"}},
		},
		{
			name: "When constants are untyped aliases of copied constants, it should not copy them",
			upstream: `package v1
type Root string
const RootA Root = "A"
const Alias = RootA`,
			copies:  []copySpec{{Output: "api/a.go", Roots: []string{"Root"}}},
			want:    [][]string{{`const RootA Root = "A"`}},
			wantNot: [][]string{{"Alias"}},
		},
		{
			name: "When two copies in one directory share a type, it should write the type and its constants in the first copy only",
			upstream: `package v1
type A struct { S Shared }
type B struct { S Shared }
type Shared string
const SharedX Shared = "X"`,
			copies: []copySpec{
				{Output: "api/a.go", Roots: []string{"A"}},
				{Output: "api/b.go", Roots: []string{"B"}},
			},
			want:    [][]string{{"type A struct", "type Shared string", "SharedX"}, {"type B struct"}},
			wantNot: [][]string{nil, {"type Shared", "SharedX"}},
		},
		{
			name: "When two copies share a type of a grouped declaration, it should import its packages in the first copy only",
			upstream: `package v1
import "time"
type (
	A struct { S Shared }
	B struct { S Shared }
	Shared struct { T time.Time }
)`,
			copies: []copySpec{
				{Output: "api/a.go", Roots: []string{"A"}},
				{Output: "api/b.go", Roots: []string{"B"}},
			},
			want:    [][]string{{"type Shared struct", `"time"`}, {"type B struct"}},
			wantNot: [][]string{nil, {"type Shared", `"time"`}},
		},
		{
			name: "When two copies in different directories share a type, it should write the type in both",
			upstream: `package v1
type A struct { S Shared }
type B struct { S Shared }
type Shared string`,
			copies: []copySpec{
				{Output: "api/one/a.go", Roots: []string{"A"}},
				{Output: "api/two/b.go", Roots: []string{"B"}},
			},
			want: [][]string{{"type Shared string"}, {"type Shared string"}},
		},
		{
			name:      "When a root type does not exist upstream, it should fail",
			upstream:  "package v1",
			copies:    []copySpec{{Output: "api/a.go", Roots: []string{"Root"}}},
			wantError: "upstream type Root not found",
		},
		{
			name: "When a constant declaration mixes copied and other types, it should fail",
			upstream: `package v1
type Root string
type Other string
const (
	RootA Root = "A"
	OtherA Other = "A"
)`,
			copies:    []copySpec{{Output: "api/a.go", Roots: []string{"Root"}}},
			wantError: "constant declaration mixes selected type Root with unselected type Other",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			root := t.TempDir()
			writeTestFile(t, root, "vendor/example.com/api/v1/types.go", tt.upstream)
			cfg := &config{VendorDir: "vendor"}
			for _, spec := range tt.copies {
				spec.Package, spec.Source = "v1beta1", "example.com/api/v1"
				cfg.Copies = append(cfg.Copies, spec)
			}

			got, err := extractAll(root, cfg)
			if tt.wantError != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantError)))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(got).To(HaveLen(len(tt.copies)))
			for i, substrings := range tt.want {
				for _, substring := range substrings {
					g.Expect(string(got[i])).To(ContainSubstring(substring))
				}
			}
			for i, substrings := range tt.wantNot {
				for _, substring := range substrings {
					g.Expect(string(got[i])).ToNot(ContainSubstring(substring))
				}
			}
		})
	}
}

func TestLoadConfig(t *testing.T) {
	tests := []struct {
		name      string
		config    string
		wantError string
	}{
		{
			name:   "When the configuration is complete, it should load",
			config: testConfig,
		},
		{
			name:      "When a field is unknown, it should fail",
			config:    testConfig + "  rename: {}\n",
			wantError: "unknown field",
		},
		{
			name:      "When a copy has no roots, it should fail",
			config:    strings.Replace(testConfig, "  roots: [WidgetSpec]\n", "", 1),
			wantError: "output, package, source and roots are required",
		},
		{
			name:      "When two copies have the same output, it should fail",
			config:    testConfig + strings.SplitN(testConfig, "copies:\n", 2)[1],
			wantError: "api/widget_types.go is generated more than once",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			root := t.TempDir()
			writeTestFile(t, root, "config.yaml", tt.config)

			_, err := loadConfig(filepath.Join(root, "config.yaml"))
			if tt.wantError == "" {
				g.Expect(err).ToNot(HaveOccurred())
				return
			}
			g.Expect(err).To(MatchError(ContainSubstring(tt.wantError)))
		})
	}
}
