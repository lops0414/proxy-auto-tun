//go:build windows

package netstack

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	afInet = 2

	tcpTableOwnerPIDListener = 3
	tcpTableOwnerPIDAll      = 5

	tcpStateListen        = 2
	errInsufficientBuffer = 122
)

var (
	modIPHelper             = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTcpTable = modIPHelper.NewProc("GetExtendedTcpTable")
)

// MIB_TCPROW_OWNER_PID（24 字节）。地址与端口按网络字节序存放，
// 因此统一用 [4]byte 表示，读取时再做一次大端解析。
type mibTCPRowOwnerPID struct {
	State      uint32
	LocalAddr  [4]byte
	LocalPort  [4]byte
	RemoteAddr [4]byte
	RemotePort [4]byte
	OwningPID  uint32
}

func tcpTable(class uint32) ([]mibTCPRowOwnerPID, error) {
	var size uint32
	code, _, _ := procGetExtendedTcpTable.Call(0, uintptr(unsafe.Pointer(&size)), 0, afInet, uintptr(class), 0)
	if code != 0 && code != errInsufficientBuffer {
		return nil, fmt.Errorf("proxyproc: GetExtendedTcpTable 探测缓冲区失败: %d", code)
	}
	if size == 0 {
		return nil, nil
	}

	for attempt := 0; attempt < 3; attempt++ {
		buf := make([]byte, size)
		code, _, _ = procGetExtendedTcpTable.Call(
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(unsafe.Pointer(&size)),
			0, afInet, uintptr(class), 0,
		)
		if code == errInsufficientBuffer {
			continue
		}
		if code != 0 {
			return nil, fmt.Errorf("proxyproc: GetExtendedTcpTable 失败: %d", code)
		}

		count := *(*uint32)(unsafe.Pointer(&buf[0]))
		const rowSize = 24
		const headerSize = 4
		if int(count)*rowSize+headerSize > len(buf) {
			return nil, fmt.Errorf("proxyproc: 连接表长度异常 (%d 行)", count)
		}
		rows := make([]mibTCPRowOwnerPID, count)
		for i := 0; i < int(count); i++ {
			offset := headerSize + i*rowSize
			rows[i] = *(*mibTCPRowOwnerPID)(unsafe.Pointer(&buf[offset]))
		}
		return rows, nil
	}
	return nil, fmt.Errorf("proxyproc: 连接表读取不稳定")
}

// portOf 解析端口字段。
//
// 实测（Windows 10/11 + go1.27）：MIB_TCPROW_OWNER_PID 里的端口是
// 网络字节序，并且落在 DWORD 的**前两个字节**上，例如 5037 存成
// 13 AD 00 00。按 raw[2:4] 解析会永远得到 0。
func portOf(raw [4]byte) uint16 { return binary.BigEndian.Uint16(raw[0:2]) }

func ipOf(raw [4]byte) netip.Addr {
	return netip.AddrFrom4(raw)
}

func pidByLocalPort(port uint16) (uint32, error) {
	rows, err := tcpTable(tcpTableOwnerPIDListener)
	if err != nil {
		return 0, err
	}
	for _, row := range rows {
		if portOf(row.LocalPort) != port {
			continue
		}
		if row.State == tcpStateListen {
			return row.OwningPID, nil
		}
	}
	// 有些客户端监听在非 LISTEN 快照里（例如刚启动），再扫一遍全表。
	all, err := tcpTable(tcpTableOwnerPIDAll)
	if err != nil {
		return 0, err
	}
	for _, row := range all {
		if portOf(row.LocalPort) == port && row.OwningPID != 0 {
			return row.OwningPID, nil
		}
	}
	return 0, fmt.Errorf("proxyproc: 端口 %d 没有对应的监听进程", port)
}

func remoteAddrs(pid uint32) ([]netip.Addr, error) {
	rows, err := tcpTable(tcpTableOwnerPIDAll)
	if err != nil {
		return nil, err
	}

	seen := make(map[netip.Addr]struct{})
	var out []netip.Addr
	for _, row := range rows {
		if row.OwningPID != pid {
			continue
		}
		addr := ipOf(row.RemoteAddr)
		if !addr.IsValid() || addr.IsUnspecified() || addr.IsLoopback() {
			continue
		}
		if portOf(row.RemotePort) == 0 {
			continue
		}
		// 远端 DNS（53 / DoT 853）不是代理服务器，绝不能因为一条
		// DNS-over-TCP 就把 1.1.1.1 之类解析器加进直连排除，
		// 否则系统 DNS 会绕开 TUN，双查询直接失效。
		if remotePort := portOf(row.RemotePort); remotePort == 53 || remotePort == 853 {
			continue
		}
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	return out, nil
}
