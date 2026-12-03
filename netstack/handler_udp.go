package netstack

import (
	"context"
	"encoding/binary"
	"io"
	"net/netip"
	"sync"
	"time"

	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// NewPacketConnectionEx 处理一组 UDP 语义。
//
// DNS（53 端口）不再走"改写目标 + 代理 UDP 中继"，而是交给 resolveDNS
// 做本地/代理双查询竞速；其余 UDP 才按代理能力中继或拒绝。
func (h *Handler) NewPacketConnectionEx(ctx context.Context, conn N.PacketConn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	if h.udpOK {
		h.relayUDP(ctx, conn, source, onClose)
		return
	}
	h.relayDNSOnly(ctx, conn, source, onClose)
}

// relayUDP 通过 SOCKS5 UDP ASSOCIATE 中继非 DNS 的 UDP 流量。
func (h *Handler) relayUDP(ctx context.Context, conn N.PacketConn, source M.Socksaddr, onClose N.CloseHandlerFunc) {
	upstream, err := h.dialer.DialUDP(ctx)
	if err != nil {
		h.log.Debugf("udp %s 关联失败: %v", source, err)
		_ = conn.Close()
		return
	}

	ctx, cancel := context.WithCancel(ctx)
	var (
		writeMu sync.Mutex
		reader  sync.WaitGroup
	)
	defer func() {
		cancel()
		_ = upstream.Close()
		_ = conn.Close()
		reader.Wait()
		if onClose != nil {
			onClose(nil)
		}
	}()

	writePacket := func(payload []byte, to netip.AddrPort) error {
		b := buf.NewSize(len(payload))
		_, _ = b.Write(payload)
		writeMu.Lock()
		err := conn.WritePacket(b, M.SocksaddrFrom(to.Addr(), to.Port()))
		writeMu.Unlock()
		if err != nil {
			b.Release()
		}
		return err
	}

	// 代理 -> 客户端（只处理非 DNS 流量；DNS 响应由 resolveDNS 直接写回）
	reader.Add(1)
	go func() {
		defer reader.Done()
		packet := make([]byte, 65535)
		for {
			_ = upstream.SetReadDeadline(time.Now().Add(2 * time.Minute))
			n, from, err := upstream.ReadFrom(packet)
			if err != nil {
				_ = conn.Close()
				return
			}
			if err := writePacket(packet[:n], netip.AddrPortFrom(from.Addr(), from.Port())); err != nil {
				_ = conn.Close()
				return
			}
		}
	}()

	// 客户端 -> 代理
	for {
		b := buf.NewPacket()
		dest, err := conn.ReadPacket(b)
		if err != nil {
			b.Release()
			_ = conn.Close()
			return
		}

		original := netip.AddrPortFrom(dest.Addr, dest.Port)
		if h.isDNS(original.Port()) {
			query := append([]byte(nil), b.Bytes()...)
			b.Release()
			h.asyncDNS(ctx, original, query, writePacket)
			continue
		}
		if h.isDirect(original.Addr()) {
			// 局域网 UDP：路由层已把它排除在 TUN 外，正常到不了这里。
			b.Release()
			h.log.Debugf("udp %s -> %s 属于局域网，已丢弃", source, original)
			continue
		}

		payload := b.Bytes()
		if h.fakeIP != nil {
			if domain, ok := h.fakeIP.Reverse(original.Addr()); ok {
				err = upstream.WriteToHost(payload, domain, original.Port())
			} else {
				err = upstream.WriteTo(payload, original)
			}
		} else {
			err = upstream.WriteTo(payload, original)
		}
		b.Release()
		if err != nil {
			h.log.Debugf("udp %s -> %s 发送失败: %v", source, original, err)
			_ = conn.Close()
			return
		}
	}
}

// relayDNSOnly 用于 HTTP 代理（无 UDP 能力）：其余 UDP 已在 JudgeFlow 阶段拒绝，
// 这里只需要处理 DNS。
func (h *Handler) relayDNSOnly(ctx context.Context, conn N.PacketConn, source M.Socksaddr, onClose N.CloseHandlerFunc) {
	ctx, cancel := context.WithCancel(ctx)
	var (
		writeMu  sync.Mutex
		inflight sync.WaitGroup
	)
	writePacket := func(payload []byte, to netip.AddrPort) error {
		b := buf.NewSize(len(payload))
		_, _ = b.Write(payload)
		writeMu.Lock()
		err := conn.WritePacket(b, M.SocksaddrFrom(to.Addr(), to.Port()))
		writeMu.Unlock()
		if err != nil {
			b.Release()
		}
		return err
	}

	defer func() {
		cancel()
		inflight.Wait()
		_ = conn.Close()
		if onClose != nil {
			onClose(nil)
		}
	}()

	for {
		b := buf.NewPacket()
		dest, err := conn.ReadPacket(b)
		if err != nil {
			b.Release()
			return
		}
		if !h.isDNS(dest.Port) {
			b.Release()
			continue
		}
		query := append([]byte(nil), b.Bytes()...)
		b.Release()

		select {
		case h.dnsSem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		inflight.Add(1)
		go func(original netip.AddrPort, q []byte) {
			defer inflight.Done()
			defer func() { <-h.dnsSem }()
			name, _ := parseQName(q)
			answer, err := h.resolveDNS(ctx, name, original, q)
			if err != nil {
				h.log.Debugf("dns %s (%s) 查询失败: %v", original, name, err)
				return
			}
			_ = writePacket(answer, original)
		}(netip.AddrPortFrom(dest.Addr, dest.Port), query)
	}
}

// asyncDNS 异步执行一次双查询并写回结果。
func (h *Handler) asyncDNS(ctx context.Context, original netip.AddrPort, query []byte, write func([]byte, netip.AddrPort) error) {
	select {
	case h.dnsSem <- struct{}{}:
	default:
		h.log.Debugf("dns %s: 并发已满，丢弃", original)
		return
	}
	go func() {
		defer func() { <-h.dnsSem }()
		name, _ := parseQName(query)
		answer, err := h.resolveDNS(ctx, name, original, query)
		if err != nil {
			h.log.Debugf("dns %s (%s) 查询失败: %v", original, name, err)
			return
		}
		_ = write(answer, original)
	}()
}

// dnsOverTCP 把一条 UDP DNS 报文改写成 RFC 7766 的 TCP 形式，
// 经代理发往 --dns（代理侧解析器）。
func (h *Handler) dnsOverTCP(ctx context.Context, query []byte) ([]byte, error) {
	if !h.dnsOverride.IsValid() {
		return nil, io.ErrUnexpectedEOF
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	conn, err := h.dialer.DialContext(reqCtx, "tcp", h.dnsOverride.String())
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	msg := make([]byte, 2+len(query))
	binary.BigEndian.PutUint16(msg[:2], uint16(len(query)))
	copy(msg[2:], query)
	if _, err := conn.Write(msg); err != nil {
		return nil, err
	}

	var length [2]byte
	if _, err := io.ReadFull(conn, length[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(length[:]))
	answer := make([]byte, n)
	if _, err := io.ReadFull(conn, answer); err != nil {
		return nil, err
	}
	return answer, nil
}
