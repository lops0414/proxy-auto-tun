//go:build windows

package netstack

import (
	"os"
	"sort"
)

// ListeningPorts 返回本机 IPv4 监听端口（回环或 0.0.0.0），排除 pxt 自己的控制口。
// 用于只探测真实存在的服务，而不是盲扫固定端口表。
func ListeningPorts() ([]uint16, error) {
	rows, err := tcpTable(tcpTableOwnerPIDListener)
	if err != nil {
		return nil, err
	}
	self := uint32(os.Getpid())
	seen := make(map[uint16]struct{})
	for _, row := range rows {
		if row.State != tcpStateListen || row.OwningPID == self {
			continue
		}
		addr := ipOf(row.LocalAddr)
		if !addr.IsLoopback() && !addr.IsUnspecified() {
			continue
		}
		port := portOf(row.LocalPort)
		if port < 1024 || port == 53 || port == 853 {
			continue
		}
		seen[port] = struct{}{}
	}
	out := make([]uint16, 0, len(seen))
	for port := range seen {
		out = append(out, port)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}
