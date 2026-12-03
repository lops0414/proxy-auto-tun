//go:build !windows

package app

import "proxy-auto-tun/proxy"

func SystemProxyFallback() (*proxy.Proxy, bool) { return nil, false }
