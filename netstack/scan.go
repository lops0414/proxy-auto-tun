// Package netcfg 在运行时动态发现本机的活动网卡、局域网网段与默认网关。
//
// 这里不存在任何形如 192.168.1.0 的硬编码：网段、掩码、网关、DNS 全部
// 来自运行时读取的系统网络配置。硬编码只有协议规定的特殊地址
// （回环 127.0.0.0/8、链路本地 169.254.0.0/16 等），它们与具体网络环境无关。
//
// 扫描结果有两个用途：
//  1. 交给 route 包，把局域网网段排除在 TUN 劫持之外（路由层）；
//  2. 交给 tunmgr，作为"绝不进代理"的直连策略（策略层兜底）。
package netstack

import (
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
)

// Windows 的 IF_TYPE_* 取值，Linux/macOS 复用同一套编号（只为描述一致）。
const (
	IfTypeEthernet = 6
	IfTypePpp      = 23
	IfTypeLoopback = 24
	IfTypeWireless = 71
	IfTypeTunnel   = 131
)

// 特殊地址：与具体环境无关，永远直连。
var (
	prefixLoopback4  = netip.MustParsePrefix("127.0.0.0/8")
	prefixLoopback6  = netip.MustParsePrefix("::1/128")
	prefixLinkLocal4 = netip.MustParsePrefix("169.254.0.0/16")
	prefixLinkLocal6 = netip.MustParsePrefix("fe80::/10")
)

// adapterInfo 各平台采集到的原始网卡信息，Scan 负责归一化成 Segment。
type adapterInfo struct {
	Name        string
	Description string
	Index       uint32
	Luid        uint64
	IfType      uint32
	Up          bool
	MTU         uint32
	Unicast     []netip.Prefix
	Gateways    []netip.Addr
	DNS         []netip.Addr
}

// Segment 一个"直连"的局域网网段。
type Segment struct {
	Prefix    netip.Prefix
	Gateway   netip.Addr
	Interface string
	Index     uint32
	IfType    uint32
	Physical  bool
}

func (s Segment) String() string {
	gw := "无网关"
	if s.Gateway.IsValid() {
		gw = s.Gateway.String()
	}
	kind := "虚拟"
	if s.Physical {
		kind = "物理"
	}
	return fmt.Sprintf("%s %s (%s, if=%d)", kind, s.Prefix, gw, s.Index)
}

// Snapshot 一次网卡扫描的完整结果。
type Snapshot struct {
	Segments []Segment
	Gateways []netip.Addr
	DNS      []netip.Addr
	// Primary 承载默认路由的那块网卡（按"访问 1.1.1.1 时系统选中的源地址"判定）。
	Primary *Segment
	// Skipped 被跳过的网卡及原因，仅用于日志排查。
	Skipped []string
}

// Scan 扫描当前活动网卡。tunName 是本程序将要创建的 TUN 名，
// 用于把历史残留的同名网卡排除掉。
func Scan(tunName string) (*Snapshot, error) {
	adapters, err := listAdapters()
	if err != nil {
		return nil, err
	}
	snap := buildSnapshot(adapters, tunName)

	// 用"默认路由的源地址"反查主网段：不依赖任何平台专有 API。
	if ip, ok := defaultLocalIPv4(); ok {
		for i := range snap.Segments {
			if snap.Segments[i].Prefix.Contains(ip) {
				snap.Primary = &snap.Segments[i]
				break
			}
		}
	}
	return snap, nil
}

// buildSnapshot 把平台采集结果归一化。抽出来是为了能用假数据做单测。
func buildSnapshot(adapters []adapterInfo, tunName string) *Snapshot {
	snap := &Snapshot{}
	seen := make(map[netip.Prefix]struct{})

	for _, a := range adapters {
		reason := ""
		switch {
		case !a.Up:
			reason = "未启用"
		case a.IfType == IfTypeTunnel:
			reason = "隧道/VPN 网卡"
		case a.IfType == IfTypeLoopback:
			reason = "回环网卡"
		case tunName != "" && strings.EqualFold(a.Name, tunName):
			reason = "本程序的 TUN"
		case strings.HasPrefix(strings.ToLower(a.Name), "pxtun"):
			reason = "本程序的 TUN"
		case !hasIPv4(a.Unicast):
			reason = "无 IPv4 地址"
		}
		if reason != "" {
			snap.Skipped = append(snap.Skipped, fmt.Sprintf("%s: %s", a.Name, reason))
			continue
		}

		physical := a.IfType == IfTypeEthernet || a.IfType == IfTypeWireless ||
			a.IfType == IfTypePpp || len(a.Gateways) > 0

		// 网关优先取 IPv4：v6 链路本地网关无法用于 v4 排除路由，
		// 而日志里"当前局域网网关"对用户来说必须是 192.168.x.1 这种形式。
		var gw netip.Addr
		for _, g := range a.Gateways {
			if g.Is4() {
				gw = g
				break
			}
		}
		if !gw.IsValid() && len(a.Gateways) > 0 {
			gw = a.Gateways[0]
		}

		for _, p := range a.Unicast {
			if !p.Addr().Is4() || p.Addr().IsLoopback() || p.Addr().IsUnspecified() {
				continue
			}
			p = p.Masked()
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			snap.Segments = append(snap.Segments, Segment{
				Prefix:    p,
				Gateway:   gw,
				Interface: a.Name,
				Index:     a.Index,
				IfType:    a.IfType,
				Physical:  physical,
			})
		}
		snap.Gateways = appendUniqueAddr(snap.Gateways, a.Gateways...)
		snap.DNS = appendUniqueAddr(snap.DNS, a.DNS...)
	}

	sort.Slice(snap.Segments, func(i, j int) bool {
		if snap.Segments[i].Physical != snap.Segments[j].Physical {
			return snap.Segments[i].Physical
		}
		return snap.Segments[i].Prefix.String() < snap.Segments[j].Prefix.String()
	})

	// 主网段先按"有网关"挑选，Scan 拿到默认路由的源地址后会再校正一次。
	for i := range snap.Segments {
		if snap.Segments[i].Gateway.IsValid() {
			snap.Primary = &snap.Segments[i]
			break
		}
	}
	if snap.Primary == nil && len(snap.Segments) > 0 {
		snap.Primary = &snap.Segments[0]
	}
	return snap
}

// Gateway 返回主网关，没有则返回无效地址。
func (s *Snapshot) Gateway() netip.Addr {
	if s == nil || s.Primary == nil {
		return netip.Addr{}
	}
	return s.Primary.Gateway
}

// LocalPrefixes 返回需要排除的局域网网段（不含特殊地址）。
func (s *Snapshot) LocalPrefixes() []netip.Prefix {
	if s == nil {
		return nil
	}
	out := make([]netip.Prefix, 0, len(s.Segments))
	for _, seg := range s.Segments {
		out = appendUniquePrefix(out, seg.Prefix)
	}
	return out
}

// RouteExcludes 返回要写入路由表的排除前缀。
//
// 只处理 IPv4 与物理网段，原因有二：
//  1. 回环 127.0.0.0/8 由系统专门保护，往上插路由会破坏本地回环，
//     而它本来也不会被 0.0.0.0/1 抢走（/8 比 /1 精确）；
//  2. 隧道/VPN 网卡（Wintun、utun、WireGuard…）的网段路由由它们自己
//     维护，我们插手只会把 VPN 流量带偏。
func (s *Snapshot) RouteExcludes() []netip.Prefix {
	if s == nil {
		return nil
	}
	var out []netip.Prefix
	for _, seg := range s.Segments {
		p := seg.Prefix
		if !p.Addr().Is4() || p.Addr().IsLoopback() || !seg.Physical {
			continue
		}
		out = appendUniquePrefix(out, p)
	}
	for _, gw := range s.Gateways {
		if gw.Is4() && !gw.IsLinkLocalUnicast() {
			out = appendUniquePrefix(out, netip.PrefixFrom(gw, gw.BitLen()))
		}
	}
	return out
}

// DirectPrefixes 返回"永不进代理"的完整集合，供策略层使用。
func (s *Snapshot) DirectPrefixes() []netip.Prefix {
	out := []netip.Prefix{prefixLoopback4, prefixLoopback6, prefixLinkLocal4, prefixLinkLocal6}
	if s == nil {
		return out
	}
	out = append(out, s.LocalPrefixes()...)
	for _, gw := range s.Gateways {
		out = appendUniquePrefix(out, netip.PrefixFrom(gw, gw.BitLen()))
	}
	return out
}

// DirectSet 前缀集合，用于 O(n) 判断某个目标是否必须直连。
type DirectSet struct {
	prefixes []netip.Prefix
}

// NewDirectSet 创建直连集合。
func NewDirectSet(prefixes []netip.Prefix) *DirectSet {
	unique := make([]netip.Prefix, 0, len(prefixes))
	for _, p := range prefixes {
		if !p.IsValid() {
			continue
		}
		unique = appendUniquePrefix(unique, p.Masked())
	}
	return &DirectSet{prefixes: unique}
}

// Prefixes 返回集合内容（副本）。
func (d *DirectSet) Prefixes() []netip.Prefix {
	if d == nil {
		return nil
	}
	return append([]netip.Prefix(nil), d.prefixes...)
}

// Contains 判断目标地址是否必须直连。
//
// 回环、链路本地、组播一律直连：这些地址不可能在远端代理上可达，
// 交给代理只会换来一次必然失败的超时。
func (d *DirectSet) Contains(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	if d == nil {
		return false
	}
	for _, p := range d.prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// defaultLocalIPv4 通过"UDP 连接"拿到默认路由的源地址。
// UDP 的 connect 只查路由表、不发包，因此没有副作用。
func defaultLocalIPv4() (netip.Addr, bool) {
	c, err := net.Dial("udp4", "1.1.1.1:53")
	if err != nil {
		return netip.Addr{}, false
	}
	defer c.Close()

	ua, ok := c.LocalAddr().(*net.UDPAddr)
	if !ok || ua.IP == nil {
		return netip.Addr{}, false
	}
	addr, ok := netip.AddrFromSlice(ua.IP.To4())
	if !ok {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func hasIPv4(prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Addr().Is4() {
			return true
		}
	}
	return false
}

func appendUniqueAddr(dst []netip.Addr, addrs ...netip.Addr) []netip.Addr {
	for _, a := range addrs {
		if !a.IsValid() {
			continue
		}
		a = a.Unmap()
		dup := false
		for _, b := range dst {
			if b == a {
				dup = true
				break
			}
		}
		if !dup {
			dst = append(dst, a)
		}
	}
	return dst
}

func appendUniquePrefix(dst []netip.Prefix, add netip.Prefix) []netip.Prefix {
	if !add.IsValid() {
		return dst
	}
	add = add.Masked()
	for _, p := range dst {
		if p == add {
			return dst
		}
	}
	return append(dst, add)
}
