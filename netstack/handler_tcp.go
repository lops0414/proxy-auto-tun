package netstack

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// NewConnectionEx 处理一条被劫持的 TCP 连接。
//
// conn 是协议栈这一侧的 net.Conn（惰性握手：只有在真正读写时才会完成
// 三次握手），destination 是客户端想访问的真实目标。
func (h *Handler) NewConnectionEx(ctx context.Context, conn net.Conn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	// TCP 53 同样做本地/代理双查询，而不是一律甩给代理。
	if h.isDNS(destination.Port) {
		go h.handleDNSOverTCP(ctx, conn, source, destination, onClose)
		return
	}

	target := destination.String()
	viaProxy := !h.isDirect(destination.Addr)
	fakeMapped := false

	// fake-IP：把假地址还原成原始域名，出站交给上游时保留域名。
	if h.fakeIP != nil {
		if domain, ok := h.fakeIP.Reverse(destination.Addr); ok {
			target = net.JoinHostPort(domain, strconv.Itoa(int(destination.Port)))
			viaProxy = true
			fakeMapped = true
		}
	}

	go func() {
		if onClose != nil {
			defer onClose(nil)
		}

		// 系统 DNS 返回真实 IP 时，用 TLS SNI / HTTP Host 保留域名。
		var first []byte
		if viaProxy && !fakeMapped {
			_ = conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			_ = conn.SetReadDeadline(time.Time{})
			if n > 0 {
				first = append([]byte(nil), buf[:n]...)
				if domain := sniffDomain(first); domain != "" {
					target = net.JoinHostPort(domain, strconv.Itoa(int(destination.Port)))
					h.log.Infof("tcp 域名保留: %s -> %s", destination.Addr, domain)
				}
			}
		}

		var (
			upstream net.Conn
			err      error
		)
		if viaProxy {
			upstream, err = h.dialer.DialContext(ctx, "tcp", target)
			if err != nil && !fakeMapped && target != destination.String() {
				// 域名拨号失败时退回真实 IP，至少保证可达性。
				target = destination.String()
				upstream, err = h.dialer.DialContext(ctx, "tcp", target)
			}
		} else {
			d := &net.Dialer{Timeout: directDialTimeout}
			upstream, err = d.DialContext(ctx, "tcp", target)
		}
		if err != nil {
			h.log.Debugf("tcp %s -> %s 失败(proxy=%v): %v", source, target, viaProxy, err)
			_ = conn.Close()
			return
		}
		if len(first) > 0 {
			if _, werr := upstream.Write(first); werr != nil {
				_ = upstream.Close()
				_ = conn.Close()
				return
			}
		}
		if viaProxy {
			h.log.Debugf("tcp %s -> %s", source, target)
		} else {
			h.log.Debugf("tcp %s -> %s（局域网直连，本地 %s）", source, target, upstream.LocalAddr())
		}

		relay(conn, upstream)
	}()
}

// handleDNSOverTCP 处理 DNS-over-TCP（RFC 7766）：逐条读取带 2 字节长度前缀的
// 查询，走与 UDP 相同的双查询竞速，再把结果按同样的长度前缀写回。
func (h *Handler) handleDNSOverTCP(ctx context.Context, conn net.Conn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	defer conn.Close()
	if onClose != nil {
		defer onClose(nil)
	}

	original := netip.AddrPortFrom(destination.Addr, destination.Port)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		var head [2]byte
		if _, err := io.ReadFull(conn, head[:]); err != nil {
			return
		}
		n := int(binary.BigEndian.Uint16(head[:]))
		if n == 0 || n > 65535 {
			return
		}
		query := make([]byte, n)
		if _, err := io.ReadFull(conn, query); err != nil {
			return
		}

		name, _ := parseQName(query)
		answer, err := h.resolveDNS(ctx, name, original, query)
		if err != nil {
			h.log.Debugf("dns-tcp %s (%s) 查询失败: %v", source, name, err)
			return
		}

		out := make([]byte, 2+len(answer))
		binary.BigEndian.PutUint16(out[:2], uint16(len(answer)))
		copy(out[2:], answer)
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := conn.Write(out); err != nil {
			return
		}
	}
}

// relay 双向转发。任一方向 EOF 时对另一侧做半关闭（不支持半关闭则整条关闭）。
func relay(a, b net.Conn) {
	defer a.Close()
	defer b.Close()

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		copyStream(b, a)
		closeWrite(b)
	}()

	go func() {
		defer wg.Done()
		copyStream(a, b)
		closeWrite(a)
	}()

	wg.Wait()
}

// copyStream 用显式缓冲拷贝，避免 io.Copy 在 *net.TCPConn 上走
// ReadFrom/splice 优化。gVisor 的 net.Conn 和真实 TCPConn 组合时，
// 那条优化路径在 Windows 上会导致数据卡住（握手成功但请求发不出去）。
func copyStream(dst io.Writer, src io.Reader) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}
