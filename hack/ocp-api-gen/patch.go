package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// hunk is one change of a unified diff.
type hunk struct {
	header string
	// start is the line, counted from 1, where the hunk expects its old lines.
	start int
	// before and after are the lines the hunk replaces and their replacement.
	// Both include the context lines.
	before, after []string
}

var hunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+\d+(?:,\d+)? @@`)

// applyPatch applies a unified diff of a single file to source.
//
// A hunk applies only where all of its context and removed lines are present
// unchanged. They may have moved, as they do when upstream adds or removes
// declarations elsewhere in the file, but there is no fuzzy matching: a change
// to any of those lines is an error, so that a person looks at it.
func applyPatch(source, patch []byte) ([]byte, error) {
	hunks, err := parseHunks(patch)
	if err != nil {
		return nil, err
	}
	lines := splitLines(source)
	var result []string
	// next is the index of the first source line not yet consumed, and shift
	// is how far the previous hunk was found from where it expected to be.
	next, shift := 0, 0
	for _, h := range hunks {
		expected := h.start - 1 + shift
		at := findLines(lines, h.before, next, expected)
		if at < 0 {
			return nil, fmt.Errorf("hunk %q does not apply: these lines are not in the upstream source any more:\n%s",
				h.header, strings.Join(h.before, "\n"))
		}
		shift += at - expected
		result = append(result, lines[next:at]...)
		result = append(result, h.after...)
		next = at + len(h.before)
	}
	result = append(result, lines[next:]...)
	return []byte(strings.Join(result, "\n") + "\n"), nil
}

func parseHunks(patch []byte) ([]hunk, error) {
	var hunks []hunk
	for _, line := range splitLines(patch) {
		if match := hunkHeader.FindStringSubmatch(line); match != nil {
			start, err := strconv.Atoi(match[1])
			if err != nil {
				return nil, err
			}
			hunks = append(hunks, hunk{header: line, start: start})
			continue
		}
		if len(hunks) == 0 {
			// File headers come before the first hunk.
			continue
		}
		current := &hunks[len(hunks)-1]
		switch {
		case line == "":
			// Some tools strip the trailing space of an empty context line.
			current.before = append(current.before, "")
			current.after = append(current.after, "")
		case line[0] == ' ':
			current.before = append(current.before, line[1:])
			current.after = append(current.after, line[1:])
		case line[0] == '-':
			current.before = append(current.before, line[1:])
		case line[0] == '+':
			current.after = append(current.after, line[1:])
		case line[0] == '\\':
			// "\ No newline at end of file": generated files end with a newline.
		default:
			return nil, fmt.Errorf("unexpected line in patch: %q", line)
		}
	}
	if len(hunks) == 0 {
		return nil, fmt.Errorf("patch has no hunks")
	}
	return hunks, nil
}

// findLines returns the index at or after from where want occurs in lines,
// choosing the occurrence closest to expected, or -1 if there is none.
func findLines(lines, want []string, from, expected int) int {
	best := -1
	for at := from; at+len(want) <= len(lines); at++ {
		if !equalLines(lines[at:at+len(want)], want) {
			continue
		}
		if best < 0 || abs(at-expected) < abs(best-expected) {
			best = at
		}
	}
	return best
}

func equalLines(a, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// splitLines splits text into lines, without a final empty line for the
// newline that ends the text.
func splitLines(text []byte) []string {
	if len(text) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(text), "\n"), "\n")
}
