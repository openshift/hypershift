// compare-cpo-overrides reports whether two versions of the CPO image override
// table (overrides.yaml) hold the same override entries, so that a change
// between them cannot alter which CPO image the HyperShift operator selects.
//
// Usage:
//
//	go run ./hack/compare-cpo-overrides <base.yaml> <head.yaml>
//
// Exit codes: 0 when every platform has the same ordered override entries,
// 1 when any platform's entries differ, 2 on any error. Both files are decoded
// strictly, so unknown or duplicate keys are errors rather than silently
// dropped. Comments, formatting, quoting, anchors and testing blocks are
// ignored, and a platform section without entries counts as absent.
package main

import (
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"

	controlplaneoperatoroverrides "github.com/openshift/hypershift/hypershift-operator/controlplaneoperator-overrides"

	"gopkg.in/yaml.v2"
)

const (
	exitEquivalent = 0
	exitDifferent  = 1
	exitError      = 2
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: compare-cpo-overrides <base.yaml> <head.yaml>")
		return exitError
	}
	base, err := os.ReadFile(args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return exitError
	}
	head, err := os.ReadFile(args[1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return exitError
	}

	differing, err := differingPlatforms(base, head)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return exitError
	}
	if len(differing) > 0 {
		fmt.Printf("Override entries differ for: %s\n", strings.Join(differing, ", "))
		return exitDifferent
	}
	fmt.Println("Override entries are identical for every platform")
	return exitEquivalent
}

// differingPlatforms returns the sorted platform keys whose ordered override
// entries differ between base and head.
func differingPlatforms(base, head []byte) ([]string, error) {
	baseEntries, err := overrideEntries(base)
	if err != nil {
		return nil, fmt.Errorf("decoding base overrides: %w", err)
	}
	headEntries, err := overrideEntries(head)
	if err != nil {
		return nil, fmt.Errorf("decoding head overrides: %w", err)
	}

	platforms := map[string]struct{}{}
	for p := range baseEntries {
		platforms[p] = struct{}{}
	}
	for p := range headEntries {
		platforms[p] = struct{}{}
	}
	var differing []string
	for p := range platforms {
		if !reflect.DeepEqual(baseEntries[p], headEntries[p]) {
			differing = append(differing, p)
		}
	}
	sort.Strings(differing)
	return differing, nil
}

// overrideEntries strictly decodes an override table and returns each
// platform's override entries, in file order, keyed by the platform's YAML
// key. Platforms are discovered by reflection over CPOPlatforms, so a platform
// added there is compared without changes here. Platforms without entries are
// omitted.
func overrideEntries(content []byte) (map[string][]controlplaneoperatoroverrides.CPOOverride, error) {
	var o controlplaneoperatoroverrides.CPOOverrides
	if err := yaml.UnmarshalStrict(content, &o); err != nil {
		return nil, err
	}

	result := map[string][]controlplaneoperatoroverrides.CPOOverride{}
	v := reflect.ValueOf(o.Platforms)
	for i := 0; i < v.NumField(); i++ {
		field := v.Type().Field(i)
		platform, ok := v.Field(i).Interface().(*controlplaneoperatoroverrides.CPOPlatformOverrides)
		if !ok {
			return nil, fmt.Errorf("unexpected CPOPlatforms field %s of type %s", field.Name, field.Type)
		}
		if platform == nil || len(platform.Overrides) == 0 {
			continue
		}
		key, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		if key == "" {
			key = field.Name
		}
		result[key] = platform.Overrides
	}
	return result, nil
}
