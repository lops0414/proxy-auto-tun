// Package proxy 实现本地代理（SOCKS5 / HTTP CONNECT）的探测与拨号。
//
// 只依赖标准库，不引入任何代理框架，便于审计与裁剪。
package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"time"
)

// Protocol 代理协议类型。
type Protocol string

const (
	ProtocolSOCKS5 Protocol = "socks5"
	ProtocolHTTP   Protocol = "http"
)

var (
	// ErrUDPUnsupported HTTP 代理不支持 UDP 中继。
	ErrUDPUnsupported = errors.New("proxy: udp relay is not supported by this proxy")
	// ErrNoProxy 没有找到可用的本地代理。
	ErrNoProxy = errors.New("proxy: no usable local proxy found")
)

// UDPConn 是面向单个 SOCKS5 关联的 UDP 中继连接。
//
// 一个关联可承载多个目标地址，因此 WriteTo 必须显式携带目标。
type UDPConn interface {
	WriteTo(p []byte, dest netip.AddrPort) error
	// WriteToHost 允许以域名作为 UDP 目标（SOCKS5 ATYP=3）。
	WriteToHost(p []byte, host string, port uint16) error
	ReadFrom(p []byte) (int, netip.AddrPort, error)
	SetReadDeadline(t time.Time) error
	Close() error
}

// Dialer 是 TUN 数据面唯一依赖的抽象。
type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
	DialUDP(ctx context.Context) (UDPConn, error)
	SupportsUDP() bool
	Describe() string
}

// Proxy 一个已确认可用的本地代理。
type Proxy struct {
	Protocol Protocol
	Host     string
	Port     uint16
	Username string
	Password string
}

// Addr 返回 host:port。
func (p *Proxy) Addr() string {
	return net.JoinHostPort(p.Host, strconv.Itoa(int(p.Port)))
}

// Describe 返回用于日志的描述。
func (p *Proxy) Describe() string {
	return fmt.Sprintf("%s://%s", p.Protocol, p.Addr())
}

// SupportsUDP 仅 SOCKS5 支持 UDP ASSOCIATE。
func (p *Proxy) SupportsUDP() bool { return p.Protocol == ProtocolSOCKS5 }

func (p *Proxy) dial(ctx context.Context) (net.Conn, error) {
	d := net.Dialer{Timeout: 10 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", p.Addr())
	if err != nil {
		return nil, err
	}
	// 把 ctx 的截止时间落到 socket 上，否则对端"只连不回"时协商会永久阻塞。
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	return conn, nil
}

// DialContext 通过代理建立一条 TCP 隧道。
func (p *Proxy) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, fmt.Errorf("proxy: unsupported network %q", network)
	}

	conn, err := p.dial(ctx)
	if err != nil {
		return nil, err
	}

	switch p.Protocol {
	case ProtocolSOCKS5:
		if err = socks5Connect(conn, address, p.Username, p.Password); err != nil {
			_ = conn.Close()
			return nil, err
		}
	case ProtocolHTTP:
		tunnel, tunnelErr := httpConnect(conn, address, p.Username, p.Password)
		if tunnelErr != nil {
			// httpConnect 失败时不会接管连接，这里必须自己关掉。
			_ = conn.Close()
			return nil, tunnelErr
		}
		conn = tunnel
	default:
		_ = conn.Close()
		return nil, fmt.Errorf("proxy: unknown protocol %q", p.Protocol)
	}
	// 协商完成，恢复为无超时（后续是长连接数据流）。
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

// DialUDP 为 SOCKS5 代理建立一个 UDP ASSOCIATE 关联。
func (p *Proxy) DialUDP(ctx context.Context) (UDPConn, error) {
	if p.Protocol != ProtocolSOCKS5 {
		return nil, ErrUDPUnsupported
	}
	return socks5UDP(ctx, p)
}

var _ Dialer = (*Proxy)(nil)
