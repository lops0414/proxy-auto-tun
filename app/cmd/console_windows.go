//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	// GetConsoleWindow / FreeConsole / AttachConsole 都在 kernel32。
	procGetConsoleWindow = kernel32.NewProc("GetConsoleWindow")
	procFreeConsole      = kernel32.NewProc("FreeConsole")
	procAttachConsole    = kernel32.NewProc("AttachConsole")
	procShowWindow       = user32.NewProc("ShowWindow")
	procMessageBoxW      = user32.NewProc("MessageBoxW")
)

const (
	swHide = 0

	// attachParentProcess 即 ATTACH_PARENT_PROCESS = (DWORD)-1。
	attachParentProcess = 0xFFFFFFFF

	mbOK              = 0x00000000
	mbIconError       = 0x00000010
	mbIconInformation = 0x00000040
	mbSetForeground   = 0x00010000
)

// ensureConsole 让 CLI 模式拿到可用的 stdout/stderr，同时保证双击启动时
// 不会出现控制台窗口。
//
// 这是"像 wscript 一样静默"的关键：
//   - 二进制用 -H windowsgui 构建，资源管理器双击时 Windows **根本不会创建控制台**；
//   - 从终端启动时没有可继承的控制台，这里调用 AttachConsole(父进程) 挂到
//     cmd/PowerShell 的控制台上，再打开 CONOUT$ 恢复标准输出。
//
// 如果 stdout 已经被重定向到文件/管道（`pxt.exe --dry-run > log`），
// 说明调用方已经给了输出通道，直接按 CLI 处理，不再强行 attach。
func ensureConsole() bool {
	if stdoutRedirected() {
		return true
	}
	if h, _, _ := procGetConsoleWindow.Call(); h != 0 {
		// 已经是控制台子系统构建，标准句柄本来就有效。
		return true
	}
	r, _, _ := procAttachConsole.Call(uintptr(attachParentProcess))
	if r == 0 {
		return false
	}
	reopenStdio()
	return true
}

// stdoutRedirected 判断 stdout 是否指向文件/管道（而不是控制台或无效句柄）。
func stdoutRedirected() bool {
	if os.Stdout == nil {
		return false
	}
	if _, err := os.Stdout.Stat(); err != nil {
		return false
	}
	t, err := windows.GetFileType(windows.Handle(os.Stdout.Fd()))
	if err != nil {
		return false
	}
	return t == windows.FILE_TYPE_PIPE || t == windows.FILE_TYPE_DISK
}

// reopenStdio 在 AttachConsole 之后把 Go 的 os.Stdout/os.Stderr 指到 CONOUT$。
func reopenStdio() {
	if out, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0); err == nil {
		os.Stdout = out
		os.Stderr = out
	}
	if in, err := os.OpenFile("CONIN$", os.O_RDONLY, 0); err == nil {
		os.Stdin = in
	}
}

// parentIsExplorer 判断本进程是不是由资源管理器双击启动的。
//
// 带 requireAdministrator 清单的程序从终端启动时，Windows 会派生一个
// 新的高完整性进程（新控制台里只有它自己），单看控制台归属无法区分
// "双击"和"终端启动"；父进程是 explorer.exe 才是双击的可靠信号。
func parentIsExplorer() bool {
	pid := parentProcessID()
	if pid == 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)

	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return false
	}
	return strings.EqualFold(filepath.Base(windows.UTF16ToString(buf[:size])), "explorer.exe")
}

// parentProcessID 通过进程快照取父进程 PID（不需要打开目标进程）。
func parentProcessID() uint32 {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(snap)

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err := windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		if entry.ProcessID == uint32(os.Getpid()) {
			return entry.ParentProcessID
		}
	}
	return 0
}

// hideAndFreeConsole 先隐藏再释放控制台，避免双击启动时留下一个黑框。
func hideAndFreeConsole() {
	h, _, _ := procGetConsoleWindow.Call()
	if h != 0 {
		procShowWindow.Call(h, swHide)
	}
	procFreeConsole.Call()
}

// showInfo 弹一个信息框。托盘模式下 stderr 不可见，这是唯一的反馈渠道。
func showInfo(title, text string) {
	messageBox(title, text, mbOK|mbIconInformation|mbSetForeground)
}

// showError 弹一个错误框。
func showError(title, text string) {
	messageBox(title, text, mbOK|mbIconError|mbSetForeground)
}

func messageBox(title, text string, flags uint32) {
	t, err := windows.UTF16PtrFromString(title)
	if err != nil {
		return
	}
	m, err := windows.UTF16PtrFromString(text)
	if err != nil {
		return
	}
	procMessageBoxW.Call(
		0,
		uintptr(unsafe.Pointer(m)),
		uintptr(unsafe.Pointer(t)),
		uintptr(flags),
	)
}
