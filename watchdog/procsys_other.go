//go:build !windows

package watchdog

import "os/exec"

func hideWindow(cmd *exec.Cmd) {}
