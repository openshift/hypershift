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

	// testKindUpstream holds a standalone kind with the markers of an
	// openshift/api resource, and a list without a root marker, as the pki
	// kinds have.
	testKindUpstream = `package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=widgets,scope=Cluster
// +kubebuilder:subresource:status
// +openshift:api-approved.openshift.io=https://github.com/openshift/api/pull/1
// +openshift:file-pattern=cvoRunLevel=0000_10,operatorName=widget-operator,operatorOrdering=01
// +openshift:enable:FeatureGate=WidgetRotation
// +openshift:compatibility-gen:level=1

// Widget is the resource.
type Widget struct {
	metav1.TypeMeta ` + "`json:\",inline\"`" + `

	// +optional
	metav1.ObjectMeta ` + "`json:\"metadata,omitempty\"`" + `

	// name is validated upstream.
	// +kubebuilder:validation:XValidation:rule="upstream(self)"
	Name string ` + "`json:\"name\"`" + `
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// WidgetList is a collection of widgets.
// +openshift:compatibility-gen:level=1
type WidgetList struct {
	metav1.TypeMeta ` + "`json:\",inline\"`" + `

	// +optional
	metav1.ListMeta ` + "`json:\"metadata,omitempty\"`" + `

	// +required
	Items []Widget ` + "`json:\"items\"`" + `
}
`

	testKindPatch = `--- a/api/widget/v1/widget_types.go
+++ b/api/widget/v1/widget_types.go
@@ -20,3 +20,3 @@
 	// name is validated upstream.
-	// +kubebuilder:validation:XValidation:rule="upstream(self)"
+	// +kubebuilder:validation:XValidation:rule="hypershift(self)"
 	Name string ` + "`json:\"name\"`" + `
`

	testKindConfig = `vendorDir: vendor
packages:
- dir: api/widget/v1
  group: widget.hypershift.openshift.io
  version: v1
copies:
- output: api/widget/v1/widget_types.go
  package: v1
  source: example.com/api/widget/v1
  roots: [Widget, WidgetList]
  patch: hack/widget_types.go.patch
  markers:
    replace:
    - from: "scope=Cluster"
      to: "scope=Namespaced"
    remove:
    - "+genclient:nonNamespaced"
    - "+openshift:api-approved"
    - "+openshift:file-pattern"
    - "+openshift:compatibility-gen"
    add:
    - "+kubebuilder:metadata:annotations=release.openshift.io/feature-set=TechPreviewNoUpgrade"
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

// newKindTestRepo lays out a repository with an upstream kind, a patch and a
// configuration with marker transforms and a served package, and generates
// the copy and its register.go.
func newKindTestRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeTestFile(t, root, "vendor/example.com/api/widget/v1/types.go", testKindUpstream)
	writeTestFile(t, root, "hack/widget_types.go.patch", testKindPatch)
	writeTestFile(t, root, "config.yaml", testKindConfig)
	writeTestFile(t, root, "api/widget/v1/doc.go", "// +kubebuilder:object:generate=true\npackage v1\n")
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

	// The packages that serve a group get a generated register.go, which
	// verify checks like the copies themselves.
	t.Run("When the register.go of a served package matches its copies, it should pass", func(t *testing.T) {
		g := NewWithT(t)
		root := newKindTestRepo(t)
		cfg, err := loadConfig(filepath.Join(root, "config.yaml"))
		g.Expect(err).ToNot(HaveOccurred())

		g.Expect(verify(root, cfg)).To(Succeed())
	})

	t.Run("When the register.go of a served package is edited by hand, it should report it as out of sync", func(t *testing.T) {
		g := NewWithT(t)
		root := newKindTestRepo(t)
		register := readTestFile(t, root, "api/widget/v1/register.go")
		writeTestFile(t, root, "api/widget/v1/register.go", strings.Replace(register, "&Widget{},", "&Stale{},", 1))
		cfg, err := loadConfig(filepath.Join(root, "config.yaml"))
		g.Expect(err).ToNot(HaveOccurred())

		err = verify(root, cfg)
		g.Expect(err).To(MatchError(ContainSubstring("api/widget/v1/register.go is out of sync with the copies in it")))
	})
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

	t.Run("When a copy has marker transforms, it should rewrite and drop its marker lines", func(t *testing.T) {
		g := NewWithT(t)
		root := newKindTestRepo(t)

		copied := readTestFile(t, root, "api/widget/v1/widget_types.go")
		g.Expect(copied).To(ContainSubstring("scope=Namespaced"))
		g.Expect(copied).ToNot(ContainSubstring("scope=Cluster"))
		g.Expect(copied).ToNot(ContainSubstring("+genclient:nonNamespaced"))
		// The feature gate marker is kept as upstream names it.
		g.Expect(copied).To(ContainSubstring("+openshift:enable:FeatureGate=WidgetRotation"))
		g.Expect(copied).ToNot(ContainSubstring("+openshift:api-approved"))
		g.Expect(copied).ToNot(ContainSubstring("+openshift:file-pattern"))
		g.Expect(copied).ToNot(ContainSubstring("+openshift:compatibility-gen"))
		// The patch still applies after the transforms.
		g.Expect(copied).To(ContainSubstring(`rule="hypershift(self)"`))
		// The markers of the fields stay.
		g.Expect(copied).To(ContainSubstring("+kubebuilder:validation:XValidation"))
	})

	t.Run("When markers are added, they should join the comment block of each root kind only", func(t *testing.T) {
		g := NewWithT(t)
		root := newKindTestRepo(t)

		copied := readTestFile(t, root, "api/widget/v1/widget_types.go")
		// The root kind's marker block gains the added marker, after its
		// existing markers and before the doc comment.
		g.Expect(copied).To(ContainSubstring("// +kubebuilder:subresource:status\n// +openshift:enable:FeatureGate=WidgetRotation\n// +kubebuilder:metadata:annotations=release.openshift.io/feature-set=TechPreviewNoUpgrade\n\n// Widget is the resource."))
		// The list kind is not marked +kubebuilder:object:root=true, so it
		// does not: the marker is added exactly once, before the list.
		g.Expect(strings.Count(copied, "+kubebuilder:metadata:annotations")).To(Equal(1))
		g.Expect(strings.Index(copied, "+kubebuilder:metadata:annotations")).To(BeNumerically("<", strings.Index(copied, "WidgetList is a collection")))
		g.Expect(copied).To(ContainSubstring("+k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object\n\n// WidgetList is a collection"))
	})

	t.Run("When the copies of a package serve a group, it should generate a register.go registering their kinds", func(t *testing.T) {
		g := NewWithT(t)
		root := newKindTestRepo(t)

		g.Expect(readTestFile(t, root, "api/widget/v1/register.go")).To(Equal(`// Code generated by hack/ocp-api-gen. DO NOT EDIT.
//
// This file registers the kinds that the tool copies into this package, which
// serve widget.hypershift.openshift.io/v1. To change this file, see the documentation in
// hack/ocp-api-gen/main.go.

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupName is the API group this package serves.
const GroupName = "widget.hypershift.openshift.io"

// SchemeGroupVersion is group version used to register these objects.
var SchemeGroupVersion = schema.GroupVersion{Group: GroupName, Version: "v1"}

// Kind takes an unqualified kind and returns back a Group qualified GroupKind.
func Kind(kind string) schema.GroupKind {
	return SchemeGroupVersion.WithKind(kind).GroupKind()
}

// Resource takes an unqualified resource and returns a Group qualified GroupResource.
func Resource(resource string) schema.GroupResource {
	return SchemeGroupVersion.WithResource(resource).GroupResource()
}

var (
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	AddToScheme   = SchemeBuilder.AddToScheme
)

// Adds the list of known types to Scheme.
func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(SchemeGroupVersion,
		&Widget{},
		&WidgetList{},
	)
	metav1.AddToGroupVersion(scheme, SchemeGroupVersion)
	return nil
}
`))
	})

	t.Run("When a served package has no root kind, it should fail without writing any file", func(t *testing.T) {
		g := NewWithT(t)
		root := t.TempDir()
		writeTestFile(t, root, "vendor/example.com/api/widget/v1/types.go",
			strings.Replace(testKindUpstream, "// +kubebuilder:object:root=true\n", "", 1))
		writeTestFile(t, root, "hack/widget_types.go.patch", testKindPatch)
		writeTestFile(t, root, "config.yaml", testKindConfig)
		writeTestFile(t, root, "api/widget/v1/doc.go", "// +kubebuilder:object:generate=true\npackage v1\n")

		err := run(root, "config.yaml", modeGenerate)
		g.Expect(err).To(MatchError(ContainSubstring("api/widget/v1: none of the types copied into it is marked +kubebuilder:object:root=true")))
		// The failure leaves the checked-in files as they were.
		_, err = os.Stat(filepath.Join(root, "api", "widget", "v1", "widget_types.go"))
		g.Expect(os.IsNotExist(err)).To(BeTrue())
		_, err = os.Stat(filepath.Join(root, "api", "widget", "v1", "register.go"))
		g.Expect(os.IsNotExist(err)).To(BeTrue())
	})

	t.Run("When write-upstream is set on a copy with marker transforms, it should keep the transforms and drop the patch", func(t *testing.T) {
		g := NewWithT(t)
		root := newKindTestRepo(t)

		g.Expect(run(root, "config.yaml", modeWriteUpstream)).To(Succeed())
		copied := readTestFile(t, root, "api/widget/v1/widget_types.go")
		g.Expect(copied).To(ContainSubstring("scope=Namespaced"))
		g.Expect(copied).To(ContainSubstring("+openshift:enable:FeatureGate=WidgetRotation"))
		g.Expect(copied).To(ContainSubstring(`rule="upstream(self)"`))
	})

	t.Run("When a hand edit is recorded with update-patches on a copy with marker transforms, the patch should hold only the hand edit", func(t *testing.T) {
		g := NewWithT(t)
		root := newKindTestRepo(t)
		edited := strings.Replace(readTestFile(t, root, "api/widget/v1/widget_types.go"),
			"// Widget is the resource.", "// Widget is the resource.\n// +kubebuilder:validation:Enum=On", 1)
		writeTestFile(t, root, "api/widget/v1/widget_types.go", edited)

		g.Expect(run(root, "config.yaml", modeUpdatePatches)).To(Succeed())
		patch := readTestFile(t, root, "hack/widget_types.go.patch")
		g.Expect(patch).To(ContainSubstring("+// +kubebuilder:validation:Enum=On"))
		g.Expect(patch).ToNot(ContainSubstring("scope="))
		g.Expect(run(root, "config.yaml", modeGenerate)).To(Succeed())
		g.Expect(readTestFile(t, root, "api/widget/v1/widget_types.go")).To(Equal(edited))
	})
}

func TestTransformMarkers(t *testing.T) {
	upstream := []byte(`package v1

// +genclient
// +genclient:nonNamespaced
// +kubebuilder:resource:path=widgets,scope=Cluster

// Widget is the resource.
type Widget struct{}
`)

	t.Run("When every transform matches, it should rewrite and drop marker lines without warning", func(t *testing.T) {
		g := NewWithT(t)
		spec := copySpec{Output: "api/widget_types.go", Markers: markerTransforms{
			Replace: []markerReplace{{From: "scope=Cluster", To: "scope=Namespaced"}},
			Remove:  []string{"+genclient:nonNamespaced"},
		}}

		content, warnings, err := transformMarkers(spec, upstream)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(warnings).To(BeEmpty())
		g.Expect(string(content)).To(And(
			ContainSubstring("scope=Namespaced"),
			ContainSubstring("// +genclient\n"),
		))
		g.Expect(string(content)).ToNot(ContainSubstring("nonNamespaced"))
	})

	t.Run("When a replace matches no marker line, it should warn and change nothing", func(t *testing.T) {
		g := NewWithT(t)
		spec := copySpec{Output: "api/widget_types.go", Markers: markerTransforms{
			Replace: []markerReplace{{From: "scope=Cluster", To: "scope=Namespaced"}},
		}}

		content, warnings, err := transformMarkers(spec, []byte("package v1\n"))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(string(content)).To(Equal("package v1\n"))
		g.Expect(strings.Join(warnings, "\n")).To(ContainSubstring(`api/widget_types.go: no marker line holds "scope=Cluster"`))
	})

	t.Run("When a remove matches no marker line, it should fail", func(t *testing.T) {
		g := NewWithT(t)
		spec := copySpec{Output: "api/widget_types.go", Markers: markerTransforms{
			Remove: []string{"+genclient:nonNamespaced"},
		}}

		_, _, err := transformMarkers(spec, []byte("package v1\n"))
		g.Expect(err).To(MatchError(ContainSubstring(`api/widget_types.go: no marker line starts with "+genclient:nonNamespaced"`)))
	})

	t.Run("When a remove matches a field marker, it should drop that line too", func(t *testing.T) {
		g := NewWithT(t)
		spec := copySpec{Output: "api/widget_types.go", Markers: markerTransforms{
			Remove: []string{"+kubebuilder:validation:XValidation"},
		}}

		content, warnings, err := transformMarkers(spec, []byte("package v1\ntype Widget struct {\n\t// +kubebuilder:validation:XValidation:rule=\"upstream(self)\"\n\tName string\n}\n"))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(warnings).To(BeEmpty())
		g.Expect(string(content)).ToNot(ContainSubstring("XValidation"))
		g.Expect(string(content)).To(ContainSubstring("Name string"))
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
			name:   "When the configuration lists a served package, it should load",
			config: testKindConfig,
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
		{
			name:      "When a package has no group, it should fail",
			config:    strings.Replace(testKindConfig, "  group: widget.hypershift.openshift.io\n", "", 1),
			wantError: "packages[0]: dir, group and version are required",
		},
		{
			name:      "When a copy output escapes the repository root, it should fail",
			config:    strings.Replace(testKindConfig, "- output: api/widget/v1/widget_types.go", "- output: ../elsewhere/widget_types.go", 1),
			wantError: "copies[0]: output ../elsewhere/widget_types.go escapes the repository root",
		},
		{
			name: "When a package dir escapes the repository root, it should fail",
			config: `vendorDir: vendor
packages:
- dir: ../api/widget/v1
  group: widget.hypershift.openshift.io
  version: v1
copies: []
`,
			wantError: "packages[0]: dir ../api/widget/v1 escapes the repository root",
		},
		{
			name:      "When a package dir is not named after its version, it should fail",
			config:    strings.Replace(testKindConfig, "  version: v1", "  version: v2", 1),
			wantError: "api/widget/v1 is not named after its version v2",
		},
		{
			name: "When two packages share a dir, it should fail",
			config: `vendorDir: vendor
packages:
- dir: api/widget/v1
  group: widget.hypershift.openshift.io
  version: v1
- dir: api/widget/v1
  group: other.hypershift.openshift.io
  version: v1
copies: []
`,
			wantError: "api/widget/v1 is listed more than once",
		},
		{
			name: "When two copies differ only in the spelling of their output, it should fail",
			config: testKindConfig + `- output: api/widget/./v1/widget_types.go
  package: v1
  source: example.com/api/widget/v1
  roots: [Widget]
`,
			wantError: "api/widget/v1/widget_types.go is generated more than once",
		},
		{
			name: "When a copy targets a package register.go by another spelling, it should fail",
			config: strings.Replace(testKindConfig,
				"- output: api/widget/v1/widget_types.go", "- output: api/widget/./v1/register.go", 1),
			wantError: "api/widget/v1/register.go is generated by a copy",
		},
		{
			name: "When register.go is generated by a copy, it should fail",
			config: testKindConfig + `- output: api/widget/v1/register.go
  package: v1
  source: example.com/api/widget/v1
  roots: [Widget]
`,
			wantError: "api/widget/v1/register.go is generated by a copy",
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
