//go:build !linux

package mpv

import "os/exec"

// setProcAttrs is a no-op outside Linux (Pdeathsig is Linux-specific).
func setProcAttrs(*exec.Cmd) {}
