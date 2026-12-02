package tunmgr

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"

	singtun "github.com/sagernet/sing-tun"

	"proxy-auto-tun/netcfg"
	"proxy-auto-tun/proxy"
	"proxy-auto-tun/wlog"
)

// fakeDialer 只用于验证 JudgeFlow 的准入判定，不真正建连。
type fakeDialer struct{ udp bool }

func (f fakeDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("fake dialer")
}
func (f fakeDialer) DialUDP(context.Context) (proxy.UDPConn, error) {
	return nil, errors.New("fake dialer")
}
func (f fakeDialer) SupportsUDP() bool { return f.udp }
func (f fakeDialer) Describe() string  { return "fake" }

func newTestHandler(udp bool, direct ...string) *Handler {
	var prefixes []netip.Prefix
	for _, s := range direct {
		prefixes = append(prefixes, netip.MustParsePrefix(s))
	}
	return NewHandler(fakeDialer{udp: udp}, netip.MustParseAddrPort("1.1.1.1:53"),
		wlog.New(wlog.LevelError), netcfg.NewDirectSet(prefixes))
}

func TestJudgeFlowDNSAlwaysAccepted(t *testing.T) {
	// 即使目标是内网 DNS、即使代理没有 UDP 能力，53 端口也要放行：
	// 后续会被改投到 dnsServer，这是"强制 DNS 劫持"的前提。
	h := newTestHandler(false, "192.168.3.0/24")

	verdict := h.JudgeFlow(protoUDP, netip.MustParseAddrPort("192.168.3.52:50000"),
		netip.MustParseAddrPort("192.168.3.1:53"), nil)
	if verdict.Action != singtun.ActionAccept {
		t.Fatalf("DNS 应被放行，实际 %v", verdict.Action)
	}
	if verdict.UDPTimeout == 0 {
		t.Error("UDP 会话应带超时，否则 NAT 表项永不回收")
	}
}

func TestJudgeFlowRejectsDirectUDP(t *testing.T) {
	h := newTestHandler(true, "192.168.3.0/24")

	verdict := h.JudgeFlow(protoUDP, netip.MustParseAddrPort("192.168.3.52:50000"),
		netip.MustParseAddrPort("192.168.3.10:1900"), nil)
	if verdict.Action != singtun.ActionReject {
		t.Fatalf("局域网 UDP 必须拒绝（绝不进代理），实际 %v", verdict.Action)
	}
}

func TestJudgeFlowRejectsUDPWithoutCapability(t *testing.T) {
	h := newTestHandler(false)

	verdict := h.JudgeFlow(protoUDP, netip.MustParseAddrPort("192.168.3.52:50000"),
		netip.MustParseAddrPort("142.250.72.14:443"), nil)
	if verdict.Action != singtun.ActionReject {
		t.Fatalf("HTTP 代理下的 QUIC 应被拒绝，让应用回退 TCP，实际 %v", verdict.Action)
	}
}

func TestJudgeFlowAcceptsDirectTCP(t *testing.T) {
	h := newTestHandler(true, "192.168.3.0/24")

	// 局域网 TCP 仍然是 Accept —— 但在 NewConnectionEx 里会直连，
	// 不走代理。路由层已经把它排除在 TUN 外，这里是兜底。
	verdict := h.JudgeFlow(protoTCP, netip.MustParseAddrPort("192.168.3.52:50000"),
		netip.MustParseAddrPort("192.168.3.1:80"), nil)
	if verdict.Action != singtun.ActionAccept {
		t.Fatalf("局域网 TCP 应放行（随后直连），实际 %v", verdict.Action)
	}
}

func TestJudgeFlowRejectsMulticastAndLoopback(t *testing.T) {
	h := newTestHandler(true)

	cases := []netip.AddrPort{
		netip.MustParseAddrPort("224.0.0.251:5353"),
		netip.MustParseAddrPort("239.255.255.250:1900"),
		netip.MustParseAddrPort("127.0.0.1:80"),
		netip.MustParseAddrPort("0.0.0.0:80"),
		netip.MustParseAddrPort("255.255.255.255:67"),
		netip.MustParseAddrPort("255.255.255.255:68"),
	}
	for _, dst := range cases {
		verdict := h.JudgeFlow(protoUDP, netip.MustParseAddrPort("192.168.3.52:50000"), dst, nil)
		if verdict.Action != singtun.ActionReject {
			t.Errorf("%s 应被拒绝，实际 %v", dst, verdict.Action)
		}
	}
}
