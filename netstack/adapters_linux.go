//go:build linux

package netstack

import (
	"bufio"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
)

// listAdapters 在 Linux 上组合 net.Interfaces() 与 /proc/net/route：
// 前者给出地址与前缀长度，后者给出每块网卡的默认网关。
func listAdapters() ([]adapterInfo, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	gateways := linuxGateways()
	dns := linuxDNS()

	out := make([]adapterInfo, 0, len(ifaces))
	for _, ifi := range ifaces {
		info := adapterInfo{
			Name:     ifi.Name,
			Index:    uint32(ifi.Index),
			Up:       ifi.Flags&net.FlagUp != 0,
			MTU:      uint32(ifi.MTU),
			IfType:   linuxIfType(ifi),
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
		// 系统 DNS 只挂到有默认网关的那块网卡上，避免重复。
		if len(info.Gateways) > 0 {
			info.DNS = dns
		}
		out = append(out, info)
	}
	return out, nil
}

// linuxGateways 解析 /proc/net/route，取出每块网卡的默认网关。
// 网关字段是小端十六进制，例如 0101A8C0 -> 192.168.1.1。
func linuxGateways() map[string][]netip.Addr {
	out := make(map[string][]netip.Addr)

	f, err := os.Open("/proc/net/route")
	if err != nil {
		return out
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	first := true
	for sc.Scan() {
		if first {
			first = false
			continue
		}
		fields := strings.Fields(sc.Text())
		if len(fields) < 3 {
			continue
		}
		if fields[1] != "00000000" { // 只关心默认路由
			continue
		}
		gw, ok := parseHexIPv4(fields[2])
		if !ok || gw.IsUnspecified() {
			continue
		}
		out[fields[0]] = appendUniqueAddr(out[fields[0]], gw)
	}
	return out
}

func linuxDNS() []netip.Addr {
	f, err := os.Open("/etc/resolv.conf")
	if err != nil {
		return nil
	}
	defer f.Close()

	var out []netip.Addr
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "nameserver") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if addr, err := netip.ParseAddr(fields[1]); err == nil {
			out = appendUniqueAddr(out, addr)
		}
	}
	return out
}

func parseHexIPv4(s string) (netip.Addr, bool) {
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return netip.Addr{}, false
	}
	// /proc/net/route 按主机字节序（x86 为小端）存储。
	return netip.AddrFrom4([4]byte{
		byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24),
	}), true
}

func linuxIfType(ifi net.Interface) uint32 {
	switch {
	case ifi.Flags&net.FlagLoopback != 0:
		return IfTypeLoopback
	case strings.HasPrefix(ifi.Name, "tun"), strings.HasPrefix(ifi.Name, "tap"),
		strings.HasPrefix(ifi.Name, "wg"), strings.HasPrefix(ifi.Name, "utun"):
		return IfTypeTunnel
	default:
		return IfTypeEthernet
	}
}
