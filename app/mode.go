package app

// DecideTrayMode 决定单 exe 启动后走托盘还是 CLI。
//
// 规则（与 main.go 的调用保持一致）：
//   - 显式 --tray / --tray=false 优先；
//   - 父进程是 explorer.exe 且没有任何参数 → 托盘（资源管理器双击）；
//   - 其余（终端里启动、带参数、计划任务）→ CLI。
//
// 刻意不再用"控制台是否存在"作为托盘条件：
// 用户要求终端启动时绝对不能出现托盘图标；即使 AttachConsole 失败，
// 也应该留在 CLI 模式（可配 --log-file），而不是偷偷变成托盘。
func DecideTrayMode(forceTray bool, trayExplicit bool, argCount int, parentExplorer bool) bool {
	if trayExplicit {
		return forceTray
	}
	return parentExplorer && argCount == 0
}
