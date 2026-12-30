package fips

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHostKernelEnabled(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		content  string
		wantFIPS bool
	}{
		{
			name:     "When the sysctl is 1, it should report FIPS enabled",
			content:  "1\n",
			wantFIPS: true,
		},
		{
			name:     "When the sysctl is 0, it should report FIPS disabled",
			content:  "0\n",
			wantFIPS: false,
		},
		{
			name:     "When the sysctl file is empty, it should report FIPS disabled",
			content:  "",
			wantFIPS: false,
		},
		{
			name:     "When the sysctl is 1 with surrounding whitespace, it should report FIPS enabled",
			content:  "  1  \n",
			wantFIPS: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "fips_enabled")
			if err := os.WriteFile(path, []byte(tc.content), 0644); err != nil {
				t.Fatal(err)
			}
			if got := hostKernelEnabled(path); got != tc.wantFIPS {
				t.Errorf("hostKernelEnabled(%q) = %v, want %v", tc.content, got, tc.wantFIPS)
			}
		})
	}

	t.Run("When the sysctl file is missing, it should report FIPS disabled", func(t *testing.T) {
		t.Parallel()
		got := hostKernelEnabled(filepath.Join(t.TempDir(), "nonexistent"))
		if got {
			t.Error("expected false for missing file")
		}
	})
}
