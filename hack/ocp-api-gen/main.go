// ocp-api-gen copies API types from the openshift/api version vendored by the
// api module into packages of that module.
//
// HyperShift embeds OpenShift configuration types in its own APIs. Where the
// upstream type cannot be used as is, for example because its validation needs
// a newer Kubernetes version than HyperShift management clusters run, HyperShift
// keeps a copy and changes it. This tool keeps such copies tied to upstream:
// each copy is the upstream declarations plus a patch holding the HyperShift
// changes, and nothing else.
//
// types.yaml lists the copies. For each one the tool:
//
//  1. reads the upstream package from the vendor directory,
//  2. selects the root types and every type of that package they refer to,
//     with the typed constants of those types,
//  3. writes those declarations, comments and markers included, in upstream
//     order,
//  4. rewrites the marker lines of the generated declarations as the copy
//     configures (markers:), and
//  5. applies the patch.
//
// Functions, methods, variables and anything the root types do not reach are
// left out. Types from other packages stay imported.
//
// The marker transforms make the per-kind changes a copy needs wherever it is
// embedded or served: a replace substitutes a substring of every marker line
// that holds it, such as scope=Cluster to scope=Namespaced, a remove drops
// every marker line starting with one of the given prefixes, such as
// +genclient:nonNamespaced and the +openshift:* markers, and an add appends a
// marker to the comment block of every root kind, such as the feature-set
// annotation that gates a served CRD. A replace that matches nothing is a
// warning, because the marker may be gone or already hold the replacement; a
// remove that matches nothing is an error, because the marker it drops would
// stay in the copy. Marker changes belong in types.yaml, not in the patch:
// the patch holds one-off edits only.
//
// Each upstream package is copied into a package of its own under
// api/openshift, at the path it has in openshift/api:
// github.com/openshift/api/config/v1alpha1 goes to api/openshift/config/v1alpha1.
// Such a package holds only upstream declarations under their upstream names.
// A copied type therefore cannot clash with a HyperShift type of the same name,
// and a reference that upstream adds later cannot bind to a HyperShift type by
// accident. A new package needs a doc.go with the
// +kubebuilder:object:generate=true marker, as the existing ones have.
//
// A package of copies that serves an API group of its own, instead of holding
// types embedded in a HyperShift API, is listed in the packages: section. The
// tool generates its register.go from the group, the version and the kinds its
// copies mark +kubebuilder:object:root=true, together with the list kind of
// each.
//
// go mod vendor only keeps packages the api module imports, and a copied type
// is no longer imported. api/openshift/upstream_copies_test.go imports the
// upstream packages to keep them vendored, and checks that each copy still
// serializes like its original. List every new root there too.
//
// Usage, from the repository root:
//
//	make ocp-api-types           # write the copies (also part of make api)
//	make ocp-api-types-patches   # record hand edits to the copies as patches
//	make ocp-api-types-upstream  # write the copies without their patches
//	go run ./hack/ocp-api-gen --verify  # fail if a copy is out of date
//
// To change a copy, edit the generated file and run make ocp-api-types-patches:
// the difference between the upstream declarations and the file becomes the
// patch. A copy whose patch file does not exist has no HyperShift changes, so
// a new copy starts as plain upstream and gets its patch the same way.
//
// When an openshift/api bump changes lines a patch touches, the patch stops
// applying and generation fails. Run make ocp-api-types-upstream, redo the
// HyperShift changes by hand, and run make ocp-api-types-patches.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"
)

const defaultConfig = "hack/ocp-api-gen/types.yaml"

// config is the content of types.yaml. Paths are relative to the repository root.
type config struct {
	// VendorDir is the vendor directory upstream packages are read from.
	VendorDir string `json:"vendorDir"`
	// Packages lists the output packages that serve an API group of their
	// own. The tool generates the register.go of each, from the kinds its
	// copies mark +kubebuilder:object:root=true.
	Packages []packageSpec `json:"packages"`
	// Copies lists the files to generate. A type reached by more than one copy
	// in the same output directory is written by the first one that reaches it.
	Copies []copySpec `json:"copies"`
}

// packageSpec describes one output package that serves an API group.
type packageSpec struct {
	// Dir is the package directory the copies are written to. It is named
	// after Version.
	Dir string `json:"dir"`
	// Group is the API group the package serves.
	Group string `json:"group"`
	// Version is the API version the package serves, and the name of the
	// generated package.
	Version string `json:"version"`
}

// copySpec describes one generated file.
type copySpec struct {
	// Output is the file to generate.
	Output string `json:"output"`
	// Package is the package name of the generated file.
	Package string `json:"package"`
	// Source is the import path of the upstream package.
	Source string `json:"source"`
	// Roots are the upstream types to copy, with everything they refer to.
	Roots []string `json:"roots"`
	// Patch is the unified diff holding the HyperShift changes. Optional.
	Patch string `json:"patch,omitempty"`
	// Markers rewrites the marker lines of the generated declarations, after
	// extraction and before the patch. Optional.
	Markers markerTransforms `json:"markers,omitempty"`
}

// markerTransforms rewrites the marker lines of a copy. A marker line is a
// comment line starting with "+", such as
// "+kubebuilder:resource:path=cabundles,scope=Cluster".
type markerTransforms struct {
	// Replace replaces a substring of every marker line that holds it.
	Replace []markerReplace `json:"replace,omitempty"`
	// Remove drops every marker line starting with one of these prefixes.
	Remove []string `json:"remove,omitempty"`
	// Add appends each of these marker lines to the comment block of every
	// kind the copy marks +kubebuilder:object:root=true.
	Add []string `json:"add,omitempty"`
}

// empty reports whether the transforms rewrite nothing.
func (m markerTransforms) empty() bool {
	return len(m.Replace) == 0 && len(m.Remove) == 0 && len(m.Add) == 0
}

// markerReplace substitutes To for From within the marker lines of a copy.
type markerReplace struct {
	// From is the substring every marker line holding it is rewritten of.
	From string `json:"from"`
	// To is what replaces From.
	To string `json:"to"`
}

// mode is what one run of the tool does.
type mode int

const (
	// modeGenerate writes the generated files with their patches applied.
	modeGenerate mode = iota
	// modeVerify checks that the generated files are up to date.
	modeVerify
	// modeUpdatePatches rewrites the patches from the generated files.
	modeUpdatePatches
	// modeWriteUpstream writes the generated files without their patches.
	modeWriteUpstream
)

func main() {
	root := flag.String("root", ".", "repository root")
	configPath := flag.String("config", defaultConfig, "configuration file, relative to the repository root")
	verifyOnly := flag.Bool("verify", false, "check that the generated files are up to date instead of writing them")
	updatePatches := flag.Bool("update-patches", false, "rewrite the patches from the current content of the generated files")
	writeUpstream := flag.Bool("write-upstream", false, "write the generated files without applying the patches")
	flag.Parse()

	m, err := selectMode(*verifyOnly, *updatePatches, *writeUpstream)
	if err == nil {
		err = run(*root, *configPath, m)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ocp-api-gen:", err)
		os.Exit(1)
	}
}

// selectMode turns the mode flags into a mode. The flags exclude each other.
func selectMode(verifyOnly, updatePatches, writeUpstream bool) (mode, error) {
	selected := modeGenerate
	var set []string
	for _, f := range []struct {
		name string
		set  bool
		mode mode
	}{
		{"--verify", verifyOnly, modeVerify},
		{"--update-patches", updatePatches, modeUpdatePatches},
		{"--write-upstream", writeUpstream, modeWriteUpstream},
	} {
		if f.set {
			selected = f.mode
			set = append(set, f.name)
		}
	}
	if len(set) > 1 {
		return modeGenerate, fmt.Errorf("%s cannot be used together", strings.Join(set, " and "))
	}
	return selected, nil
}

func run(root, configPath string, m mode) error {
	cfg, err := loadConfig(filepath.Join(root, configPath))
	if err != nil {
		return err
	}
	switch m {
	case modeVerify:
		return verify(root, cfg)
	case modeUpdatePatches:
		return updatePatchFiles(root, cfg)
	}

	upstream, err := extractAll(root, cfg)
	if err != nil {
		return err
	}
	// Generate everything before writing anything, so that a failure leaves
	// the checked-in files as they were.
	contents := make([][]byte, len(cfg.Copies))
	for i, spec := range cfg.Copies {
		content, warnings, err := generate(root, spec, upstream[i], m == modeWriteUpstream)
		for _, warning := range warnings {
			fmt.Fprintln(os.Stderr, "ocp-api-gen: warning:", warning)
		}
		if err != nil {
			return err
		}
		contents[i] = content
	}
	registers, err := registerContents(root, cfg, contents)
	if err != nil {
		return err
	}
	for i, spec := range cfg.Copies {
		if err := os.WriteFile(filepath.Join(root, spec.Output), contents[i], 0o644); err != nil {
			return err
		}
	}
	for i, pkg := range cfg.Packages {
		if err := os.WriteFile(filepath.Join(root, pkg.Dir, "register.go"), registers[i], 0o644); err != nil {
			return err
		}
	}
	return nil
}

func loadConfig(file string) (*config, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	cfg := &config{}
	if err := yaml.UnmarshalStrict(data, cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if cfg.VendorDir == "" {
		return nil, fmt.Errorf("%s: vendorDir is required", file)
	}
	outputs := map[string]bool{}
	for i := range cfg.Copies {
		spec := &cfg.Copies[i]
		if spec.Output == "" || spec.Package == "" || spec.Source == "" || len(spec.Roots) == 0 {
			return nil, fmt.Errorf("%s: copies[%d]: output, package, source and roots are required", file, i)
		}
		// The checks below and the generation compare paths, and a file is
		// written to the cleaned path: normalize once, so paths that only
		// differ in spelling resolve to the same file and collide.
		spec.Output = path.Clean(spec.Output)
		if path.IsAbs(spec.Output) || spec.Output == ".." || strings.HasPrefix(spec.Output, "../") {
			return nil, fmt.Errorf("%s: copies[%d]: output %s escapes the repository root", file, i, spec.Output)
		}
		if outputs[spec.Output] {
			return nil, fmt.Errorf("%s: copies[%d]: %s is generated more than once", file, i, spec.Output)
		}
		outputs[spec.Output] = true
	}
	dirs := map[string]bool{}
	for i := range cfg.Packages {
		pkg := &cfg.Packages[i]
		if pkg.Dir == "" || pkg.Group == "" || pkg.Version == "" {
			return nil, fmt.Errorf("%s: packages[%d]: dir, group and version are required", file, i)
		}
		pkg.Dir = path.Clean(pkg.Dir)
		if path.IsAbs(pkg.Dir) || pkg.Dir == ".." || strings.HasPrefix(pkg.Dir, "../") {
			return nil, fmt.Errorf("%s: packages[%d]: dir %s escapes the repository root", file, i, pkg.Dir)
		}
		if filepath.Base(pkg.Dir) != pkg.Version {
			return nil, fmt.Errorf("%s: packages[%d]: %s is not named after its version %s", file, i, pkg.Dir, pkg.Version)
		}
		if dirs[pkg.Dir] {
			return nil, fmt.Errorf("%s: packages[%d]: %s is listed more than once", file, i, pkg.Dir)
		}
		dirs[pkg.Dir] = true
		register := path.Join(pkg.Dir, "register.go")
		if outputs[register] {
			return nil, fmt.Errorf("%s: packages[%d]: %s is generated by a copy", file, i, register)
		}
		outputs[register] = true
	}
	return cfg, nil
}

// verify fails when a generated file differs from what the vendored upstream
// package and the patch produce.
func verify(root string, cfg *config) error {
	upstream, err := extractAll(root, cfg)
	if err != nil {
		return err
	}
	var problems []string
	wants := make([][]byte, len(cfg.Copies))
	for i, spec := range cfg.Copies {
		want, _, err := generate(root, spec, upstream[i], false)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		wants[i] = want
		got, err := os.ReadFile(filepath.Join(root, spec.Output))
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if !bytes.Equal(got, want) {
			problems = append(problems, fmt.Sprintf("%s is out of sync with %s in %s: run make api and review the change\n%s",
				spec.Output, spec.Source, cfg.VendorDir, firstDifference(got, want)))
		}
	}
	for _, pkg := range cfg.Packages {
		var contents [][]byte
		for i, spec := range cfg.Copies {
			if filepath.Dir(spec.Output) == pkg.Dir && wants[i] != nil {
				contents = append(contents, wants[i])
			}
		}
		want, err := registerGo(pkg, contents)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		got, err := os.ReadFile(filepath.Join(root, pkg.Dir, "register.go"))
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if !bytes.Equal(got, want) {
			problems = append(problems, fmt.Sprintf("%s is out of sync with the copies in it: run make api and review the change\n%s",
				path.Join(pkg.Dir, "register.go"), firstDifference(got, want)))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "\n"))
	}
	return nil
}

// firstDifference describes the first line at which two files differ.
func firstDifference(got, want []byte) string {
	gotLines, wantLines := splitLines(got), splitLines(want)
	for i := 0; i < len(gotLines) || i < len(wantLines); i++ {
		g, w := "<end of file>", "<end of file>"
		if i < len(gotLines) {
			g = gotLines[i]
		}
		if i < len(wantLines) {
			w = wantLines[i]
		}
		if g != w {
			return fmt.Sprintf("first difference at line %d:\n  checked in: %s\n  generated:  %s", i+1, g, w)
		}
	}
	return ""
}

// updatePatchFiles records the difference between the upstream declarations
// with their marker transforms applied and the current content of each
// generated file as that file's patch. Marker changes belong in types.yaml,
// so the patch holds one-off edits only.
func updatePatchFiles(root string, cfg *config) error {
	upstream, err := extractAll(root, cfg)
	if err != nil {
		return err
	}
	for i, spec := range cfg.Copies {
		baseline, warnings, err := transformMarkers(spec, upstream[i])
		for _, warning := range warnings {
			fmt.Fprintln(os.Stderr, "ocp-api-gen: warning:", warning)
		}
		if err != nil {
			return err
		}
		current, err := os.ReadFile(filepath.Join(root, spec.Output))
		if err != nil {
			return err
		}
		if bytes.Equal(current, baseline) {
			if spec.Patch != "" {
				if err := os.Remove(filepath.Join(root, spec.Patch)); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
			continue
		}
		if spec.Patch == "" {
			return fmt.Errorf("%s differs from upstream but has no patch configured: set patch for it in the configuration", spec.Output)
		}
		patch, err := diff(baseline, current, spec.Output)
		if err != nil {
			return err
		}
		result, err := applyPatch(baseline, patch)
		if err != nil {
			return fmt.Errorf("%s: the patch produced by diff does not apply: %w", spec.Output, err)
		}
		if !bytes.Equal(result, current) {
			return fmt.Errorf("%s: the patch produced by diff does not reproduce the file", spec.Output)
		}
		patchFile := filepath.Join(root, spec.Patch)
		if err := os.MkdirAll(filepath.Dir(patchFile), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(patchFile, patch, 0o644); err != nil {
			return err
		}
	}
	// The copies on disk are what the next generation reproduces, so their
	// register.go is written from them.
	return writeRegisterFiles(root, cfg, nil)
}

// diff returns the unified diff that turns from into to.
func diff(from, to []byte, name string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "ocp-api-gen")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	fromFile, toFile := filepath.Join(dir, "upstream"), filepath.Join(dir, "patched")
	if err := os.WriteFile(fromFile, from, 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(toFile, to, 0o644); err != nil {
		return nil, err
	}
	out, err := exec.CommandContext(context.Background(), "diff", "-u", "--label", "a/"+name, "--label", "b/"+name, fromFile, toFile).Output()
	var exitErr *exec.ExitError
	// diff exits with 1 when the files differ.
	if err != nil && !(errors.As(err, &exitErr) && exitErr.ExitCode() == 1) {
		return nil, fmt.Errorf("running diff: %w", err)
	}
	return out, nil
}

// patched applies the patch of spec, if it has one, to the upstream declarations.
func patched(root string, spec copySpec, upstream []byte) ([]byte, error) {
	if spec.Patch == "" {
		return upstream, nil
	}
	patch, err := os.ReadFile(filepath.Join(root, spec.Patch))
	if os.IsNotExist(err) {
		// No patch file means no HyperShift changes: a new copy, or one whose
		// changes were all reverted.
		return upstream, nil
	}
	if err != nil {
		return nil, err
	}
	result, err := applyPatch(upstream, patch)
	if err != nil {
		return nil, fmt.Errorf("%s no longer applies to %s from %s: %w\n"+
			"upstream changed the lines HyperShift modifies: run make ocp-api-types-upstream, "+
			"redo the HyperShift changes in %s, then run make ocp-api-types-patches",
			spec.Patch, strings.Join(spec.Roots, ", "), spec.Source, err, spec.Output)
	}
	return result, nil
}

// generate returns the content of the file spec writes: the upstream
// declarations with the marker transforms applied, and the patch too unless
// writeUpstream is set. It also returns the marker warnings.
func generate(root string, spec copySpec, upstream []byte, writeUpstream bool) ([]byte, []string, error) {
	transformed, warnings, err := transformMarkers(spec, upstream)
	if err != nil {
		return nil, nil, err
	}
	if writeUpstream {
		return transformed, warnings, nil
	}
	content, err := patched(root, spec, transformed)
	if err != nil {
		return nil, nil, err
	}
	return content, warnings, nil
}

// transformMarkers rewrites the marker lines of the generated declarations as
// spec configures: each replace substitutes its To for its From in every
// marker line that holds From, remove drops every marker line starting with
// one of the given prefixes, and add appends each of its markers to the
// comment block of every root kind. Other lines are left alone, so the output
// stays gofmt-formatted. It also returns the warnings.
//
// A remove that matches no marker line is an error instead of a warning: the
// marker it drops would stay in the copy, so upstream drift has to stop
// generation until a person looks at it.
func transformMarkers(spec copySpec, upstream []byte) ([]byte, []string, error) {
	if spec.Markers.empty() {
		return upstream, nil, nil
	}
	lines := splitLines(upstream)
	replaced := make([]bool, len(spec.Markers.Replace))
	removed := make([]bool, len(spec.Markers.Remove))
	var out []string
	for _, line := range lines {
		indent, marker, ok := splitMarkerLine(line)
		if !ok {
			out = append(out, line)
			continue
		}
		for i, r := range spec.Markers.Replace {
			if strings.Contains(marker, r.From) {
				marker = strings.ReplaceAll(marker, r.From, r.To)
				replaced[i] = true
			}
		}
		drop := false
		for i, prefix := range spec.Markers.Remove {
			if strings.HasPrefix(marker, prefix) {
				removed[i] = true
				drop = true
			}
		}
		if drop {
			continue
		}
		out = append(out, indent+"// "+marker)
	}
	var warnings []string
	for i, r := range spec.Markers.Replace {
		if !replaced[i] {
			warnings = append(warnings, fmt.Sprintf("%s: no marker line holds %q, so nothing was replaced with %q: check the replace entries of its markers", spec.Output, r.From, r.To))
		}
	}
	var kept []string
	for i, prefix := range spec.Markers.Remove {
		if !removed[i] {
			kept = append(kept, strconv.Quote(prefix))
		}
	}
	if len(kept) > 0 {
		return nil, warnings, fmt.Errorf("%s: no marker line starts with %s, so the copy would keep them: check the remove entries of its markers", spec.Output, strings.Join(kept, ", "))
	}
	if len(spec.Markers.Add) > 0 {
		out = insertMarkers(out, spec.Markers.Add)
	}
	return []byte(strings.Join(out, "\n") + "\n"), warnings, nil
}

// insertMarkers returns lines with markers appended to the comment block of
// every declaration marked +kubebuilder:object:root=true. The generated kinds
// keep their markers in such a block, above their doc comment, so the added
// markers join them: a copy whose kinds are served as CRDs gets their markers,
// and its other declarations stay as they are.
func insertMarkers(lines []string, markers []string) []string {
	var out []string
	for i := 0; i < len(lines); i++ {
		out = append(out, lines[i])
		if _, marker, ok := splitMarkerLine(lines[i]); !ok || marker != "+kubebuilder:object:root=true" {
			continue
		}
		// The comment block continues while the lines below are comments.
		for i+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "//") {
			i++
			out = append(out, lines[i])
		}
		for _, add := range markers {
			trimmed := strings.TrimSpace(add)
			trimmed = strings.TrimPrefix(strings.TrimPrefix(trimmed, "//"), " ")
			out = append(out, "// "+trimmed)
		}
	}
	return out
}

// splitMarkerLine splits a comment line that holds a marker into its
// indentation and the marker, such as "+kubebuilder:object:root=true". A line
// that holds no marker is rejected.
func splitMarkerLine(line string) (indent, marker string, ok bool) {
	trimmed := strings.TrimLeft(line, " \t")
	rest, found := strings.CutPrefix(trimmed, "//")
	if !found {
		return "", "", false
	}
	marker = strings.TrimSpace(rest)
	if !strings.HasPrefix(marker, "+") {
		return "", "", false
	}
	return line[:len(line)-len(trimmed)], marker, true
}

// writeRegisterFiles writes the register.go of each package that serves an
// API group, from the kinds the copies written into it mark
// +kubebuilder:object:root=true. contents holds what was written for each
// copy; when it is nil, the copies on disk are read instead. The files are
// written only after every register.go is generated, so a failure leaves the
// checked-in files as they were.
func writeRegisterFiles(root string, cfg *config, contents [][]byte) error {
	registers, err := registerContents(root, cfg, contents)
	if err != nil {
		return err
	}
	for i, pkg := range cfg.Packages {
		if err := os.WriteFile(filepath.Join(root, pkg.Dir, "register.go"), registers[i], 0o644); err != nil {
			return err
		}
	}
	return nil
}

// registerContents returns, for each package that serves an API group, the
// content of its register.go. contents holds what was written for each copy;
// when it is nil, the copies on disk are read instead.
func registerContents(root string, cfg *config, contents [][]byte) ([][]byte, error) {
	var registers [][]byte
	for _, pkg := range cfg.Packages {
		var packageContents [][]byte
		for i, spec := range cfg.Copies {
			if filepath.Dir(spec.Output) != pkg.Dir {
				continue
			}
			if contents != nil {
				packageContents = append(packageContents, contents[i])
				continue
			}
			current, err := os.ReadFile(filepath.Join(root, spec.Output))
			if err != nil {
				return nil, err
			}
			packageContents = append(packageContents, current)
		}
		content, err := registerGo(pkg, packageContents)
		if err != nil {
			return nil, err
		}
		registers = append(registers, content)
	}
	return registers, nil
}

// registerGo returns the register.go of spec: the group version and the known
// types of its group, from the kinds the given copy contents mark
// +kubebuilder:object:root=true. The list kind of each root kind is
// registered with it when the copies declare it.
func registerGo(spec packageSpec, contents [][]byte) ([]byte, error) {
	declared := map[string]bool{}
	rootKinds := map[string]bool{}
	for _, content := range contents {
		file, err := parser.ParseFile(token.NewFileSet(), spec.Dir, content, parser.ParseComments)
		if err != nil {
			return nil, err
		}
		// previousEnd is where the comment block run of the next declaration
		// starts: the end of the declaration above it.
		previousEnd := file.Name.End()
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				previousEnd = decl.End()
				continue
			}
			for _, s := range gen.Specs {
				typeSpec := s.(*ast.TypeSpec)
				declared[typeSpec.Name.Name] = true
				if rootMarked(file, previousEnd, gen) {
					rootKinds[typeSpec.Name.Name] = true
				}
			}
			previousEnd = gen.End()
		}
	}
	if len(rootKinds) == 0 {
		return nil, fmt.Errorf("%s: none of the types copied into it is marked +kubebuilder:object:root=true, so the package serves no kind", spec.Dir)
	}
	kinds := slices.Sorted(maps.Keys(rootKinds))

	// The registration source is rendered with error-free formatting: the
	// writes go to a byte slice, which cannot fail.
	var out []byte
	out = fmt.Appendf(out, "// Code generated by hack/ocp-api-gen. DO NOT EDIT.\n")
	out = fmt.Appendf(out, "//\n// This file registers the kinds that the tool copies into this package, which\n")
	out = fmt.Appendf(out, "// serve %s/%s. To change this file, see the documentation in\n", spec.Group, spec.Version)
	out = fmt.Appendf(out, "// hack/ocp-api-gen/main.go.\n\n")
	out = fmt.Appendf(out, "package %s\n\n", spec.Version)
	out = fmt.Appendf(out, "import (\n\tmetav1 \"k8s.io/apimachinery/pkg/apis/meta/v1\"\n\t\"k8s.io/apimachinery/pkg/runtime\"\n\t\"k8s.io/apimachinery/pkg/runtime/schema\"\n)\n\n")
	out = fmt.Appendf(out, "// GroupName is the API group this package serves.\nconst GroupName = %q\n\n", spec.Group)
	out = fmt.Appendf(out, "// SchemeGroupVersion is group version used to register these objects.\nvar SchemeGroupVersion = schema.GroupVersion{Group: GroupName, Version: %q}\n\n", spec.Version)
	out = fmt.Appendf(out, "// Kind takes an unqualified kind and returns back a Group qualified GroupKind.\nfunc Kind(kind string) schema.GroupKind {\n\treturn SchemeGroupVersion.WithKind(kind).GroupKind()\n}\n\n")
	out = fmt.Appendf(out, "// Resource takes an unqualified resource and returns a Group qualified GroupResource.\nfunc Resource(resource string) schema.GroupResource {\n\treturn SchemeGroupVersion.WithResource(resource).GroupResource()\n}\n\n")
	out = fmt.Appendf(out, "var (\n\tSchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)\n\tAddToScheme   = SchemeBuilder.AddToScheme\n)\n\n")
	out = fmt.Appendf(out, "// Adds the list of known types to Scheme.\nfunc addKnownTypes(scheme *runtime.Scheme) error {\n\tscheme.AddKnownTypes(SchemeGroupVersion,\n")
	knownTypes := map[string]bool{}
	var names []string
	for _, kind := range kinds {
		// The list kind of a root kind is registered with it, unless it is a
		// root kind of its own.
		for _, name := range []string{kind, kind + "List"} {
			if declared[name] && !knownTypes[name] {
				knownTypes[name] = true
				names = append(names, name)
			}
		}
	}
	var knownLines []string
	for _, name := range names {
		knownLines = append(knownLines, fmt.Sprintf("\t&%s{},", name))
	}
	out = append(out, strings.Join(knownLines, "\n")...)
	out = append(out, "\n)\n"...)
	out = append(out, "\tmetav1.AddToGroupVersion(scheme, SchemeGroupVersion)\n\treturn nil\n}\n"...)
	formatted, err := format.Source(out)
	if err != nil {
		return nil, fmt.Errorf("formatting generated code: %w", err)
	}
	return formatted, nil
}

// rootMarked reports whether the comment block run above a declaration holds
// the +kubebuilder:object:root=true marker. The run holds the doc comment and
// the comment blocks separated from it by blank lines, where the copied kinds
// keep their upstream markers.
func rootMarked(file *ast.File, previousEnd token.Pos, gen *ast.GenDecl) bool {
	for _, group := range file.Comments {
		if group.Pos() < previousEnd || group.End() > gen.Pos() {
			continue
		}
		if hasMarker(group, "+kubebuilder:object:root=true") {
			return true
		}
	}
	return false
}

// hasMarker reports whether a doc comment holds the given marker.
func hasMarker(doc *ast.CommentGroup, marker string) bool {
	for _, comment := range doc.List {
		if _, found, ok := splitMarkerLine(comment.Text); ok && found == marker {
			return true
		}
	}
	return false
}

// extractAll returns, for each copy in the configuration, the generated file
// before its marker transforms and patch are applied.
func extractAll(root string, cfg *config) ([][]byte, error) {
	packages := map[string]*sourcePackage{}
	// written holds the types already written, by output directory and
	// upstream package, so that a type shared by several copies is declared once.
	written := map[string]map[string]bool{}
	var result [][]byte
	for _, spec := range cfg.Copies {
		pkg := packages[spec.Source]
		if pkg == nil {
			var err error
			if pkg, err = loadPackage(filepath.Join(root, cfg.VendorDir, filepath.FromSlash(spec.Source))); err != nil {
				return nil, err
			}
			packages[spec.Source] = pkg
		}
		key := filepath.Dir(spec.Output) + "\n" + spec.Source
		if written[key] == nil {
			written[key] = map[string]bool{}
		}
		content, err := extract(pkg, spec, written[key])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", spec.Output, err)
		}
		result = append(result, content)
	}
	return result, nil
}

// sourcePackage is a parsed upstream package.
type sourcePackage struct {
	fset  *token.FileSet
	files []*sourceFile
	// types maps a type name to its declaration.
	types map[string]*typeDecl
}

type sourceFile struct {
	source []byte
	ast    *ast.File
	// imports maps the name a package is referred to by in this file to its import path.
	imports map[string]string
}

type typeDecl struct {
	file *sourceFile
	decl *ast.GenDecl
	spec *ast.TypeSpec
}

func loadPackage(dir string) (*sourcePackage, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("%s is not vendored: go mod vendor only keeps packages the module imports, "+
			"so import the package from a test, as api/openshift/upstream_copies_test.go does", dir)
	}
	if err != nil {
		return nil, err
	}
	pkg := &sourcePackage{fset: token.NewFileSet(), types: map[string]*typeDecl{}}
	// os.ReadDir sorts by name, which keeps the output order stable.
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || strings.HasPrefix(name, "zz_generated") {
			continue
		}
		source, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		if err := pkg.addFile(filepath.Join(dir, name), source); err != nil {
			return nil, err
		}
	}
	return pkg, nil
}

func (p *sourcePackage) addFile(name string, source []byte) error {
	parsed, err := parser.ParseFile(p.fset, name, source, parser.ParseComments)
	if err != nil {
		return err
	}
	file := &sourceFile{source: source, ast: parsed, imports: map[string]string{}}
	for _, imp := range parsed.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return err
		}
		// Without an explicit name, assume the package is named after the last
		// element of its path. That holds for the packages API types import.
		alias := path.Base(importPath)
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		file.imports[alias] = importPath
	}
	for _, decl := range parsed.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			typeSpec := spec.(*ast.TypeSpec)
			p.types[typeSpec.Name.Name] = &typeDecl{file: file, decl: gen, spec: typeSpec}
		}
	}
	p.files = append(p.files, file)
	return nil
}

// closure returns the root types and every type of the package they refer to,
// directly or not.
func (p *sourcePackage) closure(roots []string) (map[string]bool, error) {
	selected := map[string]bool{}
	queue := append([]string{}, roots...)
	for _, root := range roots {
		if p.types[root] == nil {
			return nil, fmt.Errorf("upstream type %s not found", root)
		}
	}
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if selected[name] {
			continue
		}
		selected[name] = true
		spec := p.types[name].spec
		params := map[string]bool{}
		if spec.TypeParams != nil {
			for _, field := range spec.TypeParams.List {
				for _, param := range field.Names {
					params[param.Name] = true
				}
				queue = append(queue, p.localTypes(field.Type, params)...)
			}
		}
		queue = append(queue, p.localTypes(spec.Type, params)...)
	}
	return selected, nil
}

// localTypes returns the types of the package that a type expression refers
// to. It only looks where a type can appear, so a field that happens to be
// named like an unrelated type does not select that type.
func (p *sourcePackage) localTypes(expr ast.Expr, typeParams map[string]bool) []string {
	var names []string
	var walk func(ast.Expr)
	walkFields := func(list *ast.FieldList) {
		if list == nil {
			return
		}
		for _, field := range list.List {
			walk(field.Type)
		}
	}
	walk = func(expr ast.Expr) {
		switch t := expr.(type) {
		case *ast.Ident:
			if p.types[t.Name] != nil && !typeParams[t.Name] {
				names = append(names, t.Name)
			}
		case *ast.StarExpr:
			walk(t.X)
		case *ast.ParenExpr:
			walk(t.X)
		case *ast.ArrayType:
			walk(t.Elt)
		case *ast.Ellipsis:
			walk(t.Elt)
		case *ast.MapType:
			walk(t.Key)
			walk(t.Value)
		case *ast.ChanType:
			walk(t.Value)
		case *ast.StructType:
			walkFields(t.Fields)
		case *ast.InterfaceType:
			walkFields(t.Methods)
		case *ast.FuncType:
			walkFields(t.Params)
			walkFields(t.Results)
		case *ast.IndexExpr:
			walk(t.X)
			walk(t.Index)
		case *ast.IndexListExpr:
			walk(t.X)
			for _, index := range t.Indices {
				walk(index)
			}
		case *ast.BinaryExpr: // a union in a type constraint
			walk(t.X)
			walk(t.Y)
		case *ast.UnaryExpr: // ~T in a type constraint
			walk(t.X)
		}
	}
	walk(expr)
	return names
}

// extract returns the generated file for spec before its patch is applied.
// Types present in written are left out, and the types it writes are added.
func extract(pkg *sourcePackage, spec copySpec, written map[string]bool) ([]byte, error) {
	selected, err := pkg.closure(spec.Roots)
	if err != nil {
		return nil, err
	}

	var decls []string
	imports := map[string]string{}
	// emitted holds the types this file declares: the selected ones that no
	// earlier copy wrote.
	emitted := map[string]bool{}
	for _, file := range pkg.files {
		for _, decl := range file.ast.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			var texts []string
			switch gen.Tok {
			case token.TYPE:
				for _, s := range gen.Specs {
					typeSpec := s.(*ast.TypeSpec)
					if !selected[typeSpec.Name.Name] || written[typeSpec.Name.Name] {
						continue
					}
					written[typeSpec.Name.Name] = true
					emitted[typeSpec.Name.Name] = true
					texts = append(texts, pkg.typeText(file, gen, typeSpec))
				}
			case token.CONST:
				wanted, err := constBlockWanted(gen, selected, written)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", pkg.fset.Position(gen.Pos()), err)
				}
				if wanted {
					texts = append(texts, pkg.text(file, pkg.declarationStart(file, gen), gen.End()))
				}
			}
			if len(texts) == 0 {
				continue
			}
			decls = append(decls, texts...)
			if err := collectImports(file, gen, emitted, imports); err != nil {
				return nil, err
			}
		}
	}
	if len(decls) == 0 {
		return nil, fmt.Errorf("an earlier copy already wrote every type reachable from %s", strings.Join(spec.Roots, ", "))
	}

	// The copy is rendered with error-free formatting: the writes go to a
	// byte slice, which cannot fail.
	var out []byte
	out = fmt.Appendf(out, "// Code generated by hack/ocp-api-gen from %s. DO NOT EDIT.\n", spec.Source)
	out = fmt.Appendf(out, "//\n// These are the upstream declarations reachable from %s", strings.Join(spec.Roots, ", "))
	if !spec.Markers.empty() {
		out = append(out, ",\n// with the HyperShift marker changes declared in the ocp-api-gen configuration applied"...)
	}
	if spec.Patch != "" {
		out = fmt.Appendf(out, ",\n// with the HyperShift changes in %s applied", spec.Patch)
	}
	out = append(out, ".\n// To change this file, see the documentation in hack/ocp-api-gen/main.go.\n\n"...)
	out = fmt.Appendf(out, "package %s\n\n", spec.Package)
	if len(imports) > 0 {
		out = append(out, "import (\n"...)
		aliases := make([]string, 0, len(imports))
		for alias := range imports {
			aliases = append(aliases, alias)
		}
		sort.Slice(aliases, func(i, j int) bool { return imports[aliases[i]] < imports[aliases[j]] })
		for _, alias := range aliases {
			if alias == path.Base(imports[alias]) {
				out = fmt.Appendf(out, "\t%q\n", imports[alias])
			} else {
				out = fmt.Appendf(out, "\t%s %q\n", alias, imports[alias])
			}
		}
		out = append(out, ")\n\n"...)
	}
	out = append(out, strings.Join(decls, "\n\n")...)
	out = append(out, "\n"...)
	formatted, err := format.Source(out)
	if err != nil {
		return nil, fmt.Errorf("formatting generated code: %w", err)
	}
	return formatted, nil
}

// constBlockWanted reports whether a constant declaration holds constants of
// the selected types. A declaration either belongs to the selected types as a
// whole or not at all: one that also declares constants of other types cannot
// be copied without them.
func constBlockWanted(gen *ast.GenDecl, selected, written map[string]bool) (bool, error) {
	var in, out []string
	for _, s := range gen.Specs {
		value := s.(*ast.ValueSpec)
		ident, ok := value.Type.(*ast.Ident)
		if !ok {
			continue
		}
		if selected[ident.Name] {
			in = append(in, ident.Name)
		} else {
			out = append(out, ident.Name)
		}
	}
	if len(in) == 0 {
		return false, nil
	}
	if len(out) > 0 {
		return false, fmt.Errorf("constant declaration mixes selected type %s with unselected type %s", in[0], out[0])
	}
	// The constants travel with their type: skip them when an earlier copy
	// wrote the type, and with it these constants.
	key := "const " + gen.Specs[0].(*ast.ValueSpec).Names[0].Name
	if written[key] {
		return false, nil
	}
	written[key] = true
	return true, nil
}

// typeText returns the source of a type declaration with its documentation.
func (p *sourcePackage) typeText(file *sourceFile, gen *ast.GenDecl, spec *ast.TypeSpec) string {
	end := spec.End()
	if spec.Comment != nil {
		end = spec.Comment.End()
	}
	if !gen.Lparen.IsValid() {
		return p.text(file, p.declarationStart(file, gen), end)
	}
	// Part of a grouped declaration: write it as a declaration of its own.
	text := "type " + p.text(file, spec.Pos(), end)
	if spec.Doc != nil {
		text = p.text(file, spec.Doc.Pos(), spec.Doc.End()) + "\n" + text
	}
	return text
}

func (p *sourcePackage) text(file *sourceFile, start, end token.Pos) string {
	return string(file.source[p.fset.Position(start).Offset:p.fset.Position(end).Offset])
}

func declStart(gen *ast.GenDecl) token.Pos {
	if gen.Doc != nil {
		return gen.Doc.Pos()
	}
	return gen.Pos()
}

// declarationStart returns the position where the text of a declaration
// starts: its doc comment, extended back over the comment blocks that precede
// it separated by blank lines. Upstream holds the markers of a kind in such a
// block, above its doc comment.
func (p *sourcePackage) declarationStart(file *sourceFile, gen *ast.GenDecl) token.Pos {
	offset := p.fset.Position(declStart(gen)).Offset
	for offset > 0 {
		newline := bytes.LastIndexByte(file.source[:offset], '\n')
		if newline < 0 {
			break
		}
		// previous is the line above the region, above the line above it.
		previousStart := bytes.LastIndexByte(file.source[:newline], '\n') + 1
		previous := strings.TrimSpace(string(file.source[previousStart:newline]))
		if previous != "" {
			if !strings.HasPrefix(previous, "//") {
				break
			}
			offset = previousStart
			continue
		}
		// The comment block run continues above a blank line only when the
		// line above the blank is a comment line.
		if previousStart == 0 {
			break
		}
		aboveEnd := previousStart - 1
		aboveStart := bytes.LastIndexByte(file.source[:aboveEnd], '\n') + 1
		if !strings.HasPrefix(strings.TrimSpace(string(file.source[aboveStart:aboveEnd])), "//") {
			break
		}
		offset = aboveStart
	}
	return p.fset.File(gen.Pos()).Pos(offset)
}

// collectImports records the packages a copied declaration refers to. emitted
// names the types that the file being generated declares.
func collectImports(file *sourceFile, gen *ast.GenDecl, emitted map[string]bool, imports map[string]string) error {
	var err error
	record := func(node ast.Node) {
		ast.Inspect(node, func(n ast.Node) bool {
			selector, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := selector.X.(*ast.Ident)
			if !ok || ident.Obj != nil {
				return true
			}
			importPath, ok := file.imports[ident.Name]
			if !ok {
				return true
			}
			if existing, ok := imports[ident.Name]; ok && existing != importPath {
				err = fmt.Errorf("import name %s refers to both %s and %s", ident.Name, existing, importPath)
			}
			imports[ident.Name] = importPath
			return true
		})
	}
	for _, s := range gen.Specs {
		// In a grouped type declaration only some types are written to this
		// file: the others are not selected, or an earlier copy wrote them.
		if typeSpec, ok := s.(*ast.TypeSpec); ok && !emitted[typeSpec.Name.Name] {
			continue
		}
		record(s)
	}
	return err
}
