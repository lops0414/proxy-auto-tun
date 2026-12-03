//go:build windows

package netstack

import (
	"context"
	"net"
	"net/netip"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// dialDirectUDP 用物理接口发 UDP，绕开被 /32 劫持进 TUN 的本地 DNS。
func dialDirectUDP(ctx context.Context, target netip.AddrPort, ifIndex uint32, source netip.Addr) (net.Conn, error) {
	d := net.Dialer{Timeout: 3 * time.Second}
	if source.IsValid() && !source.IsUnspecified() {
		d.LocalAddr = &net.UDPAddr{IP: net.IP(source.AsSlice())}
	}
	if ifIndex > 0 {
		d.Control = func(network, address string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				// IP_UNICAST_IF = 31；按 Windows 文档传入接口索引。
				sockErr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, 31, int(ifIndex))
			}); err != nil {
				return err
			}
			return sockErr
		}
	}
	return d.DialContext(ctx, "udp", target.String())
}
