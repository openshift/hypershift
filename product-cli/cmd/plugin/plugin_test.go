package plugin

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/spf13/cobra"
)

type fakeHandler struct {
	plugins      map[string]string
	executeErr   error
	lookupErr    error
	executedPath string
	executedArgs []string
	lookedUp     []string
}

func (f *fakeHandler) Lookup(name string) (string, error) {
	f.lookedUp = append(f.lookedUp, name)
	if path, ok := f.plugins[name]; ok {
		return path, nil
	}
	if f.lookupErr != nil {
		return "", f.lookupErr
	}
	return "", ErrNotFound
}

func (f *fakeHandler) Execute(executablePath string, args, _ []string) error {
	f.executedPath = executablePath
	f.executedArgs = args
	return f.executeErr
}

func newTestRoot() *cobra.Command {
	root := &cobra.Command{Use: "hcp", Run: func(*cobra.Command, []string) {}}
	create := &cobra.Command{Use: "create"}
	create.AddCommand(&cobra.Command{Use: "cluster", Run: func(*cobra.Command, []string) {}})
	root.AddCommand(create)
	return root
}

func TestHandleCommand(t *testing.T) {
	const fromHubPath = "/usr/local/bin/hcp-from-hub"

	testCases := []struct {
		name             string
		args             []string
		executeErr       error
		lookupErr        error
		expectFound      bool
		expectErr        bool
		expectLookup     bool
		expectedExecArgs []string
	}{
		{
			name: "When no arguments are given, it should not dispatch to a plugin",
			args: nil,
		},
		{
			name: "When the first argument is a flag, it should not dispatch to a plugin",
			args: []string{"--help"},
		},
		{
			name: "When the first argument is a built-in command, it should not dispatch to a plugin",
			args: []string{"create", "cluster", "aws"},
		},
		{
			name: "When the first argument is the cobra help command, it should not dispatch to a plugin",
			args: []string{"help"},
		},
		{
			name: "When the first argument is the cobra completion command, it should not dispatch to a plugin",
			args: []string{"completion", "bash"},
		},
		{
			name:             "When the first argument names an installed plugin, it should execute it with the remaining arguments",
			args:             []string{"from-hub", "create", "aws", "--name", "example"},
			expectFound:      true,
			expectLookup:     true,
			expectedExecArgs: []string{"create", "aws", "--name", "example"},
		},
		{
			name:             "When the plugin fails to execute, it should return the error",
			args:             []string{"from-hub"},
			executeErr:       errors.New("exec format error"),
			expectFound:      true,
			expectErr:        true,
			expectLookup:     true,
			expectedExecArgs: []string{},
		},
		{
			name:         "When the first argument is unknown and no plugin is installed, it should not dispatch to a plugin",
			args:         []string{"not-installed"},
			expectLookup: true,
		},
		{
			name: "When the first argument is the cobra completion callback, it should not dispatch to a plugin",
			args: []string{cobra.ShellCompRequestCmd, "create", "clu"},
		},
		{
			name: "When the first argument is the no-description completion callback, it should not dispatch to a plugin",
			args: []string{cobra.ShellCompNoDescRequestCmd, "cre"},
		},
		{
			name:         "When plugin resolution fails, it should return the error and not run the plugin",
			args:         []string{"../evil"},
			lookupErr:    fmt.Errorf("invalid plugin name %q", "../evil"),
			expectErr:    true,
			expectLookup: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			handler := &fakeHandler{
				plugins:    map[string]string{"from-hub": fromHubPath},
				executeErr: tc.executeErr,
				lookupErr:  tc.lookupErr,
			}

			found, err := HandleCommand(newTestRoot(), handler, tc.args)

			g.Expect(found).To(Equal(tc.expectFound))
			if tc.expectErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).ToNot(HaveOccurred())
			}
			if tc.expectLookup {
				g.Expect(handler.lookedUp).To(Equal([]string{tc.args[0]}))
			} else {
				g.Expect(handler.lookedUp).To(BeEmpty())
			}
			if tc.expectFound {
				g.Expect(handler.executedPath).To(Equal(fromHubPath))
				g.Expect(handler.executedArgs).To(Equal(tc.expectedExecArgs))
			} else {
				g.Expect(handler.executedPath).To(BeEmpty())
			}
		})
	}

	// Regression test for dispatch stealing cobra's hidden completion
	// callbacks: when HandleCommand declines to dispatch, the same root
	// command must go on to produce completions through cobra's Execute,
	// exactly as hcp's main does.
	for _, callback := range []string{cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd} {
		t.Run("When the first argument is "+callback+", cobra should still produce completions", func(t *testing.T) {
			g := NewWithT(t)
			// The real handler rejects these names as invalid plugin names;
			// if dispatch steals the callback, HandleCommand surfaces that
			// error instead of letting cobra produce completions.
			handler := &fakeHandler{
				lookupErr: fmt.Errorf("invalid plugin name %q", callback),
			}
			root := newTestRoot()
			var out bytes.Buffer
			root.SetOut(&out)

			args := []string{callback, "cre"}
			found, err := HandleCommand(root, handler, args)
			g.Expect(found).To(BeFalse())
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(handler.lookedUp).To(BeEmpty())

			root.SetArgs(args)
			g.Expect(root.Execute()).To(Succeed())
			g.Expect(out.String()).To(ContainSubstring("create"))
		})
	}
}

// TestHandleCommandCompletionCallbacks is a regression test for dispatch
// stealing cobra's hidden completion callbacks: when HandleCommand declines
// to dispatch, the same root command must go on to produce completions
// through cobra's Execute for both callbacks, exactly as hcp's main does.
func writeExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}
	return path
}

func TestDefaultHandler_Lookup(t *testing.T) {
	t.Run("When the plugin is only in $PATH, it should return the $PATH executable", func(t *testing.T) {
		g := NewWithT(t)
		pathDir := t.TempDir()
		expected := writeExecutable(t, pathDir, "hcp-from-hub")
		t.Setenv("PATH", pathDir)

		path, err := (&DefaultHandler{searchDirs: []string{t.TempDir()}}).Lookup("from-hub")

		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(path).To(Equal(expected))
	})

	t.Run("When the plugin is next to hcp and in $PATH, it should prefer the one next to hcp", func(t *testing.T) {
		g := NewWithT(t)
		pathDir, selfDir := t.TempDir(), t.TempDir()
		writeExecutable(t, pathDir, "hcp-from-hub")
		expected := writeExecutable(t, selfDir, "hcp-from-hub")
		t.Setenv("PATH", pathDir)

		path, err := (&DefaultHandler{searchDirs: []string{selfDir}}).Lookup("from-hub")

		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(path).To(Equal(expected))
	})

	t.Run("When the plugin file is not executable, it should not be found", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("executable bits are not used on Windows")
		}
		g := NewWithT(t)
		pathDir := t.TempDir()
		g.Expect(os.WriteFile(filepath.Join(pathDir, "hcp-from-hub"), []byte("data"), 0o644)).To(Succeed())
		t.Setenv("PATH", pathDir)

		_, err := (&DefaultHandler{}).Lookup("from-hub")

		g.Expect(err).To(MatchError(ErrNotFound))
	})

	t.Run("When the plugin is not installed, it should not be found", func(t *testing.T) {
		g := NewWithT(t)
		t.Setenv("PATH", t.TempDir())

		_, err := (&DefaultHandler{searchDirs: []string{t.TempDir()}}).Lookup("from-hub")

		g.Expect(err).To(MatchError(ErrNotFound))
	})

	t.Run("When the name would escape the search directories, it should fail resolution with an invalid-name error", func(t *testing.T) {
		g := NewWithT(t)
		base := t.TempDir()
		selfDir := filepath.Join(base, "bin")
		g.Expect(os.Mkdir(selfDir, 0o755)).To(Succeed())
		// "hcp-../evil" would resolve to <base>/evil without name validation.
		g.Expect(os.Mkdir(filepath.Join(selfDir, "hcp-.."), 0o755)).To(Succeed())
		writeExecutable(t, base, "evil")
		t.Setenv("PATH", t.TempDir())

		for _, name := range []string{"../evil", "/evil", "-evil", ""} {
			_, err := (&DefaultHandler{searchDirs: []string{selfDir}}).Lookup(name)
			g.Expect(err).To(HaveOccurred(), "name %q", name)
			g.Expect(err).ToNot(MatchError(ErrNotFound), "name %q", name)
			g.Expect(err.Error()).To(ContainSubstring("invalid plugin name"), "name %q", name)
		}
	})
}

func TestNewDefaultHandler(t *testing.T) {
	t.Run("When created, it should search the directory of the running executable", func(t *testing.T) {
		g := NewWithT(t)
		self, err := os.Executable()
		g.Expect(err).ToNot(HaveOccurred())
		self, err = filepath.EvalSymlinks(self)
		g.Expect(err).ToNot(HaveOccurred())

		g.Expect(NewDefaultHandler().searchDirs).To(Equal([]string{filepath.Dir(self)}))
	})
}
