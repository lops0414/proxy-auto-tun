//go:build windows

package app

import (
	"net"
	"strconv"
	"strings"

	"golang.org/x/sys/windows/registry"

	"proxy-auto-tun/proxy"
)

// SystemProxyFallback 只读系统代理地址，供“上游暂时未监听时预建 TUN”使用。
// 不修改任何提供商设置；端口仍来自系统代理本身，不是硬编码。
func SystemProxyFallback() (*proxy.Proxy, bool) {
	k, err := registry.OpenKey(registry.CURRENT_USER,
		`Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return nil, false
	}
	defer k.Close()

	raw, _, err := k.GetStringValue("ProxyServer")
	if err != nil || raw == "" {
		return nil, false
	}

	protocol := proxy.ProtocolSOCKS5
	addr := raw
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if i := strings.IndexByte(part, '='); i > 0 {
			scheme, val := strings.ToLower(part[:i]), part[i+1:]
			if scheme == "socks" || scheme == "socks5" {
				protocol = proxy.ProtocolSOCKS5
				addr = val
				break
			}
			if scheme == "http" || scheme == "https" {
				protocol = proxy.ProtocolHTTP
				addr = val
			}
			continue
		}
		addr = part
		break
	}

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, false
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port == 0 {
		return nil, false
	}
	return &proxy.Proxy{Protocol: protocol, Host: host, Port: uint16(port)}, true
}
