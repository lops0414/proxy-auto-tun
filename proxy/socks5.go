package proxy

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
)

const (
	socks5Version = 0x05

	socks5AuthNone     = 0x00
	socks5AuthPassword = 0x02
	socks5AuthNoAccept = 0xFF

	socks5CmdConnect      = 0x01
	socks5CmdUDPAssociate = 0x03

	socks5AtypIPv4   = 0x01
	socks5AtypDomain = 0x03
	socks5AtypIPv6   = 0x04
)

// socks5Handshake 完成版本协商与用户名/密码认证。
func socks5Handshake(conn net.Conn, user, pass string) error {
	methods := []byte{socks5AuthNone}
	if user != "" {
		methods = []byte{socks5AuthNone, socks5AuthPassword}
	}

	req := append([]byte{socks5Version, byte(len(methods))}, methods...)
	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("socks5: send greeting: %w", err)
	}

	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return fmt.Errorf("socks5: read greeting: %w", err)
	}
	if reply[0] != socks5Version {
		return fmt.Errorf("socks5: unexpected version 0x%02x", reply[0])
	}

	switch reply[1] {
	case socks5AuthNone:
		return nil
	case socks5AuthPassword:
		if user == "" {
			return errors.New("socks5: server requires username/password")
		}
		if len(user) > 255 || len(pass) > 255 {
			return errors.New("socks5: credential too long")
		}
		auth := []byte{0x01, byte(len(user))}
		auth = append(auth, user...)
		auth = append(auth, byte(len(pass)))
		auth = append(auth, pass...)
		if _, err := conn.Write(auth); err != nil {
			return fmt.Errorf("socks5: send auth: %w", err)
		}
		resp := make([]byte, 2)
		if _, err := io.ReadFull(conn, resp); err != nil {
			return fmt.Errorf("socks5: read auth: %w", err)
		}
		if resp[1] != 0x00 {
			return fmt.Errorf("socks5: authentication rejected (code 0x%02x)", resp[1])
		}
		return nil
	case socks5AuthNoAccept:
		return errors.New("socks5: no acceptable authentication method")
	default:
		return fmt.Errorf("socks5: unsupported auth method 0x%02x", reply[1])
	}
}

// socks5Connect 在已认证的连接上发起 CONNECT 请求。
func socks5Connect(conn net.Conn, target, user, pass string) error {
	host, port, err := splitHostPort(target)
	if err != nil {
		return err
	}
	if err = socks5Handshake(conn, user, pass); err != nil {
		return err
	}

	req := []byte{socks5Version, socks5CmdConnect, 0x00}
	req, err = appendSocksAddr(req, host, port)
	if err != nil {
		return err
	}
	if _, err = conn.Write(req); err != nil {
		return fmt.Errorf("socks5: send connect: %w", err)
	}

	head := make([]byte, 4)
	if _, err = io.ReadFull(conn, head); err != nil {
		return fmt.Errorf("socks5: read connect reply: %w", err)
	}
	if head[0] != socks5Version {
		return fmt.Errorf("socks5: unexpected version 0x%02x", head[0])
	}
	// 先把绑定地址读干净，避免污染后续数据流。
	if _, _, err = readSocksAddr(conn, head[3]); err != nil {
		return err
	}
	if head[1] != 0x00 {
		return fmt.Errorf("socks5: connect failed: %s", socksReplyString(head[1]))
	}
	return nil
}

// socks5UDPAssociate 建立 UDP 关联，返回中继服务器地址。
func socks5UDPAssociate(conn net.Conn, user, pass string) (netip.AddrPort, error) {
	if err := socks5Handshake(conn, user, pass); err != nil {
		return netip.AddrPort{}, err
	}
	// 0.0.0.0:0 表示由服务器决定中继地址。
	req := []byte{socks5Version, socks5CmdUDPAssociate, 0x00, socks5AtypIPv4, 0, 0, 0, 0, 0, 0}
	if _, err := conn.Write(req); err != nil {
		return netip.AddrPort{}, fmt.Errorf("socks5: send udp associate: %w", err)
	}

	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return netip.AddrPort{}, fmt.Errorf("socks5: read udp associate reply: %w", err)
	}
	host, port, err := readSocksAddr(conn, head[3])
	if err != nil {
		return netip.AddrPort{}, err
	}
	if head[1] != 0x00 {
		return netip.AddrPort{}, fmt.Errorf("socks5: udp associate failed: %s", socksReplyString(head[1]))
	}

	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("socks5: bad relay address %q: %w", host, err)
	}
	return netip.AddrPortFrom(addr, port), nil
}

func splitHostPort(target string) (string, uint16, error) {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return "", 0, fmt.Errorf("proxy: bad target %q: %w", target, err)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return "", 0, fmt.Errorf("proxy: bad target port %q: %w", portStr, err)
	}
	return host, uint16(port), nil
}

func appendSocksAddr(buf []byte, host string, port uint16) ([]byte, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Is4() {
			buf = append(buf, socks5AtypIPv4)
			buf = append(buf, addr.AsSlice()...)
		} else {
			buf = append(buf, socks5AtypIPv6)
			buf = append(buf, addr.AsSlice()...)
		}
	} else {
		if len(host) > 255 {
			return nil, errors.New("proxy: hostname too long")
		}
		buf = append(buf, socks5AtypDomain, byte(len(host)))
		buf = append(buf, host...)
	}
	return binary.BigEndian.AppendUint16(buf, port), nil
}

func readSocksAddr(r io.Reader, atyp byte) (string, uint16, error) {
	var host string
	switch atyp {
	case socks5AtypIPv4:
		b := make([]byte, 4)
		if _, err := io.ReadFull(r, b); err != nil {
			return "", 0, err
		}
		host = net.IP(b).String()
	case socks5AtypIPv6:
		b := make([]byte, 16)
		if _, err := io.ReadFull(r, b); err != nil {
			return "", 0, err
		}
		host = net.IP(b).String()
	case socks5AtypDomain:
		l := make([]byte, 1)
		if _, err := io.ReadFull(r, l); err != nil {
			return "", 0, err
		}
		b := make([]byte, l[0])
		if _, err := io.ReadFull(r, b); err != nil {
			return "", 0, err
		}
		host = string(b)
	default:
		return "", 0, fmt.Errorf("socks5: unknown address type 0x%02x", atyp)
	}

	p := make([]byte, 2)
	if _, err := io.ReadFull(r, p); err != nil {
		return "", 0, err
	}
	return host, binary.BigEndian.Uint16(p), nil
}

func socksReplyString(code byte) string {
	switch code {
	case 0x00:
		return "succeeded"
	case 0x01:
		return "general SOCKS server failure"
	case 0x02:
		return "connection not allowed by ruleset"
	case 0x03:
		return "network unreachable"
	case 0x04:
		return "host unreachable"
	case 0x05:
		return "connection refused"
	case 0x06:
		return "TTL expired"
	case 0x07:
		return "command not supported"
	case 0x08:
		return "address type not supported"
	default:
		return fmt.Sprintf("unknown error 0x%02x", code)
	}
}
