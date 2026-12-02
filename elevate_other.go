//go:build !windows

package main

import "os"

// 非 Windows 平台通过 sudo 自行提权，这里不做自动重启。
func isElevated() bool { return os.Geteuid() == 0 }

func relaunchAsAdmin() error { return nil }
