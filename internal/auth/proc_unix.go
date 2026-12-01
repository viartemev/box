//go:build unix

package auth

import (
	"os/exec"
	"syscall"
)

// ownGroup runs cmd in a process group of its own and makes the context's
// cancel kill the whole group: a token command is often a script, and killing
// only the script would leave its children (the CLI that hangs on a login
// prompt) running after box gave up on them.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
