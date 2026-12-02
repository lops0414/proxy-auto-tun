// Package tunmgr 负责虚拟网卡的生命周期，以及 TUN <-> 代理 的数据面。
package netstack

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"proxy-auto-tun/platform"
	"sync"
	"time"

	singtun "github.com/sagernet/sing-tun"
)

// TUNConfig TUN 管理配置。
type TUNConfig struct {
	// Name 网卡名。Windows 下即适配器别名，会显示在"网络连接"里。
	Name string
	// MTU 建议 1500；需要承载大包时可放宽到 9000。
	MTU uint32
	// Address TUN 接口地址，默认 198.18.0.1/16（保留网段，不会与常见内网冲突）。
	Address netip.Prefix
	// UDPTimeout UDP NAT 会话空闲超时。
	UDPTimeout time.Duration
	// Handler 数据面回调。
	Handler singtun.Handler
	Logger  *platform.Logger
}

// TUNManager 管理 TUN 设备与用户态协议栈。
type TUNManager struct {
	cfg   TUNConfig
	dev   singtun.Tun
	stack singtun.Stack
	log   *platform.Logger

	mu     sync.Mutex
	closed bool
}

// DefaultAddress 默认 TUN 地址。
func DefaultAddress() netip.Prefix { return netip.MustParsePrefix("198.18.0.1/16") }

// New 创建 TUN 设备与 gVisor 协议栈（此时尚未启动）。
//
// 注意：这里显式关闭 AutoRoute —— 路由完全由 route 包接管，
// 这样才能做到"只加自己的路由、不碰系统默认路由"，从而保证可恢复。
func NewTUNManager(ctx context.Context, cfg TUNConfig) (*TUNManager, error) {
	if cfg.MTU == 0 {
		cfg.MTU = 1500
	}
	if !cfg.Address.IsValid() {
		cfg.Address = DefaultAddress()
	}
	if cfg.UDPTimeout <= 0 {
		cfg.UDPTimeout = 5 * time.Minute
	}

	// gVisor 协议栈是按编译标签裁剪的：忘了加 -tags with_gvisor 时，
	// 这里会给出明确提示，而不是一个费解的 "unsupported platform"。
	if !singtun.WithGVisor {
		return nil, errors.New("tun: 本二进制未包含 gVisor 协议栈，请用 -tags with_gvisor 重新编译")
	}

	opts := singtun.Options{
		Name:         cfg.Name,
		MTU:          cfg.MTU,
		Inet4Address: []netip.Prefix{cfg.Address},
		AutoRoute:    false,
		StrictRoute:  false,
		DNSMode:      singtun.DNSModeDisabled,
		Logger:       cfg.Logger,
	}

	dev, err := singtun.New(opts)
	if err != nil {
		return nil, fmt.Errorf("tun: 创建虚拟网卡 %q 失败: %w", cfg.Name, err)
	}

	// gVisor 用户态协议栈：由 sing-tun 内置的 netstack 负责 TCP/IP 收发，
	// 我们只处理"连接级"回调，不接触任何 IP 包细节。
	stack, err := singtun.NewStack("gvisor", singtun.StackOptions{
		Context:     ctx,
		Tun:         dev,
		TunOptions:  opts,
		UDPTimeout:  cfg.UDPTimeout,
		ICMPTimeout: time.Minute,
		Handler:     cfg.Handler,
		Logger:      cfg.Logger,
	})
	if err != nil {
		_ = dev.Close()
		return nil, fmt.Errorf("tun: 创建协议栈失败: %w", err)
	}

	return &TUNManager{cfg: cfg, dev: dev, stack: stack, log: cfg.Logger}, nil
}

// Name 返回网卡名。
func (m *TUNManager) Name() string { return m.cfg.Name }

// Start 启动设备与协议栈。
func (m *TUNManager) Start() error {
	if err := m.dev.Start(); err != nil {
		_ = m.dev.Close()
		return fmt.Errorf("tun: 启动网卡失败: %w", err)
	}
	if err := m.stack.Start(); err != nil {
		_ = m.dev.Close()
		return fmt.Errorf("tun: 启动协议栈失败: %w", err)
	}
	if m.log != nil {
		m.log.Infof("TUN: %s 已就绪 (%s, mtu=%d)", m.cfg.Name, m.cfg.Address, m.cfg.MTU)
	}
	return nil
}

// Close 关闭协议栈与网卡。可重复调用。
func (m *TUNManager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true

	if m.stack != nil {
		_ = m.stack.Close()
	}
	if m.dev != nil {
		_ = m.dev.Close()
	}
	if m.log != nil {
		m.log.Infof("TUN: %s 已关闭", m.cfg.Name)
	}
	return nil
}
