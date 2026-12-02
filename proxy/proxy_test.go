package proxy

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// echoServer 启动一个本地 echo 服务，供 mock 代理转发。
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()
	return ln.Addr().String()
}

// mockSocks5 启动一个最小可用的 SOCKS5 服务端。
// 它把所有 CONNECT 请求都转发到 echoAddr；UDP 关联则把收到的数据原样回送。
func mockSocks5(t *testing.T, user, pass, echoAddr string, allowUDP bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleSocks5(conn, user, pass, echoAddr, allowUDP)
		}
	}()
	return ln.Addr().String()
}

func handleSocks5(conn net.Conn, user, pass, echoAddr string, allowUDP bool) {
	defer conn.Close()

	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil {
		return
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}

	if user == "" {
		_, _ = conn.Write([]byte{5, 0})
	} else {
		_, _ = conn.Write([]byte{5, 2})
		// 认证子协商
		ver := make([]byte, 2)
		if _, err := io.ReadFull(conn, ver); err != nil {
			return
		}
		u := make([]byte, int(ver[1]))
		if _, err := io.ReadFull(conn, u); err != nil {
			return
		}
		pl := make([]byte, 1)
		if _, err := io.ReadFull(conn, pl); err != nil {
			return
		}
		p := make([]byte, int(pl[0]))
		if _, err := io.ReadFull(conn, p); err != nil {
			return
		}
		if string(u) != user || string(p) != pass {
			_, _ = conn.Write([]byte{1, 1})
			return
		}
		_, _ = conn.Write([]byte{1, 0})
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(conn, req); err != nil {
		return
	}
	if _, _, err := readSocksAddr(conn, req[3]); err != nil {
		return
	}

	switch req[1] {
	case socks5CmdConnect:
		upstream, err := net.Dial("tcp", echoAddr)
		if err != nil {
			_, _ = conn.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
			return
		}
		defer upstream.Close()
		_, _ = conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
		go func() { _, _ = io.Copy(upstream, conn) }()
		_, _ = io.Copy(conn, upstream)
	case socks5CmdUDPAssociate:
		if !allowUDP {
			_, _ = conn.Write([]byte{5, 7, 0, 1, 0, 0, 0, 0, 0, 0})
			return
		}
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			_, _ = conn.Write([]byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0})
			return
		}
		defer pc.Close()

		port := pc.LocalAddr().(*net.UDPAddr).Port
		reply := []byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}
		binary.BigEndian.PutUint16(reply[8:], uint16(port))
		if _, err := conn.Write(reply); err != nil {
			return
		}

		// 原样回送，模拟目标主机应答。
		buf := make([]byte, 65535)
		for {
			n, from, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if _, err := pc.WriteToUDP(buf[:n], from); err != nil {
				return
			}
		}
	default:
		_, _ = conn.Write([]byte{5, 7, 0, 1, 0, 0, 0, 0, 0, 0})
	}
}

// mockHTTPProxy 启动一个最小可用的 HTTP CONNECT 代理。
func mockHTTPProxy(t *testing.T, requireAuth bool, echoAddr string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				if !strings.HasPrefix(line, "CONNECT ") {
					_, _ = c.Write([]byte("HTTP/1.1 405 Method Not Allowed\r\n\r\n"))
					return
				}
				authOK := true
				for {
					h, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if h == "\r\n" {
						break
					}
					if requireAuth && strings.HasPrefix(strings.ToLower(h), "proxy-authorization:") {
						authOK = true
					}
				}
				if requireAuth && !authOK {
					_, _ = c.Write([]byte("HTTP/1.1 407 Proxy Authentication Required\r\n\r\n"))
					return
				}

				upstream, err := net.Dial("tcp", echoAddr)
				if err != nil {
					_, _ = c.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
					return
				}
				defer upstream.Close()
				if _, err := c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
					return
				}
				go func() { _, _ = io.Copy(upstream, br) }()
				_, _ = io.Copy(c, upstream)
			}(conn)
		}
	}()
	return ln.Addr().String()
}

func TestProbeDetectsSOCKS5(t *testing.T) {
	echo := echoServer(t)
	addr := mockSocks5(t, "", "", echo, true)

	host, portStr, _ := net.SplitHostPort(addr)
	p, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}

	px, err := Probe(context.Background(), addr, 3*time.Second, "", "")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if px.Protocol != ProtocolSOCKS5 {
		t.Fatalf("expect socks5, got %s", px.Protocol)
	}
	if px.Host != host || px.Port != uint16(p) {
		t.Fatalf("bad addr %s", px.Addr())
	}
}

func TestProbeDetectsHTTP(t *testing.T) {
	echo := echoServer(t)
	// SOCKS5 探测失败后应回落到 HTTP。
	addr := mockHTTPProxy(t, false, echo)

	px, err := Probe(context.Background(), addr, 3*time.Second, "", "")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if px.Protocol != ProtocolHTTP {
		t.Fatalf("expect http, got %s", px.Protocol)
	}
}

func TestSOCKS5DialAndRelay(t *testing.T) {
	echo := echoServer(t)
	addr := mockSocks5(t, "u", "p", echo, true)

	p, err := Probe(context.Background(), addr, 3*time.Second, "u", "p")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}

	conn, err := p.DialContext(context.Background(), "tcp", "example.com:443")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 4)
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("expect ping, got %q", buf)
	}
}

func TestHTTPProxyDialAndRelay(t *testing.T) {
	echo := echoServer(t)
	addr := mockHTTPProxy(t, true, echo)

	px := &Proxy{Protocol: ProtocolHTTP}
	px.Host, px.Port, _ = splitAddrForTest(t, addr)

	conn, err := px.DialContext(context.Background(), "tcp", "example.com:443")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	if _, err := conn.Write([]byte("pong")); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 4)
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != "pong" {
		t.Fatalf("expect pong, got %q", buf)
	}
}

func TestSOCKS5UDPRelay(t *testing.T) {
	echo := echoServer(t)
	addr := mockSocks5(t, "", "", echo, true)

	p, err := Probe(context.Background(), addr, 3*time.Second, "", "")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if !p.SupportsUDP() {
		t.Fatal("socks5 should support udp")
	}

	uc, err := p.DialUDP(context.Background())
	if err != nil {
		t.Fatalf("dial udp: %v", err)
	}
	defer uc.Close()

	dest := netipMustAddrPort("1.1.1.1:53")
	if err := uc.WriteTo([]byte("hello"), dest); err != nil {
		t.Fatalf("write: %v", err)
	}

	buf := make([]byte, 1500)
	_ = uc.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, from, err := uc.ReadFrom(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf[:n]) != "hello" {
		t.Fatalf("expect hello, got %q", buf[:n])
	}
	if from != dest {
		t.Fatalf("expect %s, got %s", dest, from)
	}
}

func TestHTTPProxyRejectsUDP(t *testing.T) {
	echo := echoServer(t)
	addr := mockHTTPProxy(t, false, echo)
	px := &Proxy{Protocol: ProtocolHTTP}
	px.Host, px.Port, _ = splitAddrForTest(t, addr)

	if _, err := px.DialUDP(context.Background()); err == nil {
		t.Fatal("expect error for http udp")
	}
}

func TestScanSkipsDeadPorts(t *testing.T) {
	echo := echoServer(t)
	good := mockSocks5(t, "", "", echo, true)

	// 拿一个一定没人监听的端口。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	px, err := Scan(ctx, []string{dead, good}, time.Second, "", "")
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if px.Addr() != good {
		t.Fatalf("expect %s, got %s", good, px.Addr())
	}
}

func TestProbeTimeout(t *testing.T) {
	// 一个只接受连接但从不响应的端口，用来验证超时不会挂死。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var conns []net.Conn
	defer func() {
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()

	start := time.Now()
	if _, err := Probe(context.Background(), ln.Addr().String(), 500*time.Millisecond, "", ""); err == nil {
		t.Fatal("expect timeout error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("probe took too long: %s", elapsed)
	}
}

func splitAddrForTest(t *testing.T, addr string) (string, uint16, error) {
	t.Helper()
	return SplitAddr(addr)
}

func netipMustAddrPort(s string) netip.AddrPort {
	ap, err := netip.ParseAddrPort(s)
	if err != nil {
		panic(fmt.Sprintf("bad addr %s: %v", s, err))
	}
	return ap
}
