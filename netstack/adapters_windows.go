//go:build windows

package netstack

import (
	"fmt"
	"net/netip"
	"unsafe"

	"golang.org/x/sys/windows"
)

// listAdapters 用 GetAdaptersAddresses 读取网卡、单播地址、网关与 DNS。
//
// 之所以不用 net.Interfaces()：标准库拿不到"每块网卡的默认网关"，
// 而网关正是我们判断"哪块是物理出口"的关键。GetAdaptersAddresses
// 一次调用就能把 Luid、接口索引、前缀长度、网关一起带回来。
func listAdapters() ([]adapterInfo, error) {
	const flags = windows.GAA_FLAG_INCLUDE_GATEWAYS |
		windows.GAA_FLAG_SKIP_ANYCAST |
		windows.GAA_FLAG_SKIP_MULTICAST

	var size uint32
	var first *windows.IpAdapterAddresses

	// 第一次调用只为拿到所需缓冲区大小（返回 ERROR_BUFFER_OVERFLOW）。
	err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, flags, 0, nil, &size)
	if err != nil && err != windows.ERROR_BUFFER_OVERFLOW {
		return nil, fmt.Errorf("GetAdaptersAddresses(size): %w", err)
	}
	if size == 0 {
		return nil, nil
	}

	buf := make([]byte, size)
	first = (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
	err = windows.GetAdaptersAddresses(windows.AF_UNSPEC, flags, 0, first, &size)
	if err == windows.ERROR_BUFFER_OVERFLOW {
		// 两次调用之间网卡列表变了，按新长度再来一次。
		buf = make([]byte, size)
		first = (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err = windows.GetAdaptersAddresses(windows.AF_UNSPEC, flags, 0, first, &size)
	}
	if err != nil {
		return nil, fmt.Errorf("GetAdaptersAddresses: %w", err)
	}

	var out []adapterInfo
	for p := first; p != nil; p = p.Next {
		info := adapterInfo{
			Name:        windows.UTF16PtrToString(p.FriendlyName),
			Description: windows.UTF16PtrToString(p.Description),
			Index:       p.IfIndex,
			Luid:        p.Luid,
			IfType:      p.IfType,
			Up:          p.OperStatus == windows.IfOperStatusUp,
			MTU:         p.Mtu,
		}
		if info.Name == "" {
			info.Name = info.Description
		}

		for u := p.FirstUnicastAddress; u != nil; u = u.Next {
			addr, ok := sockaddrAddr(&u.Address)
			if !ok {
				continue
			}
			bits := int(u.OnLinkPrefixLength)
			if bits > addr.BitLen() {
				continue
			}
			info.Unicast = append(info.Unicast, netip.PrefixFrom(addr, bits))
		}

		for g := p.FirstGatewayAddress; g != nil; g = g.Next {
			if addr, ok := sockaddrAddr(&g.Address); ok {
				info.Gateways = append(info.Gateways, addr)
			}
		}

		for d := p.FirstDnsServerAddress; d != nil; d = d.Next {
			if addr, ok := sockaddrAddr(&d.Address); ok {
				info.DNS = append(info.DNS, addr)
			}
		}

		out = append(out, info)
	}
	return out, nil
}

func sockaddrAddr(sa *windows.SocketAddress) (netip.Addr, bool) {
	if sa == nil || sa.Sockaddr == nil {
		return netip.Addr{}, false
	}
	ip := sa.IP()
	if ip == nil {
		return netip.Addr{}, false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}
