// Package health 通过代理对外部站点发起真实 HTTP(S) 请求，
// 用"能否真正上网"作为健康判据，而不是只看端口是否在监听。
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"proxy-auto-tun/proxy"
)

// DefaultTargets 默认探测目标（与需求一致）。
var DefaultTargets = []string{
	"https://www.google.com/generate_204",
	"https://github.com/",
}

// Checker 健康检查器。
type Checker struct {
	dialer  proxy.Dialer
	client  *http.Client
	targets []string
	timeout time.Duration
}

// New 创建检查器。timeout 为单个目标的超时。
func NewChecker(dialer proxy.Dialer, timeout time.Duration, targets ...string) *Checker {
	if len(targets) == 0 {
		targets = DefaultTargets
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		DisableKeepAlives:     true,
		ForceAttemptHTTP2:     false,
		Proxy:                 nil,
	}
	return &Checker{
		dialer:  dialer,
		client:  &http.Client{Transport: transport},
		targets: targets,
		timeout: timeout,
	}
}

// Check 所有目标都必须连通才算健康。
func (c *Checker) Check(ctx context.Context) error {
	var errs []error
	for _, target := range c.targets {
		if err := c.checkOne(ctx, target); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", target, err))
		}
	}
	return errors.Join(errs...)
}

func (c *Checker) checkOne(ctx context.Context, target string) error {
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "proxy-auto-tun/1.0")

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// 把 body 读掉，避免连接池残留（虽然已禁用 keep-alive）。
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode >= 500 {
		return fmt.Errorf("unexpected status %s", resp.Status)
	}
	return nil
}

// Targets 返回正在使用的探测目标。
func (c *Checker) Targets() []string { return c.targets }
