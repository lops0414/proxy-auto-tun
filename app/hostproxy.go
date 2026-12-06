package app

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"proxy-auto-tun/netstack"
	"proxy-auto-tun/platform"
	"proxy-auto-tun/proxy"
)

// HostConfig 配置“提供商探测 + 宿主工具代理”模式。它不创建 TUN。
type HostConfig struct {
	ProxyAddr string // 可选：手动指定 host:port；通常为空
	ProxyUser string
	ProxyPass string
	Interval  time.Duration
	Timeout   time.Duration
	StatePath string
	Log       *platform.Logger
}

func (c *HostConfig) normalize() {
	if c.Interval <= 0 {
		c.Interval = 10 * time.Second
	}
	if c.Timeout <= 0 {
		c.Timeout = 3 * time.Second
	}
	if c.StatePath == "" {
		c.StatePath = hostStatePath()
	}
}

// HostAgent 只探测提供商并维护宿主工具代理，不参与 TUN/路由。
type HostAgent struct {
	cfg HostConfig

	mu          sync.Mutex
	state       State
	detail      string
	current     *proxy.Proxy
	manager     *hostManager
	events      chan Event
	cancel      context.CancelFunc
	done        chan struct{}
	closeOnce   sync.Once
	startedOnce bool
}

func NewHostAgent(cfg HostConfig) *HostAgent {
	cfg.normalize()
	return &HostAgent{
		cfg:     cfg,
		state:   StateStopped,
		detail:  "未启用",
		manager: newHostManager(cfg.StatePath, availableAdapters(), cfg.Log),
		events:  make(chan Event, 32),
	}
}

func (a *HostAgent) Events() <-chan Event { return a.events }

func (a *HostAgent) Start(ctx context.Context) error {
	a.mu.Lock()
	if a.cancel != nil {
		a.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	done := make(chan struct{})
	a.done = done
	a.state = StateStarting
	a.detail = "正在探测可访问国外的提供商…"
	a.emitLocked(StateStarting, a.detail, nil, "")
	a.mu.Unlock()

	// 清理上次异常退出留下的、仍归 pxt 所有的配置。
	a.manager.Recover()

	px, err := a.detect(runCtx)
	if err != nil {
		a.emit(StateDegraded, "未找到可访问国外的提供商，等待恢复", err, "")
	} else {
		if err := a.manager.Apply(proxyURL(px)); err != nil {
			a.emit(StateError, "应用宿主工具代理失败", err, px.Describe())
		} else {
			a.current = px
			a.emit(StateRunning, "已加速 "+px.Describe(), nil, px.Describe())
		}
	}

	go a.watch(runCtx, done)
	return nil
}

func (a *HostAgent) Stop() error {
	a.mu.Lock()
	cancel := a.cancel
	done := a.done
	a.cancel = nil
	a.done = nil
	a.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	<-done
	a.manager.Restore()
	a.current = nil
	a.emit(StateStopped, "已停止，宿主工具配置已还原", nil, "")
	return nil
}

func (a *HostAgent) Close() {
	a.closeOnce.Do(func() {
		_ = a.Stop()
		close(a.events)
	})
}

func (a *HostAgent) watch(ctx context.Context, done chan struct{}) {
	defer close(done)
	t := time.NewTicker(a.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.tick(ctx)
		}
	}
}

func (a *HostAgent) tick(ctx context.Context) {
	a.mu.Lock()
	current := a.current
	a.mu.Unlock()

	// 系统代理端口变化：优先尝试新端口。
	if sys, ok := systemProxyEndpoint(); ok && (current == nil || sys != current.Addr()) {
		if px, err := a.validate(ctx, sys); err == nil {
			a.switchTo(px)
			return
		}
	}

	if current != nil {
		if err := NewChecker(current, a.cfg.Timeout).Check(ctx); err == nil {
			return
		}
		a.manager.Restore()
		a.mu.Lock()
		a.current = nil
		a.mu.Unlock()
		a.emit(StateDegraded, "提供商不可用，已还原宿主工具配置", nil, "")
	}

	px, err := a.detect(ctx)
	if err != nil {
		return
	}
	a.switchTo(px)
}

func (a *HostAgent) switchTo(px *proxy.Proxy) {
	if px == nil {
		return
	}
	if err := a.manager.Apply(proxyURL(px)); err != nil {
		a.emit(StateError, "应用宿主工具代理失败", err, px.Describe())
		return
	}
	a.mu.Lock()
	a.current = px
	a.mu.Unlock()
	a.emit(StateRunning, "已加速 "+px.Describe(), nil, px.Describe())
}

func (a *HostAgent) detect(ctx context.Context) (*proxy.Proxy, error) {
	if a.cfg.ProxyAddr != "" {
		return a.validate(ctx, a.cfg.ProxyAddr)
	}
	if ep, ok := systemProxyEndpoint(); ok {
		if px, err := a.validate(ctx, ep); err == nil {
			return px, nil
		}
	}
	if addr, ok := loadUpstreamCache(); ok {
		if px, err := a.validate(ctx, addr); err == nil {
			return px, nil
		}
	}
	ports, err := netstack.ListeningPorts()
	if err != nil {
		return nil, err
	}
	var lastErr error
	seen := map[uint16]bool{}
	for _, port := range ports {
		if seen[port] {
			continue
		}
		seen[port] = true
		px, err := a.validate(ctx, net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
		if err == nil {
			return px, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("没有候选提供商")
	}
	return nil, lastErr
}

// validate 只接受支持 HTTP CONNECT、且能真正访问国外目标的提供商。
func (a *HostAgent) validate(ctx context.Context, endpoint string) (*proxy.Proxy, error) {
	host, portStr, err := net.SplitHostPort(endpoint)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("非法端口")
	}
	px := &proxy.Proxy{
		Protocol: proxy.ProtocolHTTP,
		Host:     host,
		Port:     uint16(port),
		Username: a.cfg.ProxyUser,
		Password: a.cfg.ProxyPass,
	}
	if err := NewChecker(px, a.cfg.Timeout).Check(ctx); err != nil {
		return nil, err
	}
	return px, nil
}

func systemProxyEndpoint() (string, bool) {
	px, ok := SystemProxyFallback()
	if !ok || px == nil {
		return "", false
	}
	return px.Addr(), true
}

func proxyURL(px *proxy.Proxy) string {
	return "http://" + px.Addr()
}

func (a *HostAgent) emit(state State, detail string, err error, proxyDesc string) {
	a.mu.Lock()
	a.state, a.detail = state, detail
	a.mu.Unlock()
	ev := Event{State: state, Detail: detail, Err: err, Proxy: proxyDesc, At: time.Now()}
	select {
	case a.events <- ev:
	default:
	}
}

func (a *HostAgent) emitLocked(state State, detail string, err error, proxyDesc string) {
	ev := Event{State: state, Detail: detail, Err: err, Proxy: proxyDesc, At: time.Now()}
	select {
	case a.events <- ev:
	default:
	}
}

// DetectHostProvider 供 --dry-run 使用：只探测，不写配置。
func DetectHostProvider(ctx context.Context, cfg HostConfig) (*proxy.Proxy, error) {
	cfg.normalize()
	return (&HostAgent{cfg: cfg}).detect(ctx)
}

var _ = strings.TrimSpace
