//go:build windows

package netstack

import (
	"testing"
	"unsafe"
)

// 这些结构体是通过 syscall 直接传给 iphlpapi.dll 的，字段偏移必须与
// C 语言里的定义严格一致。这里用尺寸断言把这类错误挡在编译期之后。
func TestStructLayoutMatchesWindowsABI(t *testing.T) {
	if got := unsafe.Sizeof(rawSockaddrInet{}); got != 28 {
		t.Fatalf("SOCKADDR_INET size = %d, want 28", got)
	}
	if got := unsafe.Sizeof(ipAddressPrefix{}); got != 32 {
		t.Fatalf("IP_ADDRESS_PREFIX size = %d, want 32", got)
	}
	if got := unsafe.Sizeof(mibIPforwardRow2{}); got != 104 {
		t.Fatalf("MIB_IPFORWARD_ROW2 size = %d, want 104", got)
	}

	var row mibIPforwardRow2
	base := uintptr(unsafe.Pointer(&row))
	if off := uintptr(unsafe.Pointer(&row.DestinationPrefix)) - base; off != 12 {
		t.Fatalf("DestinationPrefix offset = %d, want 12", off)
	}
	if off := uintptr(unsafe.Pointer(&row.NextHop)) - base; off != 44 {
		t.Fatalf("NextHop offset = %d, want 44", off)
	}
	if off := uintptr(unsafe.Pointer(&row.Metric)) - base; off != 84 {
		t.Fatalf("Metric offset = %d, want 84", off)
	}
}

func TestSockaddrRoundTrip(t *testing.T) {
	for _, s := range []string{"0.0.0.0", "1.1.1.1", "192.168.1.1", "::1", "2001:db8::1"} {
		addr := routeAddr(t, s)
		sa := sockaddrFromAddr(addr)
		if got := sa.toAddr(); got != addr {
			t.Fatalf("round trip %s -> %s", addr, got)
		}
	}
}

func TestPrefixFromNetip(t *testing.T) {
	p := routePrefix(t, "0.0.0.0/1")
	got := prefixFromNetip(p)
	if got.PrefixLength != 1 {
		t.Fatalf("prefix length = %d, want 1", got.PrefixLength)
	}
	if got.Sockaddr.toAddr().String() != "0.0.0.0" {
		t.Fatalf("prefix addr = %s", got.Sockaddr.toAddr())
	}
}
