//go:build windows

// 提权相关：Windows 下创建 Wintun 适配器、修改路由表都需要管理员权限。
package main

import (
	"fmt"
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procShellExecuteW = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteW")

const swShowNormal = 1

// isElevated 判断当前进程是否已具备管理员权限。
func isElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// relaunchAsAdmin 通过 UAC 重新启动自己。
func relaunchAsAdmin() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}

	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	args, _ := windows.UTF16PtrFromString(quoteArgs(os.Args[1:]))
	dir, _ := windows.UTF16PtrFromString("")

	ret, _, callErr := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(file)),
		uintptr(unsafe.Pointer(args)),
		uintptr(unsafe.Pointer(dir)),
		swShowNormal,
	)
	if ret <= 32 {
		return fmt.Errorf("ShellExecuteW(runas) 失败: ret=%d err=%v", ret, callErr)
	}
	return nil
}

// quoteArgs 给每个参数加引号，避免路径中的空格被截断。
func quoteArgs(args []string) string {
	var b strings.Builder
	for _, a := range args {
		b.WriteByte('"')
		b.WriteString(strings.ReplaceAll(a, `"`, `\"`))
		b.WriteString(`" `)
	}
	return b.String()
}
