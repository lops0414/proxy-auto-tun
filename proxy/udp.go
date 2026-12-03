package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"
)

// socks5UDPConn 把一个 SOCKS5 UDP ASSOCIATE 关联封装成 UDPConn。
//
// 注意：RFC 1928 规定关联在控制用 TCP 连接关闭时结束，所以这里必须
// 长期持有控制连接，不能像 CONNECT 那样用完就关。
type socks5UDPConn struct {
	ctrl net.Conn
	sock *net.UDPConn
}

func socks5UDP(ctx context.Context, p *Proxy) (UDPConn, error) {
	tcpConn, err := p.dial(ctx)
	if err != nil {
		return nil, err
	}

	relay, err := socks5UDPAssociate(tcpConn, p.Username, p.Password)
	if err != nil {
		_ = tcpConn.Close()
		return nil, err
	}

	// 服务器可能返回 0.0.0.0:port，此时用代理本身的地址连接中继口。
	if relay.Addr().IsUnspecified() {
		relay, err = resolveRelayAddr(p.Host, relay.Port())
		if err != nil {
			_ = tcpConn.Close()
			return nil, err
		}
	}

	sock, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(relay))
	if err != nil {
		_ = tcpConn.Close()
		return nil, fmt.Errorf("socks5: dial udp relay %s: %w", relay, err)
	}

	// 控制连接是长连接，必须清掉协商阶段设置的截止时间。
	_ = tcpConn.SetDeadline(time.Time{})

	return &socks5UDPConn{ctrl: tcpConn, sock: sock}, nil
}

func resolveRelayAddr(host string, port uint16) (netip.AddrPort, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return netip.AddrPortFrom(addr, port), nil
	}
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return netip.AddrPort{}, fmt.Errorf("socks5: cannot resolve relay host %q", host)
	}
	addr, ok := netip.AddrFromSlice(ips[0])
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("socks5: bad relay ip %v", ips[0])
	}
	return netip.AddrPortFrom(addr.Unmap(), port), nil
}

func (c *socks5UDPConn) WriteTo(p []byte, dest netip.AddrPort) error {
	if !dest.IsValid() {
		return errors.New("socks5: invalid udp destination")
	}
	return c.WriteToHost(p, dest.Addr().String(), dest.Port())
}

// WriteToHost 用域名作为 SOCKS5 UDP 目标，保留上游白名单所需的域名。
func (c *socks5UDPConn) WriteToHost(p []byte, host string, port uint16) error {
	if host == "" || port == 0 {
		return errors.New("socks5: invalid udp destination")
	}
	header := make([]byte, 0, 22)
	header = append(header, 0x00, 0x00, 0x00) // RSV RSV FRAG
	var err error
	header, err = appendSocksAddr(header, host, port)
	if err != nil {
		return err
	}

	packet := make([]byte, 0, len(header)+len(p))
	packet = append(packet, header...)
	packet = append(packet, p...)

	_, err = c.sock.Write(packet)
	return err
}

func (c *socks5UDPConn) ReadFrom(p []byte) (int, netip.AddrPort, error) {
	buf := make([]byte, 65535)
	n, err := c.sock.Read(buf)
	if err != nil {
		return 0, netip.AddrPort{}, err
	}
	if n < 4 {
		return 0, netip.AddrPort{}, errors.New("socks5: short udp packet")
	}
	if buf[2] != 0x00 {
		return 0, netip.AddrPort{}, errors.New("socks5: fragmented udp is not supported")
	}

	var (
		addr   netip.Addr
		port   uint16
		offset int
	)
	switch buf[3] {
	case socks5AtypIPv4:
		if n < 10 {
			return 0, netip.AddrPort{}, errors.New("socks5: short udp packet")
		}
		addr = netip.AddrFrom4([4]byte(buf[4:8]))
		port = binary.BigEndian.Uint16(buf[8:10])
		offset = 10
	case socks5AtypIPv6:
		if n < 22 {
			return 0, netip.AddrPort{}, errors.New("socks5: short udp packet")
		}
		addr = netip.AddrFrom16([16]byte(buf[4:20]))
		port = binary.BigEndian.Uint16(buf[20:22])
		offset = 22
	case socks5AtypDomain:
		if n < 5 {
			return 0, netip.AddrPort{}, errors.New("socks5: short udp packet")
		}
		l := int(buf[4])
		if n < 5+l+2 {
			return 0, netip.AddrPort{}, errors.New("socks5: short udp packet")
		}
		// 域名形式无法表达为 netip.AddrPort，丢弃（服务端几乎总是回 IP）。
		return 0, netip.AddrPort{}, errors.New("socks5: domain-form udp reply is not supported")
	default:
		return 0, netip.AddrPort{}, fmt.Errorf("socks5: unknown udp address type 0x%02x", buf[3])
	}

	n = copy(p, buf[offset:n])
	return n, netip.AddrPortFrom(addr, port), nil
}

func (c *socks5UDPConn) SetReadDeadline(t time.Time) error { return c.sock.SetReadDeadline(t) }

func (c *socks5UDPConn) Close() error {
	err := c.sock.Close()
	if c.ctrl != nil {
		_ = c.ctrl.Close()
	}
	return err
}
