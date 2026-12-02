//go:build !windows

package main

import "os"

// 非 Windows 平台用 uid 判断；真正的提权由用户自行 sudo。
func isElevated() bool { return os.Geteuid() == 0 }
