package netstack

import (
	"net/netip"
	"time"

	singtun "github.com/sagernet/sing-tun"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"proxy-auto-tun/platform"
	"proxy-auto-tun/proxy"
)

// IP 协议号。gVisor 栈用它们区分 TCP / UDP 流程。
const (
	protoTCP uint8 = 6
	protoUDP uint8 = 17
)

// directDialTimeout 直连局域网目标时的建连超时。
// 这类目标就在本网段，正常是毫秒级，超时说明它根本没开机。
const directDialTimeout = 5 * time.Second

// DirectPolicy 判断某个目标是否必须直连（局域网、回环、链路本地）。
//
// 用接口而不是具体类型，既避免 tunmgr 依赖 netcfg，也方便单测注入。
type DirectPolicy interface {
	Contains(addr netip.Addr) bool
}

// Handler 实现 sing-tun 的 tun.Handler 接口。
//
// 这是整个数据面的唯一入口：协议栈把"一条 TCP 连接"或"一组 UDP 语义"
// 交给我们，我们负责换成对代理的拨号，并把两个方向的数据对接起来。
type Handler struct {
	dialer proxy.Dialer
	log    *platform.Logger

	// dnsOverride 代理侧解析器（--dns），用于非本地/非国内域名，防污染。
	dnsOverride netip.AddrPort
	// localDNS 局域网 DNS（通常是路由器），用于本地域名与国内域名直连解析。
	localDNS netip.AddrPort

	direct        DirectPolicy
	fakeIP        *FakeIP
	directIfIndex uint32
	directSource  netip.Addr

	udpOK  bool
	udpTTL time.Duration
	// dnsSem 限制并发 DNS 查询数，避免被劫持的客户端刷爆协程。
	dnsSem chan struct{}
}

// NewHandler 创建数据面处理器。
//
// dnsOverride 是代理侧解析器（--dns）；localDNS 是网卡扫描得到的局域网 DNS。
// 两者同时参与“双查询竞速”：本地/国内优先本地，海外域名优先代理侧。
func NewHandler(dialer proxy.Dialer, dnsOverride, localDNS netip.AddrPort, log *platform.Logger, direct DirectPolicy) *Handler {
	if !dnsOverride.IsValid() && !localDNS.IsValid() {
		dnsOverride = netip.MustParseAddrPort("1.1.1.1:53")
	}
	return &Handler{
		dialer:      dialer,
		log:         log,
		dnsOverride: dnsOverride,
		localDNS:    localDNS,
		direct:      direct,
		udpOK:       dialer.SupportsUDP(),
		udpTTL:      5 * time.Minute,
		dnsSem:      make(chan struct{}, 64),
	}
}

// SetFakeIP 开启 fake-IP 域名保留；nil 表示使用真实 IP + DNS 竞速。
func (h *Handler) SetFakeIP(f *FakeIP) { h.fakeIP = f }

// SetDirectDNS 指定本地 DNS 查询必须绕开 TUN 的物理接口与源地址。
func (h *Handler) SetDirectDNS(ifIndex uint32, source netip.Addr) {
	h.directIfIndex = ifIndex
	h.directSource = source
}

// isDirect 命中局域网/回环/链路本地等必须直连的目标。
func (h *Handler) isDirect(addr netip.Addr) bool {
	return h.direct != nil && h.direct.Contains(addr)
}

// isDNS 53 端口视为 DNS；由 resolveDNS 做本地/代理双查询竞速。
func (h *Handler) isDNS(port uint16) bool { return port == 53 }

// JudgeFlow 是"准入判断"，在协议栈真正建连之前调用。
//
// 返回 ActionAccept 表示交由我们代理；ActionReject 会让协议栈回一个
// 明确的拒绝包，客户端可以立刻失败并回退（比静默丢包体验好得多）。
func (h *Handler) JudgeFlow(network uint8, source netip.AddrPort, destination netip.AddrPort, firstPacket []byte) singtun.FlowVerdict {
	if !destination.IsValid() || destination.Addr().IsLoopback() || destination.Addr().IsUnspecified() {
		return singtun.FlowVerdict{Action: singtun.ActionReject}
	}
	if destination.Addr().IsMulticast() {
		return singtun.FlowVerdict{Action: singtun.ActionReject}
	}
	// 有限广播（255.255.255.255）只可能是 DHCP/发现类报文，代理无从转达。
	if destination.Addr().Is4() && destination.Addr().As4() == [4]byte{255, 255, 255, 255} {
		return singtun.FlowVerdict{Action: singtun.ActionReject}
	}

	switch network {
	case protoTCP:
		return singtun.FlowVerdict{Action: singtun.ActionAccept, Destination: destination}
	case protoUDP:
		// DNS：53 端口一律放行，由 resolveDNS 做本地/代理双查询竞速。
		if h.isDNS(destination.Port()) {
			return singtun.FlowVerdict{Action: singtun.ActionAccept, UDPTimeout: h.udpTTL}
		}
		// 局域网 UDP（DHCP / SSDP / 打印机发现）绝不进代理。
		// 路由层已经把局域网排除在 TUN 之外，正常不会走到这里。
		if h.isDirect(destination.Addr()) {
			return singtun.FlowVerdict{Action: singtun.ActionReject}
		}
		// HTTP 代理没有 UDP 能力：其余 UDP 直接拒绝，
		// 让应用尽快回退到 TCP（例如 QUIC -> HTTP/2）。
		if !h.udpOK {
			return singtun.FlowVerdict{Action: singtun.ActionReject}
		}
		return singtun.FlowVerdict{Action: singtun.ActionAccept, UDPTimeout: h.udpTTL}
	default:
		return singtun.FlowVerdict{Action: singtun.ActionReject}
	}
}

// NewDNSPacket 仅在 JudgeFlow 返回 ActionHijackDNS 时被调用。
// 本实现不使用该模式（我们把 DNS 当作普通 UDP 流处理），因此留空实现。
func (h *Handler) NewDNSPacket(payload []byte, source M.Socksaddr, destination M.Socksaddr, writer N.PacketWriter) {
}
