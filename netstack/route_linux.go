//go:build linux

package netstack

import (
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"proxy-auto-tun/platform"
	"strings"
	"sync"
)

// Linux 通过 iproute2 管理路由：不替换默认路由，只加两条 /1，
// 因此撤销时只需要删掉这两条，不会破坏原有默认路由。

type linuxManager struct {
	cfg RouteConfig
	log *platform.Logger

	mu       sync.Mutex
	physDev  string
	physGw   netip.Addr
	added    []netip.Prefix
	excludes map[netip.Prefix]bool // value=true 表示这条路由是本进程加的
	active   bool
}

// New 创建 Linux 路由管理器。
func NewRouteManager(cfg RouteConfig) (RouteManager, error) {
	m := &linuxManager{cfg: cfg, log: cfg.Logger, excludes: make(map[netip.Prefix]bool)}

	out, err := run("ip", "-4", "route", "show", "default")
	if err != nil {
		return nil, fmt.Errorf("route: 读取默认路由失败: %w", err)
	}
	// 形如：default via 192.168.1.1 dev eth0 proto dhcp metric 100
	fields := strings.Fields(out)
	for i := 0; i < len(fields)-1; i++ {
		switch fields[i] {
		case "via":
			if addr, err := netip.ParseAddr(fields[i+1]); err == nil {
				m.physGw = addr
			}
		case "dev":
			m.physDev = fields[i+1]
		}
	}
	if m.physDev == "" {
		return nil, errors.New("route: 未找到默认出口网卡")
	}
	if m.log != nil {
		m.log.Infof("路由: 物理出口 %s (网关 %s)", m.physDev, m.physGw)
	}
	return m, nil
}

func (m *linuxManager) Describe() string {
	return fmt.Sprintf("linux routes (dev=%s, gw=%s)", m.physDev, m.physGw)
}

func (m *linuxManager) Activate() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active {
		return nil
	}

	// 给 TUN 配上地址并启用（幂等）。
	if out, err := run("ip", "addr", "replace", "198.18.0.1/16", "dev", m.cfg.TunName); err != nil {
		return fmt.Errorf("route: 配置 TUN 地址失败: %w: %s", err, out)
	}
	if out, err := run("ip", "link", "set", "dev", m.cfg.TunName, "up"); err != nil {
		return fmt.Errorf("route: 启用 TUN 失败: %w: %s", err, out)
	}

	for _, p := range m.cfg.ExcludePrefixes {
		_ = m.addExcludePrefixLocked(p)
	}

	prefixes := []netip.Prefix{PrefixIPv4Low, PrefixIPv4High}
	if m.cfg.HijackIPv6 {
		prefixes = append(prefixes, PrefixIPv6Low, PrefixIPv6High)
	}
	prefixes = append(prefixes, m.cfg.TunRoutes...)

	var added []netip.Prefix
	for _, p := range prefixes {
		args := []string{"route", "replace", p.String(), "dev", m.cfg.TunName}
		if out, err := run("ip", args...); err != nil {
			for _, q := range added {
				_, _ = run("ip", "route", "del", q.String(), "dev", m.cfg.TunName)
			}
			return fmt.Errorf("route: 添加 %s 失败: %w: %s", p, err, out)
		}
		added = append(added, p)
	}

	m.added = added
	m.active = true
	if m.log != nil {
		m.log.Infof("路由: 已劫持全部流量 -> %s", m.cfg.TunName)
	}
	return nil
}

func (m *linuxManager) Deactivate() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active {
		return nil
	}

	var errs []error
	for _, p := range m.added {
		if out, err := run("ip", "route", "del", p.String(), "dev", m.cfg.TunName); err != nil {
			// 已经不存在不算错误。
			if !strings.Contains(out, "No such process") {
				errs = append(errs, fmt.Errorf("删除 %s: %w (%s)", p, err, out))
			}
		}
	}
	m.added = nil

	for p, ours := range m.excludes {
		if ours {
			_, _ = run("ip", "route", "del", p.String(), "dev", m.physDev)
		}
		delete(m.excludes, p)
	}

	m.active = false
	if m.log != nil {
		m.log.Infof("路由: 已恢复系统默认路由（直连模式）")
	}
	return errors.Join(errs...)
}

func (m *linuxManager) AddTunRoute(prefix netip.Prefix) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !prefix.IsValid() {
		return nil
	}
	prefix = prefix.Masked()
	if _, err := run("ip", "route", "replace", prefix.String(), "dev", m.cfg.TunName); err != nil {
		return err
	}
	m.added = append(m.added, prefix)
	return nil
}

func (m *linuxManager) AddExclude(addr netip.Addr) error {
	if !addr.IsValid() {
		return nil
	}
	addr = addr.Unmap()
	return m.AddExcludePrefix(netip.PrefixFrom(addr, addr.BitLen()))
}

func (m *linuxManager) AddExcludePrefix(prefix netip.Prefix) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.addExcludePrefixLocked(prefix)
}

// addExcludePrefixLocked 让某个网段始终走物理网卡。
// 系统已有的同前缀路由（网卡 on-link 网段）原样保留，我们只是"认得它"。
func (m *linuxManager) addExcludePrefixLocked(prefix netip.Prefix) error {
	if !prefix.IsValid() {
		return nil
	}
	prefix = prefix.Masked()
	if !prefix.Addr().Is4() || prefix.Addr().IsLoopback() {
		return nil
	}
	if _, ok := m.excludes[prefix]; ok {
		return nil
	}

	args := []string{"route", "add", prefix.String()}
	if m.physGw.IsValid() {
		args = append(args, "via", m.physGw.String())
	}
	args = append(args, "dev", m.physDev)

	out, err := run("ip", args...)
	ours := err == nil
	if err != nil && !strings.Contains(out, "File exists") && !strings.Contains(out, "RTNETLINK answers: File exists") {
		return fmt.Errorf("route: 排除 %s 失败: %w (%s)", prefix, err, out)
	}
	m.excludes[prefix] = ours
	if m.log != nil {
		if ours {
			m.log.Infof("路由: 直连网段 %s -> %s（网关 %s）", prefix, m.physDev, m.physGw)
		} else {
			m.log.Infof("路由: %s 已有直连路由，直接沿用", prefix)
		}
	}
	return nil
}

func (m *linuxManager) Close() error { return m.Deactivate() }

// CleanupTunInterface 清理指定网卡上的路由（看门狗兜底）。
func CleanupTunInterface(name string) error {
	out, err := run("ip", "route", "flush", "dev", name)
	if err != nil && !strings.Contains(out, "Cannot find device") {
		return fmt.Errorf("route: flush %s 失败: %w (%s)", name, err, out)
	}
	return nil
}

func run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

var _ RouteManager = (*linuxManager)(nil)
