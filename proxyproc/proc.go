// Package proxyproc 用于定位本地代理客户端进程，并取它的出站连接目标。
//
// 为什么需要它：TUN 模式把"所有流量"都抓进虚拟网卡，代理客户端自己的
// 出站连接（连接远端机场服务器）也会被抓进去，于是形成
// 客户端 -> TUN -> 客户端 -> TUN ... 的死循环。
// 解决办法是把代理进程正在连接的那些远端 IP 从劫持范围内排除掉。
package proxyproc

import (
	"errors"
	"net/netip"
)

// ErrUnsupported 当前平台不支持进程连接表查询。
var ErrUnsupported = errors.New("proxyproc: 当前平台不支持进程连接表查询")

// PIDByLocalPort 找到在本地监听指定 TCP 端口的进程 PID。
func PIDByLocalPort(port uint16) (uint32, error) { return pidByLocalPort(port) }

// RemoteAddrs 返回指定进程当前所有非回环的远端 IPv4 地址。
func RemoteAddrs(pid uint32) ([]netip.Addr, error) { return remoteAddrs(pid) }
