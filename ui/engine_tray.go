package ui

import (
	"runtime"
	"time"

	"github.com/gogpu/systray"

	"proxy-auto-tun/app"
	"proxy-auto-tun/platform"
)

// RunEngineTray 是 fake-IP 引擎 supervisor 的托盘。
// 它保留与普通托盘一致的“启动代理 / 停止代理 / 状态 / 退出”，
// 但启停只控制 sing-box 数据面，supervisor 本身常驻。
func RunEngineTray(log *platform.Logger, isRunning func() bool, onStart, onStop, onQuit func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	tray := systray.New()
	menu := systray.NewMenu()
	itemStart := menu.Add("启动代理", onStart)
	itemStop := menu.Add("停止代理", onStop)
	menu.AddSeparator()
	itemStatus := menu.Add("状态：启动中", nil)
	itemStatus.SetDisabled(true)
	menu.AddSeparator()
	menu.Add("查看日志", func() {
		if err := platform.OpenLogs(); err != nil && log != nil {
			log.Warnf("打开日志失败: %v", err)
		}
	})
	menu.AddSeparator()
	menu.Add("退出", onQuit)

	tray.SetMenu(menu).SetAppName("proxy-auto-tun").Show()

	refresh := func() {
		running := isRunning()
		if running {
			itemStart.SetDisabled(true)
			itemStop.SetDisabled(false)
			itemStatus.SetLabel("状态：运行中")
			if icon, err := Icon(app.StateRunning); err == nil {
				tray.SetIcon(icon)
			} else if log != nil {
				log.Warnf("引擎托盘图标生成失败: %v", err)
			}
			tray.SetTooltip("proxy-auto-tun · fake-IP 引擎运行中")
			return
		}
		itemStart.SetDisabled(false)
		itemStop.SetDisabled(true)
		itemStatus.SetLabel("状态：已停止")
		if icon, err := Icon(app.StateStopped); err == nil {
			tray.SetIcon(icon)
		}
		tray.SetTooltip("proxy-auto-tun · fake-IP 引擎已停止")
	}
	refresh()

	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for range ticker.C {
			refresh()
		}
	}()

	_ = tray.Run()
}
