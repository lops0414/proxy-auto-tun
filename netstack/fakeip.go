package netstack

import (
	"net/netip"
	"strings"
	"sync"
)

// FakeIP 维护“域名 ↔ 假 IP”的双向映射。
//
// 上游按域名白名单出口，TUN 原生实现不能只把真实 IP 交出去；
// 公网域名由本地 DNS 返回 FakeIP，TUN 在出站前用 Reverse 还原域名。
type FakeIP struct {
	mu       sync.RWMutex
	prefix   netip.Prefix
	next     netip.Addr
	byDomain map[string]netip.Addr
	byAddr   map[netip.Addr]string
}

// NewFakeIP 创建指定网段的 FakeIP 池。通常传 198.18.0.0/15。
func NewFakeIP(prefix netip.Prefix) *FakeIP {
	if !prefix.IsValid() || !prefix.Addr().Is4() {
		prefix = netip.MustParsePrefix("198.18.0.0/15")
	}
	prefix = prefix.Masked()
	start := prefix.Addr().Next()
	// 跳过 .0 和通常给 TUN 自己用的 .1。
	if start.IsValid() {
		start = start.Next()
	}
	return &FakeIP{
		prefix:   prefix,
		next:     start,
		byDomain: make(map[string]netip.Addr),
		byAddr:   make(map[netip.Addr]string),
	}
}

func normalizeFakeDomain(domain string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
}

// Lookup 返回域名的稳定 FakeIP；同一域名重复查询得到同一地址。
func (f *FakeIP) Lookup(domain string) (netip.Addr, bool) {
	domain = normalizeFakeDomain(domain)
	if domain == "" {
		return netip.Addr{}, false
	}

	f.mu.RLock()
	if addr, ok := f.byDomain[domain]; ok {
		f.mu.RUnlock()
		return addr, true
	}
	f.mu.RUnlock()

	f.mu.Lock()
	defer f.mu.Unlock()
	if addr, ok := f.byDomain[domain]; ok {
		return addr, true
	}
	addr := f.next
	for addr.IsValid() && f.prefix.Contains(addr) {
		if _, used := f.byAddr[addr]; !used {
			f.byDomain[domain] = addr
			f.byAddr[addr] = domain
			f.next = addr.Next()
			return addr, true
		}
		addr = addr.Next()
	}
	return netip.Addr{}, false
}

// Reverse 把 FakeIP 还原成域名。
func (f *FakeIP) Reverse(addr netip.Addr) (string, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	domain, ok := f.byAddr[addr]
	return domain, ok
}

// Len 返回已分配数量，供测试和状态展示。
func (f *FakeIP) Len() int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return len(f.byDomain)
}
