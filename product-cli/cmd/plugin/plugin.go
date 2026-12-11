// Package plugin implements git/kubectl-style plugin dispatch for the hcp CLI.
//
// When a user runs "hcp <name> [args...]" and <name> is not a built-in hcp
// command, hcp looks for an executable called "hcp-<name>" and runs it with the
// remaining arguments, so additional commands can ship as separate binaries.
//
// Executables are searched for in the directory that holds the running hcp
// binary first, so plugins shipped in the same archive as hcp take precedence,
// and then in $PATH.
package plugin

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
)

// Prefix is prepended to a subcommand name to form the plugin executable name.
const Prefix = "hcp-"

// validName restricts plugin names so that a subcommand can never be turned
// into a path (for example "../foo") or an option.
var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

// Handler finds and runs plugin executables.
type Handler interface {
	// Lookup returns the path of the executable for the plugin name and
	// whether it was found.
	Lookup(name string) (string, bool)
	// Execute runs the executable with args (which exclude the executable
	// itself) and env. On success it does not return on platforms that
	// support replacing the current process.
	Execute(executablePath string, args, env []string) error
}

// DefaultHandler looks plugins up in a set of directories and then in $PATH.
type DefaultHandler struct {
	// searchDirs are checked, in order, before $PATH.
	searchDirs []string
}

// NewDefaultHandler returns a Handler that searches the directory of the
// running hcp executable and then $PATH.
func NewDefaultHandler() *DefaultHandler {
	h := &DefaultHandler{}
	if self, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(self); err == nil {
			self = resolved
		}
		h.searchDirs = append(h.searchDirs, filepath.Dir(self))
	}
	return h
}

// Lookup implements Handler.
func (h *DefaultHandler) Lookup(name string) (string, bool) {
	if !validName.MatchString(name) {
		return "", false
	}
	executable := Prefix + name
	for _, dir := range h.searchDirs {
		// exec.LookPath on a path checks that the file is executable and,
		// on Windows, tries the PATHEXT extensions.
		if path, err := exec.LookPath(filepath.Join(dir, executable)); err == nil {
			return path, true
		}
	}
	path, err := exec.LookPath(executable)
	if err != nil {
		return "", false
	}
	return path, true
}

// Execute implements Handler.
func (h *DefaultHandler) Execute(executablePath string, args, env []string) error {
	return execute(executablePath, args, env)
}

// HandleCommand dispatches args (os.Args without the program name) to a
// plugin when the first argument is not a built-in command of root. It
// returns true if a plugin was found; in that case the returned error is the
// error from running it.
func HandleCommand(root *cobra.Command, handler Handler, args []string) (bool, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return false, nil
	}

	// help and completion are only added by cobra at Execute time.
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	if cmd, _, err := root.Find(args); err == nil && cmd != root {
		return false, nil
	}

	path, found := handler.Lookup(args[0])
	if !found {
		return false, nil
	}
	return true, handler.Execute(path, args[1:], os.Environ())
}
