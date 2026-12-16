//go:build unix

package gitcli

import (
	"os"
	"os/exec"
	"syscall"
)

// ownGroup makes c start as the leader of a process group of its own. A new
// session, rather than a new group in this one, also takes the terminal away:
// a prompt from ssh then fails, where a background group would be stopped by
// SIGTTIN and hang.
func ownGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// killGroup kills what is left of the process group pid led. An error says
// only that nothing is left.
func killGroup(pid int) {
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// endedByKill reports whether a signal ended the process: a kill also succeeds
// on one that has exited and is not yet waited for.
func endedByKill(state *os.ProcessState) bool {
	status, ok := state.Sys().(syscall.WaitStatus)
	return ok && status.Signaled()
}
