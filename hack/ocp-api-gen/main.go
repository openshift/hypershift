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
//     order, and
//  4. applies the patch.
//
// Functions, methods, variables and anything the root types do not reach are
// left out. Types from other packages stay imported.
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
	"os"
	"os/exec"
	"path"
	"path/filepath"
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
	// Copies lists the files to generate. A type reached by more than one copy
	// in the same output directory is written by the first one that reaches it.
	Copies []copySpec `json:"copies"`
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
	contents := upstream
	if m != modeWriteUpstream {
		contents = nil
		for i, spec := range cfg.Copies {
			content, err := patched(root, spec, upstream[i])
			if err != nil {
				return err
			}
			contents = append(contents, content)
		}
	}
	for i, spec := range cfg.Copies {
		if err := os.WriteFile(filepath.Join(root, spec.Output), contents[i], 0o644); err != nil {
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
	for i, spec := range cfg.Copies {
		if spec.Output == "" || spec.Package == "" || spec.Source == "" || len(spec.Roots) == 0 {
			return nil, fmt.Errorf("%s: copies[%d]: output, package, source and roots are required", file, i)
		}
		if outputs[spec.Output] {
			return nil, fmt.Errorf("%s: copies[%d]: %s is generated more than once", file, i, spec.Output)
		}
		outputs[spec.Output] = true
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
	for i, spec := range cfg.Copies {
		want, err := patched(root, spec, upstream[i])
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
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
// and the current content of each generated file as that file's patch.
func updatePatchFiles(root string, cfg *config) error {
	upstream, err := extractAll(root, cfg)
	if err != nil {
		return err
	}
	for i, spec := range cfg.Copies {
		current, err := os.ReadFile(filepath.Join(root, spec.Output))
		if err != nil {
			return err
		}
		if bytes.Equal(current, upstream[i]) {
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
		patch, err := diff(upstream[i], current, spec.Output)
		if err != nil {
			return err
		}
		result, err := applyPatch(upstream[i], patch)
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
	return nil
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

// extractAll returns, for each copy in the configuration, the generated file
// before its patch is applied.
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
					texts = append(texts, pkg.text(file, declStart(gen), gen.End()))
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

	var out bytes.Buffer
	fmt.Fprintf(&out, "// Code generated by hack/ocp-api-gen from %s. DO NOT EDIT.\n", spec.Source)
	fmt.Fprintf(&out, "//\n// These are the upstream declarations reachable from %s", strings.Join(spec.Roots, ", "))
	if spec.Patch != "" {
		fmt.Fprintf(&out, ",\n// with the HyperShift changes in %s applied", spec.Patch)
	}
	fmt.Fprintf(&out, ".\n// To change this file, see the documentation in hack/ocp-api-gen/main.go.\n\n")
	fmt.Fprintf(&out, "package %s\n\n", spec.Package)
	if len(imports) > 0 {
		out.WriteString("import (\n")
		aliases := make([]string, 0, len(imports))
		for alias := range imports {
			aliases = append(aliases, alias)
		}
		sort.Slice(aliases, func(i, j int) bool { return imports[aliases[i]] < imports[aliases[j]] })
		for _, alias := range aliases {
			if alias == path.Base(imports[alias]) {
				fmt.Fprintf(&out, "\t%q\n", imports[alias])
			} else {
				fmt.Fprintf(&out, "\t%s %q\n", alias, imports[alias])
			}
		}
		out.WriteString(")\n\n")
	}
	out.WriteString(strings.Join(decls, "\n\n"))
	out.WriteString("\n")
	formatted, err := format.Source(out.Bytes())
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
		return p.text(file, declStart(gen), end)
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
