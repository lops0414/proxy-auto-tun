//go:build !windows

package ui

// systemIconSize 非 Windows 平台使用 32x32（macOS 菜单栏与 Linux 托盘都能接受）。
func systemIconSize() int { return 32 }
