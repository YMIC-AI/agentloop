//go:build !windows

package agentloop

import "os/exec"

func hideWindow(*exec.Cmd) {}
