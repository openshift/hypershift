//go:build windows

package plugin

import (
	"errors"
	"os"
	"os/exec"
)

// execute runs the plugin as a child process, since Windows cannot replace the
// current process, and exits with the plugin's exit code.
func execute(executablePath string, args, env []string) error {
	cmd := exec.Command(executablePath, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = env
	err := cmd.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		os.Exit(exitErr.ExitCode())
	}
	if err != nil {
		return err
	}
	os.Exit(0)
	return nil
}
