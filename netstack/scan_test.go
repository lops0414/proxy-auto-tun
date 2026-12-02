package netstack

import (
	"net/netip"
	"testing"
)

func mustPrefix(s string) netip.Prefix { return netip.MustParsePrefix(s) }

func mustAddr(s string) netip.Addr { return netip.MustParseAddr(s) }

func TestBuildSnapshotFiltersAndPrefersIPv4Gateway(t *testing.T) {
	adapters := []adapterInfo{
		{
			Name:   "WLAN",
			Index:  21,
			IfType: IfTypeWireless,
			Up:     true,
			Unicast: []netip.Prefix{
				mustPrefix("192.168.3.52/24"),
			},
			Gateways: []netip.Addr{
				mustAddr("fe80::9298:38ff:fe50:5296"), // v6 链路本地排在前面
				mustAddr("192.168.3.1"),
			},
			DNS: []netip.Addr{mustAddr("192.168.3.1")},
		},
		{
			Name:   "Rust Wintun Tunnel",
			Index:  16,
			IfType: IfTypeTunnel,
			Up:     true,
			Unicast: []netip.Prefix{
				mustPrefix("172.30.215.77/32"),
			},
		},
		{
			Name:   "pxtun0",
			Index:  99,
			IfType: IfTypeEthernet,
			Up:     true,
			Unicast: []netip.Prefix{
				mustPrefix("198.18.0.1/16"),
			},
		},
		{
			Name:   "Ethernet",
			Index:  4,
			IfType: IfTypeEthernet,
			Up:     false,
			Unicast: []netip.Prefix{
				mustPrefix("10.0.0.5/8"),
			},
		},
	}

	snap := buildSnapshot(adapters, "pxtun0")

	if len(snap.Segments) != 1 {
		t.Fatalf("应只保留 1 个活动网段，实际 %d: %v", len(snap.Segments), snap.Segments)
	}
	seg := snap.Segments[0]
	if seg.Prefix != mustPrefix("192.168.3.0/24") {
		t.Errorf("网段错误: %s", seg.Prefix)
	}
	if seg.Gateway != mustAddr("192.168.3.1") {
		t.Errorf("应优先选 IPv4 网关，实际 %s", seg.Gateway)
	}
	if !seg.Physical {
		t.Errorf("WLAN 应被标记为物理网卡")
	}
	if snap.Gateway() != mustAddr("192.168.3.1") {
		t.Errorf("主网关错误: %s", snap.Gateway())
	}
}

func TestBuildSnapshotSkipsOwnTunAndTunnels(t *testing.T) {
	adapters := []adapterInfo{
		{Name: "pxtun0", IfType: IfTypeTunnel, Up: true, Unicast: []netip.Prefix{mustPrefix("198.18.0.1/16")}},
		{Name: "utun8", IfType: IfTypeTunnel, Up: true, Unicast: []netip.Prefix{mustPrefix("172.31.215.77/24")}},
		{Name: "lo0", IfType: IfTypeLoopback, Up: true, Unicast: []netip.Prefix{mustPrefix("127.0.0.1/8")}},
	}
	if snap := buildSnapshot(adapters, "pxtun0"); len(snap.Segments) != 0 {
		t.Fatalf("不应保留任何网段，实际 %v", snap.Segments)
	}
}

func TestRouteExcludesSkipsLoopbackAndTunnels(t *testing.T) {
	adapters := []adapterInfo{
		{Name: "WLAN", Index: 21, IfType: IfTypeWireless, Up: true,
			Unicast:  []netip.Prefix{mustPrefix("192.168.3.52/24")},
			Gateways: []netip.Addr{mustAddr("192.168.3.1")}},
		{Name: "utun8", Index: 22, IfType: IfTypeTunnel, Up: true,
			Unicast: []netip.Prefix{mustPrefix("172.31.215.77/18")}},
	}
	snap := buildSnapshot(adapters, "pxtun0")

	got := snap.RouteExcludes()
	want := []netip.Prefix{mustPrefix("192.168.3.0/24"), mustPrefix("192.168.3.1/32")}
	if len(got) != len(want) {
		t.Fatalf("排除路由数量不符，got=%v want=%v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 条不符: got=%s want=%s", i, got[i], want[i])
		}
	}

	// 回环必须不出现：Windows 的 127/8 由系统专门保护。
	for _, p := range got {
		if p.Addr().IsLoopback() {
			t.Errorf("回环不应写入路由表: %s", p)
		}
	}
}

func TestDirectPrefixesAlwaysContainLoopback(t *testing.T) {
	snap := buildSnapshot(nil, "")
	direct := NewDirectSet(snap.DirectPrefixes())

	for _, s := range []string{"127.0.0.1", "127.8.8.8", "::1"} {
		if !direct.Contains(mustAddr(s)) {
			t.Errorf("%s 必须直连", s)
		}
	}
	if direct.Contains(mustAddr("8.8.8.8")) {
		t.Errorf("公网地址不应默认直连")
	}
}

func TestDirectSetContainsLAN(t *testing.T) {
	direct := NewDirectSet([]netip.Prefix{
		mustPrefix("192.168.3.0/24"),
		mustPrefix("192.168.3.1/32"),
	})

	cases := map[string]bool{
		"192.168.3.1":   true,  // 路由器
		"192.168.3.100": true,  // NAS
		"192.168.3.255": true,  // 广播
		"192.168.4.10":  false, // 别的网段，仍然走代理
		"8.8.8.8":       false,
		"169.254.1.1":   true, // 链路本地
	}
	for addr, want := range cases {
		if got := direct.Contains(mustAddr(addr)); got != want {
			t.Errorf("Contains(%s)=%v, want %v", addr, got, want)
		}
	}
}

func TestDirectSetHandleNil(t *testing.T) {
	var d *DirectSet
	if d.Contains(mustAddr("8.8.8.8")) {
		t.Error("空集合不应命中公网地址")
	}
	if !d.Contains(mustAddr("127.0.0.1")) {
		t.Error("空集合也应命中回环")
	}
	if len(d.Prefixes()) != 0 {
		t.Error("空集合前缀应为空")
	}
}
