package netstack

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"proxy-auto-tun/platform"
	"proxy-auto-tun/proxy"
)

// buildQuery 构造一条最小 DNS 查询（A 记录）。
func buildQuery(name string) []byte {
	msg := make([]byte, 12)
	binary.BigEndian.PutUint16(msg[0:2], 0x1234) // ID
	binary.BigEndian.PutUint16(msg[2:4], 0x0100) // RD
	binary.BigEndian.PutUint16(msg[4:6], 1)      // QDCOUNT
	for _, label := range strings.Split(name, ".") {
		msg = append(msg, byte(len(label)))
		msg = append(msg, label...)
	}
	msg = append(msg, 0)
	msg = append(msg, 0, 1, 0, 1) // QTYPE=A, QCLASS=IN
	return msg
}

// buildResponse 构造一条带 A/AAAA 答案的响应。
func buildResponse(query []byte, addrs []netip.Addr) []byte {
	msg := make([]byte, 12)
	copy(msg[0:2], query[0:2])                   // ID
	binary.BigEndian.PutUint16(msg[2:4], 0x8180) // QR + RD + RA
	binary.BigEndian.PutUint16(msg[4:6], 1)      // QDCOUNT
	binary.BigEndian.PutUint16(msg[6:8], uint16(len(addrs)))
	msg = append(msg, query[12:]...) // 原样带问题段

	for _, a := range addrs {
		msg = append(msg, 0xC0, 0x0C) // 指向问题段的域名
		if a.Is4() {
			msg = append(msg, 0, 1, 0, 1) // A, IN
			msg = append(msg, 0, 0, 0, 60)
			msg = append(msg, 0, 4)
			b := a.As4()
			msg = append(msg, b[:]...)
		} else {
			msg = append(msg, 0, 28, 0, 1) // AAAA, IN
			msg = append(msg, 0, 0, 0, 60)
			msg = append(msg, 0, 16)
			b := a.As16()
			msg = append(msg, b[:]...)
		}
	}
	return msg
}

func TestParseQName(t *testing.T) {
	name, ok := parseQName(buildQuery("Nas.LAN"))
	if !ok || name != "nas.lan" {
		t.Fatalf("parseQName = %q, %v; 期望 nas.lan", name, ok)
	}
	if _, ok := parseQName([]byte{1, 2, 3}); ok {
		t.Fatal("过短的报文应解析失败")
	}
}

func TestDNSNameClassification(t *testing.T) {
	local := []string{"nas", "router", "nas.lan", "printer.local", "x.home.arpa"}
	for _, n := range local {
		if !isLocalName(n) {
			t.Errorf("%q 应视为本地域名", n)
		}
	}
	domestic := []string{"www.baidu.com", "x.cn", "a.b.com.cn", "www.qq.com", "bilibili.com"}
	for _, n := range domestic {
		if !isDomesticName(n) {
			t.Errorf("%q 应视为国内域名", n)
		}
	}
	foreign := []string{"www.google.com", "github.com", "example.org"}
	for _, n := range foreign {
		if isDomesticName(n) {
			t.Errorf("%q 不应视为国内域名", n)
		}
	}
}

func TestDNSAnswerAddrs(t *testing.T) {
	query := buildQuery("example.com")
	resp := buildResponse(query, []netip.Addr{
		netip.MustParseAddr("192.168.3.10"),
		netip.MustParseAddr("8.8.8.8"),
	})
	addrs := dnsAnswerAddrs(resp)
	if len(addrs) != 2 {
		t.Fatalf("解析到 %d 个地址，期望 2: %v", len(addrs), addrs)
	}
	if !hasPrivateAnswer(resp) {
		t.Fatal("响应含 192.168.3.10，应判定为私网答案")
	}

	resp2 := buildResponse(query, []netip.Addr{netip.MustParseAddr("8.8.8.8")})
	if hasPrivateAnswer(resp2) {
		t.Fatal("纯公网答案不应判定为私网")
	}
}

func TestLocalDNSTarget(t *testing.T) {
	local := netip.MustParseAddrPort("192.168.3.1:53")
	h := &Handler{localDNS: local}
	if got := h.localDNSTarget(netip.MustParseAddrPort("8.8.8.8:53")); got != local {
		t.Fatalf("有局域网 DNS 时应优先用它，得到 %s", got)
	}

	h2 := &Handler{}
	orig := netip.MustParseAddrPort("192.168.3.1:53")
	if got := h2.localDNSTarget(orig); got != orig {
		t.Fatalf("无局域网 DNS 时应回落到原始局域网目标，得到 %s", got)
	}
	if got := h2.localDNSTarget(netip.MustParseAddrPort("8.8.8.8:53")); got.IsValid() {
		t.Fatalf("无局域网 DNS、目标又是公网时应返回空，得到 %s", got)
	}
}

// pipeDialer 把 TCP 拨号接到 net.Pipe 上，另一端冒充代理 DNS。
type pipeDialer struct {
	response func(query []byte) []byte
	hits     *int32
}

func (d pipeDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		var head [2]byte
		if _, err := io.ReadFull(server, head[:]); err != nil {
			return
		}
		n := int(binary.BigEndian.Uint16(head[:]))
		query := make([]byte, n)
		if _, err := io.ReadFull(server, query); err != nil {
			return
		}
		if d.hits != nil {
			atomic.AddInt32(d.hits, 1)
		}
		resp := d.response(query)
		out := make([]byte, 2+len(resp))
		binary.BigEndian.PutUint16(out[:2], uint16(len(resp)))
		copy(out[2:], resp)
		_, _ = server.Write(out)
	}()
	return client, nil
}
func (d pipeDialer) DialUDP(context.Context) (proxy.UDPConn, error) {
	return nil, errors.New("no udp")
}
func (d pipeDialer) SupportsUDP() bool { return false }
func (d pipeDialer) Describe() string  { return "pipe" }

// localUDPServer 冒充局域网 DNS：不同域名返回不同答案。
func localUDPServer(t *testing.T, hits *int32) (netip.AddrPort, func()) {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			query := append([]byte(nil), buf[:n]...)
			if hits != nil {
				atomic.AddInt32(hits, 1)
			}
			name, _ := parseQName(query)
			var addrs []netip.Addr
			switch name {
			case "nas.lan":
				addrs = []netip.Addr{netip.MustParseAddr("192.168.3.10")}
			case "www.baidu.com":
				addrs = []netip.Addr{netip.MustParseAddr("183.2.172.177")}
			case "www.google.com":
				addrs = []netip.Addr{netip.MustParseAddr("69.171.235.22")} // 典型污染答案
			}
			resp := buildResponse(query, addrs)
			_, _ = pc.WriteTo(resp, addr)
		}
	}()
	ua := pc.LocalAddr().(*net.UDPAddr)
	addr, _ := netip.AddrFromSlice(ua.IP.To4())
	return netip.AddrPortFrom(addr, uint16(ua.Port)), func() { _ = pc.Close() }
}

func firstA(t *testing.T, msg []byte) netip.Addr {
	t.Helper()
	addrs := dnsAnswerAddrs(msg)
	if len(addrs) == 0 {
		t.Fatalf("响应里没有地址: %x", msg)
	}
	return addrs[0]
}

// 双查询竞速：内网/国内走本地，海外取代理侧干净答案。
func TestResolveDNSRace(t *testing.T) {
	var localHits, remoteHits int32
	localAddr, stop := localUDPServer(t, &localHits)
	defer stop()

	dialer := pipeDialer{
		hits: &remoteHits,
		response: func(query []byte) []byte {
			name, _ := parseQName(query)
			var addrs []netip.Addr
			switch name {
			case "www.google.com":
				addrs = []netip.Addr{netip.MustParseAddr("142.250.72.14")}
			}
			return buildResponse(query, addrs)
		},
	}
	h := &Handler{
		dialer:      dialer,
		log:         platform.NewLogger(platform.LevelError),
		dnsOverride: netip.MustParseAddrPort("1.1.1.1:53"),
		localDNS:    localAddr,
		dnsSem:      make(chan struct{}, 8),
	}

	cases := []struct {
		name string
		want string
	}{
		{"nas.lan", "192.168.3.10"},
		{"www.baidu.com", "183.2.172.177"},
		{"www.google.com", "142.250.72.14"}, // 本地污染答案 69.x 必须被远端覆盖
	}
	for _, c := range cases {
		query := buildQuery(c.name)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		answer, err := h.resolveDNS(ctx, c.name, netip.MustParseAddrPort("192.168.3.1:53"), query)
		cancel()
		if err != nil {
			t.Fatalf("%s: resolveDNS: %v", c.name, err)
		}
		if got := firstA(t, answer); got.String() != c.want {
			t.Fatalf("%s: 选中 %s, 期望 %s", c.name, got, c.want)
		}
	}

	if atomic.LoadInt32(&localHits) == 0 {
		t.Fatal("本地 DNS 没有被查询")
	}
	if atomic.LoadInt32(&remoteHits) == 0 {
		t.Fatal("代理侧 DNS 没有被查询")
	}
}
