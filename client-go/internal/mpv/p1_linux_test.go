//go:build linux

package mpv

import (
	"os/exec"
	"testing"
)

// P1: Linux sets Pdeathsig on mpv exec.Cmd so SIGKILL of watchparty cannot
// leave an orphaned mpv process.
func TestP1SetProcAttrsLinuxPdeathsig(t *testing.T) {
	cmd := exec.Command("true")
	setProcAttrs(cmd)
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Pdeathsig == 0 {
		t.Fatalf("Linux setProcAttrs did not set Pdeathsig: %+v", cmd.SysProcAttr)
	}
}
