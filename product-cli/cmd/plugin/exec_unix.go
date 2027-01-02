//go:build !windows

package plugin

import "syscall"

// execute replaces the current process with the plugin so that signals, exit
// codes and the terminal are handled by the plugin directly.
func execute(executablePath string, args, env []string) error {
	return syscall.Exec(executablePath, append([]string{executablePath}, args...), env)
}
