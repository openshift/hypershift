package ingressoperator

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type mutationFile struct {
	prefix string
	data   []byte
}

// compareMutationFiles matches each actual request against every unconsumed
// expected file. Matching is one-to-one, preserving duplicate request counts.
// In update mode, all matches are reserved before assigning names to new writes.
func compareMutationFiles(directory string, actual []mutationFile, update bool) error {
	if update {
		if err := os.MkdirAll(directory, 0755); err != nil {
			return err
		}
	}
	files, err := os.ReadDir(directory)
	if err != nil {
		return fmt.Errorf("read mutation directory %s: %w", directory, err)
	}
	expected := map[string][]byte{}
	expectedNames := []string{}
	hasMarker := false
	for _, file := range files {
		if file.Name() == ".gitkeep" && !file.IsDir() {
			hasMarker = true
			continue
		}
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".yaml") {
			return fmt.Errorf("unexpected entry in mutation directory: %s", filepath.Join(directory, file.Name()))
		}
		data, err := os.ReadFile(filepath.Join(directory, file.Name()))
		if err != nil {
			return err
		}
		expected[file.Name()] = data
		expectedNames = append(expectedNames, file.Name())
	}
	reserved := map[string]bool{}
	unmatched := []mutationFile{}
	for _, mutation := range actual {
		matched := false
		for _, name := range expectedNames {
			if !reserved[name] && bytes.Equal(mutation.data, expected[name]) {
				reserved[name] = true
				matched = true
				break
			}
		}
		if !matched {
			unmatched = append(unmatched, mutation)
		}
	}
	if !update {
		differences := []string{}
		for _, mutation := range unmatched {
			differences = append(differences, fmt.Sprintf("no expected file matches mutation:\n%s", mutation.data))
		}
		for _, name := range expectedNames {
			if !reserved[name] {
				differences = append(differences, "unexpected mutation file: "+name)
			}
		}
		if len(differences) > 0 {
			return fmt.Errorf("mutation mismatch in %s:\n%s\nregenerate with UPDATE=true", directory, strings.Join(differences, "\n"))
		}
		return nil
	}
	// Only unmatched mutations are written. In particular, an early unmatched
	// request cannot overwrite a file matched by a later request.
	for _, mutation := range unmatched {
		for ordinal := 1; ; ordinal++ {
			name := fmt.Sprintf("%s_%d.yaml", mutation.prefix, ordinal)
			if reserved[name] {
				continue
			}
			if err := os.WriteFile(filepath.Join(directory, name), mutation.data, 0644); err != nil {
				return err
			}
			reserved[name] = true
			break
		}
	}
	for _, name := range expectedNames {
		if !reserved[name] {
			if err := os.Remove(filepath.Join(directory, name)); err != nil {
				return err
			}
		}
	}
	if len(actual) == 0 && !hasMarker {
		return os.WriteFile(filepath.Join(directory, ".gitkeep"), nil, 0644)
	}
	if len(actual) > 0 && hasMarker {
		return os.Remove(filepath.Join(directory, ".gitkeep"))
	}
	return nil
}

//nolint:hypershiftlinter // testfuncstructure: validates the test-only fixture matching and regeneration helper
func TestCompareMutationFiles(t *testing.T) {
	const prefix = "ConfigMapClustersExampleConfig_Update"
	const first = prefix + "_1.yaml"
	const second = prefix + "_2.yaml"
	const ninth = prefix + "_9.yaml"
	const oldBody = "action: Update\nbody:\n  data:\n    value: old\n"
	const newBody = "action: Update\nbody:\n  data:\n    value: new\n"
	tests := []struct {
		name          string
		files         map[string]string
		actual        []mutationFile
		update        bool
		expectedError string
		wantFiles     map[string]string
		preserved     []string
	}{
		{
			name:      "When request order and ordinals differ, it should match every file by content",
			files:     map[string]string{first: oldBody, ninth: newBody},
			actual:    []mutationFile{{prefix, []byte(newBody)}, {prefix, []byte(oldBody)}},
			preserved: []string{first, ninth},
		},
		{
			name:      "When a later mutation matches an existing file, it should reserve that file before writing",
			files:     map[string]string{first: oldBody, second: "stale\n"},
			actual:    []mutationFile{{prefix, []byte(newBody)}, {prefix, []byte(oldBody)}},
			update:    true,
			wantFiles: map[string]string{first: oldBody, second: newBody},
			preserved: []string{first},
		},
		{
			name:      "When all mutations match during regeneration, it should preserve files and ordinals",
			files:     map[string]string{first: oldBody, ninth: newBody},
			actual:    []mutationFile{{prefix, []byte(newBody)}, {prefix, []byte(oldBody)}},
			update:    true,
			preserved: []string{first, ninth},
		},
		{
			name:          "When a duplicate request has no second fixture, it should report the missing mutation",
			files:         map[string]string{first: oldBody},
			actual:        []mutationFile{{prefix, []byte(oldBody)}, {prefix, []byte(oldBody)}},
			expectedError: "no expected file matches mutation",
			preserved:     []string{first},
		},
		{
			name:          "When a duplicate fixture has no second request, it should report the extra file",
			files:         map[string]string{first: oldBody, second: oldBody},
			actual:        []mutationFile{{prefix, []byte(oldBody)}},
			expectedError: "unexpected mutation file: " + second,
		},
		{
			name:      "When regenerating duplicate mutations, it should retain the match and write another file",
			files:     map[string]string{first: oldBody},
			actual:    []mutationFile{{prefix, []byte(oldBody)}, {prefix, []byte(oldBody)}},
			update:    true,
			wantFiles: map[string]string{first: oldBody, second: oldBody},
			preserved: []string{first},
		},
		{
			name:      "When regeneration removes a mutation, it should delete only the unmatched file",
			files:     map[string]string{first: oldBody, ninth: newBody},
			actual:    []mutationFile{{prefix, []byte(newBody)}},
			update:    true,
			wantFiles: map[string]string{ninth: newBody},
			preserved: []string{ninth},
		},
		{
			name:          "When a payload changes, it should report both the missing match and the stale expectation",
			files:         map[string]string{first: oldBody},
			actual:        []mutationFile{{prefix, []byte(newBody)}},
			expectedError: "no expected file matches mutation",
		},
		{
			name:      "When regeneration has no mutations, it should retain an empty directory marker",
			files:     map[string]string{first: oldBody},
			update:    true,
			wantFiles: map[string]string{".gitkeep": ""},
		},
		{
			name:      "When there are no mutations or expectations, it should preserve the marker",
			files:     map[string]string{".gitkeep": ""},
			update:    true,
			preserved: []string{".gitkeep"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			directory := t.TempDir()
			timestamp := time.Unix(1, 0)
			for name, data := range tt.files {
				path := filepath.Join(directory, name)
				require.NoError(t, os.WriteFile(path, []byte(data), 0644))
				require.NoError(t, os.Chtimes(path, timestamp, timestamp))
			}
			err := compareMutationFiles(directory, tt.actual, tt.update)
			if tt.expectedError != "" {
				require.ErrorContains(t, err, tt.expectedError)
			} else {
				require.NoError(t, err)
			}
			if tt.update {
				require.NoError(t, compareMutationFiles(directory, tt.actual, false))
			}
			expected := tt.wantFiles
			if expected == nil {
				expected = tt.files
			}
			files, err := os.ReadDir(directory)
			require.NoError(t, err)
			got := map[string]string{}
			for _, file := range files {
				data, err := os.ReadFile(filepath.Join(directory, file.Name()))
				require.NoError(t, err)
				got[file.Name()] = string(data)
			}
			require.Equal(t, expected, got)
			for _, name := range tt.preserved {
				info, err := os.Stat(filepath.Join(directory, name))
				require.NoError(t, err)
				require.Equal(t, timestamp, info.ModTime(), "matching file %s was rewritten", name)
			}
		})
	}
}
