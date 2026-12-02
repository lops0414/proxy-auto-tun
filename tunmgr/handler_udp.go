package tunmgr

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

// maxDNSQueue 限制"等待回包的 DNS 请求"队列长度，防止解析器不回应时无限增长。
const maxDNSQueue = 64

// maxDNSInflight 限制同时在途的 DNS-over-TCP 查询数（背压）。
const maxDNSInflight = 32

// NewPacketConnectionEx 处理一组 UDP 语义。
//
// 注意：协议栈给出的 conn 是按"客户端源端口"聚合的，一个 conn 里可能
// 混有多个目标地址，所以每次读写都必须带上地址。
func (h *Handler) NewPacketConnectionEx(ctx context.Context, conn N.PacketConn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	if h.udpOK {
		h.relayUDP(ctx, conn, source, onClose)
		return
	}
	h.relayDNSOnly(ctx, conn, source, onClose)
}

// relayUDP 通过 SOCKS5 UDP ASSOCIATE 中继全部 UDP 流量。
func (h *Handler) relayUDP(ctx context.Context, conn N.PacketConn, source M.Socksaddr, onClose N.CloseHandlerFunc) {
	upstream, err := h.dialer.DialUDP(ctx)
	if err != nil {
		h.log.Debugf("udp %s 关联失败: %v", source, err)
		_ = conn.Close()
		return
	}

	var (
		mu sync.Mutex
		// remote(改写后的目标) -> original(客户端原本的目标)，
		// 用于把回包的源地址还原成客户端期望的样子。
		reverse = make(map[netip.AddrPort]netip.AddrPort)
		// DNS 请求按顺序排队：多个客户端可能同时用不同的 DNS 服务器，
		// 用队列能保证"哪个请求的回包还原成哪个源地址"。
		dnsQueue []netip.AddrPort
	)

	var reader sync.WaitGroup
	// 清理顺序：先关上游/下游把两个循环都叫醒，再等读协程真的退出。
	// 不等就返回的话，读协程可能还拿着已关闭的 conn 在写，属于典型泄漏。
	defer func() {
		_ = upstream.Close()
		_ = conn.Close()
		reader.Wait()
		if onClose != nil {
			onClose(nil)
		}
	}()

	// 代理 -> 客户端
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

			mu.Lock()
			var (
				original netip.AddrPort
				ok       bool
			)
			if from.Port() == h.dnsServer.Port() && len(dnsQueue) > 0 {
				original = dnsQueue[0]
				dnsQueue = dnsQueue[1:]
				ok = true
			} else if v, found := reverse[from]; found {
				original, ok = v, true
			}
			mu.Unlock()
			if !ok {
				continue
			}

			b := buf.NewSize(n)
			_, _ = b.Write(packet[:n])
			if err := conn.WritePacket(b, M.SocksaddrFrom(original.Addr(), original.Port())); err != nil {
				b.Release()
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
		remote := original

		switch {
		case h.isDNS(original.Port()):
			// DNS 强制劫持：原始目标可能是 192.168.3.1:53（内网 DNS），
			// 在远端代理上根本不可达，统一改投到公共解析器。
			remote = h.dnsServer
			mu.Lock()
			if len(dnsQueue) >= maxDNSQueue {
				dnsQueue = dnsQueue[1:]
			}
			dnsQueue = append(dnsQueue, original)
			mu.Unlock()
		case h.isDirect(original.Addr()):
			// 局域网 UDP：路由层已把它排除在 TUN 外，正常到不了这里；
			// 真到了就丢掉，绝不能把内网包甩给代理。
			b.Release()
			h.log.Debugf("udp %s -> %s 属于局域网，已丢弃", source, original)
			continue
		default:
			mu.Lock()
			reverse[remote] = original
			mu.Unlock()
		}

		payload := b.Bytes()
		err = upstream.WriteTo(payload, remote)
		b.Release()
		if err != nil {
			h.log.Debugf("udp %s -> %s 发送失败: %v", source, remote, err)
			_ = conn.Close()
			return
		}
	}
}

// relayDNSOnly 用于 HTTP 代理（无 UDP 能力）场景：
// 仅把 DNS 查询改写成 DNS-over-TCP 经代理转发，其余 UDP 在 JudgeFlow 阶段已被拒绝。
func (h *Handler) relayDNSOnly(ctx context.Context, conn N.PacketConn, source M.Socksaddr, onClose N.CloseHandlerFunc) {
	// 每个查询一个协程，但写回同一个 conn，必须串行化。
	var (
		writeMu  sync.Mutex
		inflight sync.WaitGroup
	)
	// 并发上限：一个被劫持的客户端理论上能刷出任意多的 DNS 请求，
	// 无上限地起协程会把内存打爆，这里用信号量做背压。
	sem := make(chan struct{}, maxDNSInflight)

	// 退出时先等仍在途的查询收尾（它们有 5s 超时兜底），再关连接，
	// 避免"连接已关、协程还在写"这种既泄漏又容易 panic 的状态。
	defer func() {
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
		query := make([]byte, len(b.Bytes()))
		copy(query, b.Bytes())
		b.Release()

		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		}

		inflight.Add(1)
		go func(original M.Socksaddr, query []byte) {
			defer inflight.Done()
			defer func() { <-sem }()

			answer, err := h.dnsOverTCP(ctx, query)
			if err != nil {
				h.log.Debugf("dns %s 查询失败: %v", original, err)
				return
			}
			rb := buf.NewSize(len(answer))
			_, _ = rb.Write(answer)
			writeMu.Lock()
			err = conn.WritePacket(rb, original)
			writeMu.Unlock()
			if err != nil {
				rb.Release()
			}
		}(dest, query)
	}
}

// dnsOverTCP 把一条 UDP DNS 报文改写成 RFC 7766 的 TCP 形式发出。
func (h *Handler) dnsOverTCP(ctx context.Context, query []byte) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	conn, err := h.dialer.DialContext(reqCtx, "tcp", h.dnsServer.String())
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
