package app

import (
	"testing"
	"time"
)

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
func TestDecideCandidate(t *testing.T) {
	base := map[uint16]struct{}{57777: {}}
	now := time.Unix(0, 0)
	if _, ok := decideCandidate(57777, []uint16{57777, 58000}, base, nil, now); ok {
		t.Fatal("current port alive must not switch")
	}
	port, ok := decideCandidate(57777, []uint16{58000}, base, nil, now)
	if !ok || port != 58000 {
		t.Fatalf("got %d,%v", port, ok)
	}
	if _, ok := decideCandidate(57777, []uint16{58000}, base, map[uint16]time.Time{58000: now}, now.Add(30*time.Second)); ok {
		t.Fatal("cooldown must not probe")
	}
	if _, ok := decideCandidate(57777, []uint16{58000, 58001}, base, nil, now); ok {
		t.Fatal("multiple candidates must not switch")
	}
}
