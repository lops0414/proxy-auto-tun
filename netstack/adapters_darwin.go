//go:build darwin

package netstack

import (
	"bufio"
	"net"
	"net/netip"
	"os/exec"
	"strings"
)

// listAdapters 在 macOS 上组合 net.Interfaces() 与 `netstat -rn -f inet`：
// 前者给出地址与前缀长度，后者给出默认网关。
func listAdapters() ([]adapterInfo, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	gateways := darwinGateways()

	out := make([]adapterInfo, 0, len(ifaces))
	for _, ifi := range ifaces {
		info := adapterInfo{
			Name:     ifi.Name,
			Index:    uint32(ifi.Index),
			Up:       ifi.Flags&net.FlagUp != 0,
			MTU:      uint32(ifi.MTU),
			IfType:   darwinIfType(ifi),
			Gateways: gateways[ifi.Name],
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

func darwinGateways() map[string][]netip.Addr {
	out := make(map[string][]netip.Addr)

	cmd := exec.Command("netstat", "-rn", "-f", "inet")
	data, err := cmd.Output()
	if err != nil {
		return out
	}

	sc := bufio.NewScanner(strings.NewReader(string(data)))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		// 形如：default 192.168.3.1 UGScg en0
		if len(fields) < 4 || fields[0] != "default" {
			continue
		}
		gw, err := netip.ParseAddr(fields[1])
		if err != nil {
			continue
		}
		iface := fields[len(fields)-1]
		out[iface] = appendUniqueAddr(out[iface], gw)
	}
	return out
}

func darwinIfType(ifi net.Interface) uint32 {
	switch {
	case ifi.Flags&net.FlagLoopback != 0:
		return IfTypeLoopback
	case strings.HasPrefix(ifi.Name, "utun"), strings.HasPrefix(ifi.Name, "tun"),
		strings.HasPrefix(ifi.Name, "tap"), strings.HasPrefix(ifi.Name, "ipsec"):
		return IfTypeTunnel
	case strings.HasPrefix(ifi.Name, "en"):
		return IfTypeEthernet
	default:
		return IfTypeEthernet
	}
}
