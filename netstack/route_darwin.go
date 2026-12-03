//go:build darwin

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

type darwinManager struct {
	cfg RouteConfig
	log *platform.Logger

	mu       sync.Mutex
	physDev  string
	physGw   netip.Addr
	added    []netip.Prefix
	excludes map[netip.Prefix]bool // value=true 表示这条路由是本进程加的
	active   bool
}

// New 创建 macOS 路由管理器。
func NewRouteManager(cfg RouteConfig) (RouteManager, error) {
	m := &darwinManager{cfg: cfg, log: cfg.Logger, excludes: make(map[netip.Prefix]bool)}

	out, err := run("route", "-n", "get", "default")
	if err != nil {
		return nil, fmt.Errorf("route: 读取默认路由失败: %w", err)
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "gateway:":
			if addr, err := netip.ParseAddr(fields[1]); err == nil {
				m.physGw = addr
			}
		case "interface:":
			m.physDev = fields[1]
		}
	}
	if m.physDev == "" {
		return nil, errors.New("route: 未找到默认出口网卡")
	}
	return m, nil
}

func (m *darwinManager) Describe() string {
	return fmt.Sprintf("darwin routes (dev=%s, gw=%s)", m.physDev, m.physGw)
}

func (m *darwinManager) Activate() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active {
		return nil
	}

	if out, err := run("ifconfig", m.cfg.TunName, "inet", "198.18.0.1", "198.18.0.2", "up"); err != nil {
		return fmt.Errorf("route: 配置 TUN 失败: %w: %s", err, out)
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
		if out, err := run("route", "-n", "add", "-net", p.String(), "-interface", m.cfg.TunName); err != nil {
			if !strings.Contains(out, "already in table") {
				for _, q := range added {
					_, _ = run("route", "-n", "delete", "-net", q.String(), "-interface", m.cfg.TunName)
				}
				return fmt.Errorf("route: 添加 %s 失败: %w: %s", p, err, out)
			}
		}
		added = append(added, p)
	}

	m.added = added
	m.active = true
	return nil
}

func (m *darwinManager) Deactivate() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active {
		return nil
	}

	var errs []error
	for _, p := range m.added {
		if out, err := run("route", "-n", "delete", "-net", p.String(), "-interface", m.cfg.TunName); err != nil {
			if !strings.Contains(out, "not in table") {
				errs = append(errs, fmt.Errorf("删除 %s: %w (%s)", p, err, out))
			}
		}
	}
	m.added = nil

	for p, ours := range m.excludes {
		if ours {
			_, _ = run("route", "-n", "delete", "-net", p.String())
		}
		delete(m.excludes, p)
	}

	m.active = false
	if m.log != nil {
		m.log.Infof("路由: 已恢复系统默认路由（直连模式）")
	}
	return errors.Join(errs...)
}

func (m *darwinManager) AddTunRoute(prefix netip.Prefix) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !prefix.IsValid() {
		return nil
	}
	prefix = prefix.Masked()
	if _, err := run("route", "-n", "add", "-net", prefix.String(), "-interface", m.cfg.TunName); err != nil {
		return err
	}
	m.added = append(m.added, prefix)
	return nil
}

func (m *darwinManager) AddExclude(addr netip.Addr) error {
	if !addr.IsValid() {
		return nil
	}
	addr = addr.Unmap()
	return m.AddExcludePrefix(netip.PrefixFrom(addr, addr.BitLen()))
}

func (m *darwinManager) AddExcludePrefix(prefix netip.Prefix) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.addExcludePrefixLocked(prefix)
}

// addExcludePrefixLocked 让某个网段始终走物理网卡，系统已有的同前缀路由不动。
func (m *darwinManager) addExcludePrefixLocked(prefix netip.Prefix) error {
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

	args := []string{"-n", "add", "-net", prefix.String()}
	if m.physGw.IsValid() {
		// 网段本身是 on-link 的，网关参数会把它变成"经网关转发"，
		// 因此只有 /32 主机路由才带网关。
		if prefix.Bits() == 32 {
			args = append(args, m.physGw.String())
		} else {
			args = append(args, "-interface", m.physDev)
		}
	} else {
		args = append(args, "-interface", m.physDev)
	}

	out, err := run("route", args...)
	ours := err == nil
	if err != nil && !strings.Contains(out, "already in table") {
		return fmt.Errorf("route: 排除 %s 失败: %w (%s)", prefix, err, out)
	}
	m.excludes[prefix] = ours
	if m.log != nil {
		m.log.Infof("路由: 直连网段 %s -> %s（网关 %s）", prefix, m.physDev, m.physGw)
	}
	return nil
}

func (m *darwinManager) Close() error { return m.Deactivate() }

// CleanupTunInterface 清理指定网卡上的路由（看门狗兜底）。
func CleanupTunInterface(name string) error {
	_, err1 := run("route", "-n", "delete", "-net", PrefixIPv4Low.String(), "-interface", name)
	_, err2 := run("route", "-n", "delete", "-net", PrefixIPv4High.String(), "-interface", name)
	if err1 != nil && err2 != nil {
		return fmt.Errorf("route: 清理 %s 路由失败: %v / %v", name, err1, err2)
	}
	return nil
}

func run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

var _ RouteManager = (*darwinManager)(nil)
