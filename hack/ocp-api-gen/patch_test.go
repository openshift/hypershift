package main

import (
	"testing"

	. "github.com/onsi/gomega"
)

func TestApplyPatch(t *testing.T) {
	const patch = `--- a/file
+++ b/file
@@ -2,3 +2,3 @@
 before
-old
+new
 after
`
	tests := []struct {
		name      string
		source    string
		patch     string
		want      string
		wantError string
	}{
		{
			name:   "When the lines are where the hunk expects them, it should apply the hunk",
			source: "first\nbefore\nold\nafter\nlast\n",
			patch:  patch,
			want:   "first\nbefore\nnew\nafter\nlast\n",
		},
		{
			name:   "When the lines have moved, it should apply the hunk where they are now",
			source: "first\nadded one\nadded two\nadded three\nbefore\nold\nafter\nlast\n",
			patch:  patch,
			want:   "first\nadded one\nadded two\nadded three\nbefore\nnew\nafter\nlast\n",
		},
		{
			name:      "When a removed line has changed, it should fail",
			source:    "first\nbefore\nold but changed\nafter\nlast\n",
			patch:     patch,
			wantError: "does not apply",
		},
		{
			name:      "When a context line has changed, it should fail",
			source:    "first\nbefore\nold\nafter but changed\nlast\n",
			patch:     patch,
			wantError: "does not apply",
		},
		{
			name:   "When the same lines occur twice, it should apply the hunk to the occurrence closest to its position",
			source: "before\nold\nafter\nfiller one\nfiller two\nbefore\nold\nafter\n",
			patch: `@@ -6,3 +6,3 @@
 before
-old
+new
 after
`,
			want: "before\nold\nafter\nfiller one\nfiller two\nbefore\nnew\nafter\n",
		},
		{
			name:   "When two hunks change identical lines, it should apply each to its own occurrence",
			source: "before\nold\nafter\nfiller\nbefore\nold\nafter\n",
			patch: `@@ -1,3 +1,3 @@
 before
-old
+new one
 after
@@ -5,3 +5,3 @@
 before
-old
+new two
 after
`,
			want: "before\nnew one\nafter\nfiller\nbefore\nnew two\nafter\n",
		},
		{
			name:   "When earlier lines moved both hunks, it should carry the shift over to the second hunk",
			source: "added one\nadded two\nbefore\nold\nafter\nfiller\nbefore\nold\nafter\nbefore\nold\nafter\n",
			patch: `@@ -1,3 +1,3 @@
 before
-old
+new one
 after
@@ -5,3 +5,3 @@
 before
-old
+new two
 after
`,
			want: "added one\nadded two\nbefore\nnew one\nafter\nfiller\nbefore\nnew two\nafter\nbefore\nold\nafter\n",
		},
		{
			name:   "When a hunk only adds lines, it should insert them after its context",
			source: "first\nsecond\n",
			patch: `@@ -1,2 +1,3 @@
 first
+inserted
 second
`,
			want: "first\ninserted\nsecond\n",
		},
		{
			name:      "When the patch has no hunks, it should fail",
			source:    "first\n",
			patch:     "--- a/file\n+++ b/file\n",
			wantError: "patch has no hunks",
		},
		{
			name:      "When the patch has a malformed line, it should fail",
			source:    "first\n",
			patch:     "@@ -1,1 +1,1 @@\n?first\n",
			wantError: "unexpected line in patch",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			got, err := applyPatch([]byte(tt.source), []byte(tt.patch))
			if tt.wantError != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantError)))
				return
			}
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(string(got)).To(Equal(tt.want))
		})
	}
}
