//go:build !windows && !linux && !darwin

package netstack

import (
	"net"
	"net/netip"
)

// listAdapters 其它平台只做地址枚举：拿不到网关时，
// 仍然可以按网卡自身的网段做直连排除（网段内的目标本来就 on-link）。
func listAdapters() ([]adapterInfo, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}

	out := make([]adapterInfo, 0, len(ifaces))
	for _, ifi := range ifaces {
		info := adapterInfo{
			Name:   ifi.Name,
			Index:  uint32(ifi.Index),
			Up:     ifi.Flags&net.FlagUp != 0,
			MTU:    ifi.MTU,
			IfType: IfTypeEthernet,
		}
		if ifi.Flags&net.FlagLoopback != 0 {
			info.IfType = IfTypeLoopback
		}
		addrs, err := ifi.Addrs()
		if err == nil {
			for _, a := range addrs {
				ipnet, ok := a.(*net.IPNet)
				if !ok {
					continue
				}
				addr, ok := netip.AddrFromSlice(ipnet.IP)
				if !ok {
					continue
				}
				ones, _ := ipnet.Mask.Size()
				info.Unicast = append(info.Unicast, netip.PrefixFrom(addr.Unmap(), ones))
			}
		}
		out = append(out, info)
	}
	return out, nil
}
