//go:build linux

package mpv

import (
	"os/exec"
	"syscall"
)

// setProcAttrs binds mpv's lifetime to the parent Go process on Linux so a
// SIGKILL/OOM/crash of watchparty cannot leave an orphaned mpv playing.
// Note: Linux Pdeathsig fires when the spawning OS thread exits (not only
// the process), so mpv.Start must stay on the main goroutine (or a locked
// OS thread that lives as long as mpv).
func setProcAttrs(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}
