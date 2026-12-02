//go:build windows

package route

import (
	"testing"

	"proxy-auto-tun/netcfg"
)

// TestSystemRouteForLive 读真实转发表，验证"局域网网段通常已有系统路由"这一前提。
// 只读，不需要管理员，也不会改动任何系统状态。
func TestSystemRouteForLive(t *testing.T) {
	snap, err := netcfg.Scan("pxtun0")
	if err != nil {
		t.Skipf("扫描网卡失败: %v", err)
	}
	if len(snap.Segments) == 0 {
		t.Skip("没有活动网卡")
	}

	// tunLuid=0 表示"不排除任何 TUN"，纯粹读表。
	m := &windowsManager{}
	found := 0
	for _, seg := range snap.Segments {
		if !seg.Physical {
			continue
		}
		row, ok := m.systemRouteFor(seg.Prefix)
		if !ok {
			t.Logf("本地网段 %s 暂无现成路由，Activate 时会补一条", seg.Prefix)
			continue
		}
		found++
		t.Logf("本地网段 %s 已有系统路由: luid=%d if=%d nextHop=%s metric=%d",
			seg.Prefix, row.InterfaceLuid, row.InterfaceIndex, row.NextHop.toAddr(), row.Metric)
	}
	if found == 0 {
		t.Log("未找到任何现成的局域网路由（可能处于离线状态）")
	}
}
