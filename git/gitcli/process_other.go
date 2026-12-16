//go:build !unix

package gitcli

import (
	"os"
	"os/exec"
)

func ownGroup(*exec.Cmd) {}

func killGroup(int) {}

// endedByKill reports whether a kill ended the process. A killed process
// exits non-zero here, with nothing else to tell it from one that failed.
func endedByKill(state *os.ProcessState) bool { return !state.Success() }
