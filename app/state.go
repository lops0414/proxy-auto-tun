// Package app 把「探测代理 → 建 TUN → 改路由 → 健康检查 → 降级恢复」
// 这一整套网络生命周期收敛成一个可启停的控制器。
//
// CLI 与托盘共用同一个控制器：
//
//	CLI  : Start(ctx) → 阻塞等 ctx → Stop()
//	托盘 : Start/Stop 由菜单反复触发，状态通过 Events() 推给 UI 线程
//
// 这样两种模式不存在两套装配逻辑，也就不会出现「CLI 能跑、托盘炸了」的分叉。
package app

import (
	"time"
)

// State 网络控制层的对外状态。托盘图标与提示文字都由它驱动。
type State int

const (
	// StateStopped 未启用代理：TUN 未创建，或已按用户要求停止。
	StateStopped State = iota
	// StateStarting 正在探测代理、创建网卡、写入路由。
	StateStarting
	// StateRunning TUN 启动成功，流量正在被劫持并经代理转发。
	StateRunning
	// StateDegraded 代理失效，已撤回劫持并恢复直连（红点）。
	StateDegraded
	// StateError TUN 启动失败、权限异常或健康检查超时等中间警告（黄点）。
	StateError
)

// String 返回适合写进日志与菜单的中文名称。
func (s State) String() string {
	switch s {
	case StateStopped:
		return "已停止"
	case StateStarting:
		return "启动中"
	case StateRunning:
		return "运行中"
	case StateDegraded:
		return "已降级直连"
	case StateError:
		return "启动失败"
	default:
		return "未知"
	}
}

// Event 一次状态变更。由控制器投递，UI 线程消费。
type Event struct {
	State State
	// Detail 给用户看的一句话说明（写进菜单项与 Tooltip）。
	Detail string
	// Proxy 当前使用的代理描述（如 socks5://127.0.0.1:57777），可能为空。
	Proxy string
	// Err 触发本次状态变更的错误，正常状态为 nil。
	Err error
	// At 事件产生时间。
	At time.Time
}
