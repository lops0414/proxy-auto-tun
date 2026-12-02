//go:build windows

package proxyproc

import (
	"net"
	"os"
	"testing"
)

// TestTCPTableParsing 防止"字段偏移写错导致端口恒为 0"这类静默故障。
// （最初实现就踩过：端口其实在 DWORD 的前两个字节上。）
func TestTCPTableParsing(t *testing.T) {
	rows, err := tcpTable(tcpTableOwnerPIDListener)
	if err != nil {
		t.Skipf("无法读取连接表（可能权限不足）: %v", err)
	}
	if len(rows) == 0 {
		t.Skip("没有监听项，跳过")
	}

	listeners := 0
	for _, row := range rows {
		if row.State == tcpStateListen && portOf(row.LocalPort) != 0 {
			listeners++
		}
	}
	if listeners == 0 {
		t.Fatal("所有监听项的端口都解析为 0，端口字段偏移可能已失效")
	}
}

// TestPIDByLocalPortFindsSelf 用"自己在测试里监听一个端口"来验证
// 端口 -> PID 的映射，不依赖机器上恰好运行着哪个代理。
func TestPIDByLocalPortFindsSelf(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	port := uint16(ln.Addr().(*net.TCPAddr).Port)
	pid, err := PIDByLocalPort(port)
	if err != nil {
		t.Fatalf("PIDByLocalPort(%d): %v", port, err)
	}
	if pid != uint32(os.Getpid()) {
		t.Fatalf("expect pid %d, got %d", os.Getpid(), pid)
	}
}

// TestRemoteAddrsSkipsLoopback 出站地址不能包含回环，否则会把本地流量也排除掉。
func TestRemoteAddrsSkipsLoopback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	addrs, err := RemoteAddrs(uint32(os.Getpid()))
	if err != nil {
		t.Skipf("无法读取连接表: %v", err)
	}
	for _, addr := range addrs {
		if addr.IsLoopback() {
			t.Fatalf("回环地址不应出现在排除列表里: %s", addr)
		}
	}
}
