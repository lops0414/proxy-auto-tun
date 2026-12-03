//go:build !windows

package netstack

import (
	"context"
	"net"
	"net/netip"
	"time"
)

func dialDirectUDP(ctx context.Context, target netip.AddrPort, _ uint32, source netip.Addr) (net.Conn, error) {
	d := net.Dialer{Timeout: 3 * time.Second}
	if source.IsValid() && !source.IsUnspecified() {
		d.LocalAddr = &net.UDPAddr{IP: net.IP(source.AsSlice())}
	}
	return d.DialContext(ctx, "udp", target.String())
}
