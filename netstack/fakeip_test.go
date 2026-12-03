package netstack

import (
	"context"
	"net/netip"
	"testing"
)

func TestFakeIPStableAndReverse(t *testing.T) {
	f := NewFakeIP(netip.MustParsePrefix("198.18.0.0/15"))
	a1, ok := f.Lookup("Example.COM.")
	if !ok {
		t.Fatal("lookup failed")
	}
	a2, ok := f.Lookup("example.com")
	if !ok || a1 != a2 {
		t.Fatalf("expected stable fake ip, got %s and %s", a1, a2)
	}
	if !f.prefix.Contains(a1) {
		t.Fatalf("fake ip %s outside prefix", a1)
	}
	if a1 == netip.MustParseAddr("198.18.0.1") {
		t.Fatal("must not allocate tun address .1")
	}
	domain, ok := f.Reverse(a1)
	if !ok || domain != "example.com" {
		t.Fatalf("reverse = %q, %v", domain, ok)
	}
}

func TestFakeIPUnique(t *testing.T) {
	f := NewFakeIP(netip.MustParsePrefix("198.18.0.0/15"))
	seen := map[netip.Addr]bool{}
	for _, d := range []string{"a.example", "b.example", "c.example"} {
		addr, ok := f.Lookup(d)
		if !ok || seen[addr] {
			t.Fatalf("duplicate/empty allocation for %s: %s", d, addr)
		}
		seen[addr] = true
	}
	if f.Len() != 3 {
		t.Fatalf("len=%d", f.Len())
	}
}

func TestFakeIPDNSResponse(t *testing.T) {
	f := NewFakeIP(netip.MustParsePrefix("198.18.0.0/15"))
	h := NewHandler(&fakeDialer{}, netip.AddrPort{}, netip.AddrPort{}, nil, nil)
	h.SetFakeIP(f)

	query := buildQuery("example.com")
	resp, err := h.resolveDNS(context.Background(), "example.com", netip.AddrPort{}, query)
	if err != nil {
		t.Fatal(err)
	}
	addrs := dnsAnswerAddrs(resp)
	if len(addrs) != 1 {
		t.Fatalf("answers=%v", addrs)
	}
	domain, ok := f.Reverse(addrs[0])
	if !ok || domain != "example.com" {
		t.Fatalf("reverse=%q ok=%v", domain, ok)
	}
}
