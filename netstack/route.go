// Package route 负责"劫持 / 撤销"系统路由表。
//
// 设计原则：
//  1. 绝不修改、也不删除系统原有的默认路由，只新增 0.0.0.0/1 与
//     128.0.0.0/1 两条比默认路由更精确的路由。这样"撤销"就等于
//     "删除自己加的两条"，不存在恢复失败导致断网的风险。
//  2. 所有操作幂等：重复 Activate/Deactivate 都不会破坏系统状态。
package netstack

import (
	"net/netip"
	"proxy-auto-tun/platform"
)

// 劫持用的两条半区路由，合起来覆盖整个 IPv4 地址空间，
// 但优先级高于 0.0.0.0/0（前缀更长）。
var (
	PrefixIPv4Low  = netip.MustParsePrefix("0.0.0.0/1")
	PrefixIPv4High = netip.MustParsePrefix("128.0.0.0/1")
	PrefixIPv6Low  = netip.MustParsePrefix("::/1")
	PrefixIPv6High = netip.MustParsePrefix("8000::/1")
)

// RouteManager 路由劫持管理器。
type RouteManager interface {
	// Activate 添加劫持路由，使所有流量进入 TUN。
	Activate() error
	// Deactivate 删除劫持路由，流量回到系统默认路径。
	Deactivate() error
	// AddTunRoute 把指定前缀路由到 TUN（用于 DNS 劫持等）。
	AddTunRoute(prefix netip.Prefix) error
	// AddExclude 让某个目标地址（通常是代理服务器自身）始终走物理网卡，
	// 否则代理客户端的出站连接会被自己的 TUN 抓回来形成环路。
	AddExclude(addr netip.Addr) error
	// AddExcludePrefix 同 AddExclude，但以网段为单位（局域网、网关等）。
	AddExcludePrefix(prefix netip.Prefix) error
	// Close 释放资源（会先 Deactivate）。
	Close() error
	// Describe 用于日志。
	Describe() string
}

// RouteConfig 路由管理器配置。
type RouteConfig struct {
	// TunName TUN 网卡名（Windows 下即适配器别名）。
	TunName string
	// ExcludePrefixes 始终直连的网段：局域网、默认网关、代理服务器地址。
	// 这些路由比 0.0.0.0/1 更精确，因此劫持后依然走物理网卡。
	ExcludePrefixes []netip.Prefix
	// HijackIPv6 是否同时劫持 IPv6。开启后 IPv6 流量会被黑洞（TUN 无 v6 地址），
	// 从而避免 IPv6 泄漏。
	// TunRoutes 额外写入 TUN 的精确路由（如 DNS 服务器 /32）。
	TunRoutes  []netip.Prefix
	HijackIPv6 bool
	Logger     *platform.Logger
}
