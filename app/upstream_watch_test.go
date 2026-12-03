package app

import "testing"

func TestUniqueNewPort(t *testing.T) {
	base := map[uint16]struct{}{57777: {}}
	port, ok := uniqueNewPort([]uint16{57777, 58000}, base)
	if !ok || port != 58000 {
		t.Fatalf("got %d,%v", port, ok)
	}
	if _, ok := uniqueNewPort([]uint16{57777}, base); ok {
		t.Fatal("no new port must not switch")
	}
	if _, ok := uniqueNewPort([]uint16{58000, 58001}, base); ok {
		t.Fatal("multiple candidates must not switch")
	}
}
