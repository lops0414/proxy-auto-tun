package tunmgr

import (
	"context"
	"io"
	"net"
	"sync"

	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// NewConnectionEx 处理一条被劫持的 TCP 连接。
//
// conn 是协议栈这一侧的 net.Conn（惰性握手：只有在真正读写时才会完成
// 三次握手），destination 是客户端想访问的真实目标。
func (h *Handler) NewConnectionEx(ctx context.Context, conn net.Conn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	target := destination.String()

	// TCP 版 DNS 同样强制改投：很多应用在 UDP 被截断（TC 位）后会
	// 立刻用 TCP 重试，若这里放行原始目标，DNS 劫持就被绕过了。
	viaProxy := true
	if h.isDNS(destination.Port) {
		target = h.dnsServer.String()
	} else if h.isDirect(destination.Addr) {
		viaProxy = false
	}

	go func() {
		if onClose != nil {
			defer onClose(nil)
		}

		var (
			upstream net.Conn
			err      error
		)
		if viaProxy {
			upstream, err = h.dialer.DialContext(ctx, "tcp", target)
		} else {
			// 局域网目标：直连，不经过代理。
			d := &net.Dialer{Timeout: directDialTimeout}
			upstream, err = d.DialContext(ctx, "tcp", target)
		}
		if err != nil {
			h.log.Debugf("tcp %s -> %s 失败(proxy=%v): %v", source, target, viaProxy, err)
			_ = conn.Close()
			return
		}
		if viaProxy {
			h.log.Debugf("tcp %s -> %s", source, target)
		} else {
			h.log.Debugf("tcp %s -> %s（局域网直连）", source, target)
		}

		relay(conn, upstream)
	}()
}

// relay 双向转发。任一方向 EOF 时对另一侧做半关闭（不支持半关闭则整条关闭）。
func relay(a, b net.Conn) {
	defer a.Close()
	defer b.Close()

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a)
		closeWrite(b)
	}()

	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		closeWrite(a)
	}()

	wg.Wait()
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}
