//go:build windows

package main

import (
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// takeoverOtherInstances 结束其它 pxt.exe 实例（含旧版/旧看门狗）。
//
// 只在新实例以托盘模式启动时调用：计划任务或用户双击都可以安全地
// “重启”旧实例，不需要再弹 UAC，也不需要用户手动去托盘退出。
func takeoverOtherInstances() (int, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(snap)

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	self := uint32(os.Getpid())
	killed := 0

	for err := windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		if entry.ProcessID == self || entry.ProcessID == 0 {
			continue
		}
		name := strings.ToLower(windows.UTF16ToString(entry.ExeFile[:]))
		if name != "sing-box.exe" && (!strings.HasPrefix(name, "pxt") || !strings.HasSuffix(name, ".exe")) {
			continue
		}
		h, oerr := windows.OpenProcess(windows.PROCESS_TERMINATE, false, entry.ProcessID)
		if oerr != nil {
			continue
		}
		if terr := windows.TerminateProcess(h, 1); terr == nil {
			killed++
		}
		_ = windows.CloseHandle(h)
	}
	if killed > 0 {
		time.Sleep(2 * time.Second)
	}
	return killed, nil
}
