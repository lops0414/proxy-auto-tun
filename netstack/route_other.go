//go:build !windows && !linux && !darwin

package netstack

import (
	"errors"
	"fmt"
	"net/netip"
)

// 其它平台目前只支持"探测 + 健康检查"，不做路由劫持。

var errUnsupported = errors.New("route: 当前平台暂不支持自动路由劫持")

// New 在未适配平台返回错误。
func NewRouteManager(cfg RouteConfig) (RouteManager, error) {
	return nil, fmt.Errorf("%w (%s)", errUnsupported, cfg.TunName)
}

// CleanupTunInterface 未适配平台无操作。
func CleanupTunInterface(name string) error { return nil }

var _ = netip.Addr{}
