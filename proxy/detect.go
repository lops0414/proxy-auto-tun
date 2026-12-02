package proxy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

// DefaultPorts 常见本地代理客户端监听端口。
var DefaultPorts = []int{
	7890, 7891, 7892, 7897, 7899, // Clash 系
	1080, 1081, 1087, 1086, // SOCKS5 通用
	10808, 10809, // v2rayN
	8080, 8081, 8118, 8123, // HTTP
	8889, 6152, 6153, // Surge / Quantumult
	20170, 20171, 20172, // 其它
	57777, // 需求中列出的端口
}

// DefaultHost 默认只在回环地址上探测。
const DefaultHost = "127.0.0.1"

// ProbeTarget 用于协议探测的目标。用域名而非 IP，因为很多代理对
// "CONNECT 纯 IP" 有额外规则。
const ProbeTarget = "www.gstatic.com:443"

// Candidates 生成默认探测地址列表。
func Candidates(host string, ports []int) []string {
	if host == "" {
		host = DefaultHost
	}
	out := make([]string, 0, len(ports))
	for _, p := range ports {
		if p <= 0 || p > 65535 {
			continue
		}
		out = append(out, net.JoinHostPort(host, strconv.Itoa(p)))
	}
	return out
}

// SplitAddr 解析 host:port。
func SplitAddr(addr string) (string, uint16, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return "", 0, err
	}
	return host, uint16(port), nil
}

// Probe 探测单个地址：先按 SOCKS5 试，再按 HTTP 试。
func Probe(ctx context.Context, addr string, timeout time.Duration, user, pass string) (*Proxy, error) {
	host, port, err := SplitAddr(addr)
	if err != nil {
		return nil, fmt.Errorf("bad proxy address %q: %w", addr, err)
	}

	try := func(p Protocol) error {
		pctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		px := &Proxy{Protocol: p, Host: host, Port: port, Username: user, Password: pass}
		conn, err := px.DialContext(pctx, "tcp", ProbeTarget)
		if err != nil {
			return err
		}
		return conn.Close()
	}

	var errs []error
	for _, p := range []Protocol{ProtocolSOCKS5, ProtocolHTTP} {
		if err := try(p); err == nil {
			return &Proxy{Protocol: p, Host: host, Port: port, Username: user, Password: pass}, nil
		} else {
			errs = append(errs, fmt.Errorf("%s: %w", p, err))
		}
	}
	return nil, errors.Join(errs...)
}

// Scan 并发探测候选地址，返回第一个可用代理。
//
// 返回的错误里包含每个候选地址的失败原因，便于排查。
func Scan(ctx context.Context, addrs []string, timeout time.Duration, user, pass string) (*Proxy, error) {
	if len(addrs) == 0 {
		return nil, ErrNoProxy
	}

	type result struct {
		proxy *Proxy
		addr  string
		err   error
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make(chan result, len(addrs))
	var wg sync.WaitGroup
	for _, addr := range addrs {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			p, err := Probe(ctx, addr, timeout, user, pass)
			select {
			case results <- result{proxy: p, addr: addr, err: err}:
			case <-ctx.Done():
			}
		}(addr)
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	var errs []error
	for r := range results {
		if r.err == nil && r.proxy != nil {
			return r.proxy, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", r.addr, r.err))
	}
	if len(errs) == 0 {
		return nil, ErrNoProxy
	}
	return nil, fmt.Errorf("%w (tried %d addresses)", errors.Join(errs...), len(addrs))
}

// AddrOf 从 Proxy 取出 netip.AddrPort（失败时返回零值）。
func AddrOf(host string, port uint16) netip.AddrPort {
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.AddrPort{}
	}
	return netip.AddrPortFrom(addr.Unmap(), port)
}
