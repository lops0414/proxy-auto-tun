//go:build !windows

package proxyproc

import "net/netip"

func pidByLocalPort(port uint16) (uint32, error) { return 0, ErrUnsupported }

func remoteAddrs(pid uint32) ([]netip.Addr, error) { return nil, ErrUnsupported }
