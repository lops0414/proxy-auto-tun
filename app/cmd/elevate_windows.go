//go:build windows

// 权限检查。
//
// 提权本身由 exe 内嵌的 requireAdministrator 清单在进程启动前完成
// （资源管理器的 UAC 盾牌覆盖层也来自同一份清单）。这里只做运行期兜底：
// 如果二进制丢了清单却以中等权限跑起来，必须在碰 TUN 之前就失败。
package main

import "golang.org/x/sys/windows"

func isElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}
