//go:build !windows

package netstack

import "os/exec"

func hideWindow(cmd *exec.Cmd) {}
