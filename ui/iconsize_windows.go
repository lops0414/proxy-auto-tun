//go:build windows

package ui

import "golang.org/x/sys/windows"

var (
	user32               = windows.NewLazySystemDLL("user32.dll")
	procGetSystemMetrics = user32.NewProc("GetSystemMetrics")
)

// systemIconSize 返回 Windows 通知区域使用的小图标尺寸。
//
// 进程带 PerMonitorV2 DPI 清单时，SM_CXSMICON 会随系统 DPI 返回
// 16/20/24/28/32…；我们按它生成同尺寸 PNG，CreateIconFromResourceEx
// 就不需要缩放，这是图标不糊的关键。
func systemIconSize() int {
	const smCXSmIcon = 49 // SM_CXSMICON

	r, _, _ := procGetSystemMetrics.Call(uintptr(smCXSmIcon))
	if r < 16 || r > 64 {
		return 32
	}
	return int(r)
}
