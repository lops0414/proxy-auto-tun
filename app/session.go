package app

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"proxy-auto-tun/netstack"
	"proxy-auto-tun/platform"
	"proxy-auto-tun/proxy"
)

// ErrProxyUnavailable 表示"代理探测通过，但真实联网失败"。
//
// 托盘模式把这类失败当作可恢复的降级（红色），而不是致命错误（黄色）。
var ErrProxyUnavailable = errors.New("代理不可用")

// Config 网络控制层配置。字段含义与 main.go 的命令行参数一一对应。
type Config struct {
	TUNName string
	MTU     int
	DNS     netip.AddrPort
	// Interval 健康检查间隔；这是需求里的"每 5 秒探测一次"。
	Interval time.Duration
	// Timeout 单个健康检查目标的超时。
	Timeout time.Duration
	// FailThreshold 连续失败多少次判定代理失效。
	FailThreshold int
	HijackIPv6    bool
	// Excludes 用户在 --exclude 里额外指定的直连网段。
	Excludes []netip.Prefix
	// LANScan 是否动态扫描局域网并把它排除在 TUN 之外。
	LANScan bool
	// LoopGuard 是否排除代理客户端自己的出站地址（防环路）。
	LoopGuard bool

	// 代理探测参数。
	ProxyAddr  string
	ProxyPorts []int
	ProxyUser  string
	ProxyPass  string

	// AllowUnavailableProxy 为 true 时，探测失败会只读系统代理地址预建 TUN。
	// 这样上游暂时不可用不会导致 pxt 启动失败，也不会等恢复时才建网卡。
	AllowUnavailableProxy bool
	// RequireHealthy 为 true 时，健康检查不通过就不创建 TUN。
	// 托盘模式用它避免"每 5 秒建一次网卡又拆掉"的抖动。
	RequireHealthy bool
	// TeardownOnDegrade 为 true 时，代理失效会彻底关闭 TUN 与路由，
	// 而不是只撤回路由把网卡留着。托盘模式用它满足"降级即恢复直连"的语义。
	TeardownOnDegrade bool

	Log *platform.Logger
}

// normalize 填充默认值。零值必须可用，避免调用方漏填导致奇怪的行为。
func (c *Config) normalize() {
	if c.TUNName == "" {
		c.TUNName = "pxtun0"
	}
	if c.MTU <= 0 {
		c.MTU = 1500
	}
	if !c.DNS.IsValid() {
		c.DNS = netip.MustParseAddrPort("1.1.1.1:53")
	}
	if c.Interval <= 0 {
		c.Interval = 5 * time.Second
	}
	if c.Timeout <= 0 {
		c.Timeout = 3 * time.Second
	}
	if c.FailThreshold <= 0 {
		c.FailThreshold = 1
	}
}

// session 一次"完整的 TUN 会话"：从探测代理到关闭网卡。
//
// 每次启停都会创建新实例，避免把上一轮的网卡、路由、看门狗句柄
// 带进下一轮（这类残留是"第二次启动就断网"的常见元凶）。
type session struct {
	cfg     Config
	log     *platform.Logger
	group   *Group
	changes chan Change
	// machineDone 在状态机协程真正退出后关闭，控制器用它感知"意外自行结束"。
	machineDone chan struct{}

	px     *proxy.Proxy
	tun    *netstack.TUNManager
	routes netstack.RouteManager
	guard  *netstack.Guard

	// initialHealthErr 记录建 TUN 之前的连通性检查结果。
	// 控制器据此决定先显示"降级（红）"还是等状态机的 Running 通知。
	initialHealthErr error

	closeOnce sync.Once
}

// newSession 完成一次会话的全部装配：探测 → 体检 → 扫网卡 → 建 TUN →
// 写路由 → 起看门狗 → 启动状态机。
//
// 任何一步失败都会把已经创建的资源按"撤路由 → 关网卡 → 释放看门狗"
// 的顺序清干净，绝不把半成品留给下一次启动。
func newSession(parent context.Context, cfg Config) (*session, error) {
	log := cfg.Log
	// 刻意用局部变量而不是命名返回值：defer 里要关的是"已经造出来的
	// 那个会话"，而失败路径 return nil 会把命名返回值置空，
	// 让 defer 对着 nil 调 close（曾经真的崩过一次）。
	s := &session{
		cfg:         cfg,
		log:         log,
		group:       NewLifecycleGroup(parent, log),
		changes:     make(chan Change, 8),
		machineDone: make(chan struct{}),
	}

	ok := false
	defer func() {
		if !ok {
			s.close()
		}
	}()

	ctx := s.group.Context()

	// 1) 探测本地代理；失败时用只读系统代理地址预建 TUN。
	px, derr := DetectProxy(ctx, cfg)
	fallbackUsed := false
	if derr != nil && cfg.AllowUnavailableProxy {
		if fb, ok := SystemProxyFallback(); ok {
			px, derr = fb, nil
			fallbackUsed = true
			log.Warnf("上游暂未监听，使用只读系统代理地址预建 TUN: %s（恢复后不重建网卡）", px.Describe())
		}
	}
	if derr != nil {
		return nil, derr
	}
	s.px = px
	log.Infof("使用代理: %s (UDP=%v)", px.Describe(), px.SupportsUDP())

	// 2) 真实连通性检查。注意：检查走的是"直连代理端口"，不经过 TUN，
	//    所以在 TUN 建立之前和之后都可以安全执行。
	checker := NewChecker(px, cfg.Timeout)
	if herr := checker.Check(ctx); herr != nil {
		s.initialHealthErr = fmt.Errorf("%w: %v", ErrProxyUnavailable, herr)
		log.Warnf("代理当前不可用: %v", herr)
		if cfg.RequireHealthy && !fallbackUsed {
			return nil, s.initialHealthErr
		}
		log.Warnf("将以直连模式启动 TUN，健康检查恢复后自动重新劫持")
	} else {
		log.Infof("代理连通性正常")
	}

	// 3) 重新读取本机网络环境。
	//    必须在创建 TUN 之前扫描，否则会把自己的 TUN（198.18.0.1/16）
	//    也扫进"局域网"白名单里。
	var (
		snap   *netstack.Snapshot
		direct []netip.Prefix
	)
	if cfg.LANScan {
		snap, derr = netstack.Scan(cfg.TUNName)
		if derr != nil {
			log.Warnf("局域网扫描失败，将只依赖代理地址与回环排除: %v", derr)
		} else {
			logNetwork(snap, log)
			direct = append(direct, snap.DirectPrefixes()...)
		}
	} else {
		log.Warnf("已关闭 --lan-direct，局域网流量也会进入代理")
	}

	// 回环（含 127.0.0.1 上的本地代理端口）永远不进 TUN。
	direct = append(direct,
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("::1/128"),
	)
	log.Infof("强制排除本地回环：127.0.0.0/8、::1/128（本地代理 %s 天然直连）", px.Addr())

	// 局域网 DNS（通常是路由器）：本地/国内域名直连解析，避免被 --dns 带偏。
	localDNS := netip.AddrPort{}
	if snap != nil {
		for _, addr := range snap.DNS {
			if addr.Is4() && !addr.IsLoopback() && !addr.IsUnspecified() {
				localDNS = netip.AddrPortFrom(addr, 53)
				break
			}
		}
		if !localDNS.IsValid() && snap.Gateway().IsValid() {
			localDNS = netip.AddrPortFrom(snap.Gateway(), 53)
		}
	}

	policy := netstack.NewDirectSet(direct)
	handler := netstack.NewHandler(px, cfg.DNS, localDNS, log, policy)
	// 原生数据面：公网域名走 fake-IP，出站前还原域名交给上游。
	fakeIP := netstack.NewFakeIP(netip.MustParsePrefix("198.18.0.0/16"))
	handler.SetFakeIP(fakeIP)
	if snap != nil && snap.Primary != nil {
		handler.SetDirectDNS(snap.Primary.Index, snap.Primary.Prefix.Addr())
	}
	log.Infof("原生 fake-IP 已启用: 198.18.0.0/16（TUN 地址 198.18.0.1）")

	// 4) 创建并启动 TUN 网卡。
	//
	//    数据面由 sing-tun 的 gVisor 用户态协议栈承担：
	//    TCP 三次握手、重传、UDP NAT 全部交给它，我们只处理连接级回调。
	tm, err := netstack.NewTUNManager(ctx, netstack.TUNConfig{
		Name:    cfg.TUNName,
		MTU:     uint32(cfg.MTU),
		Handler: handler,
		Logger:  log,
	})
	if err != nil {
		return nil, err
	}
	s.tun = tm
	if err = tm.Start(); err != nil {
		return nil, err
	}
	log.Infof("TUN 启动成功：%s（%s, mtu=%d）", cfg.TUNName, netstack.DefaultAddress(), cfg.MTU)
	if localDNS.IsValid() {
		log.Infof("DNS 分流：本地/国内域名 -> %s（局域网直连，双查询竞速）；其余 -> %s（经代理）", localDNS, cfg.DNS)
	} else {
		log.Infof("DNS 分流：未发现局域网 DNS，所有域名 -> %s（经代理）", cfg.DNS)
	}

	// 5) 动态生成路由排除表：用户指定 + 局域网 + 代理自身地址。
	//
	//    这些路由的前缀都比 0.0.0.0/1 更精确，所以劫持之后它们依然
	//    走物理网卡——局域网设备不断连，代理客户端也不会被自己抓回来。
	excludes := append([]netip.Prefix(nil), cfg.Excludes...)
	if snap != nil {
		excludes = append(excludes, snap.RouteExcludes()...)
	}
	if addr := proxy.AddrOf(px.Host, px.Port); addr.IsValid() && !addr.Addr().IsLoopback() {
		excludes = append(excludes, netip.PrefixFrom(addr.Addr(), addr.Addr().BitLen()))
	}

	rm, err := netstack.NewRouteManager(netstack.RouteConfig{
		TunName:         cfg.TUNName,
		ExcludePrefixes: excludes,
		HijackIPv6:      cfg.HijackIPv6,
		Logger:          log,
	})
	if err != nil {
		return nil, err
	}
	s.routes = rm

	// 6) 看门狗：主进程被强杀时由子进程兜底清路由。
	guard, gerr := netstack.Spawn(cfg.TUNName, log)
	if gerr != nil {
		log.Warnf("看门狗启动失败，异常退出时可能需要手动清理路由: %v", gerr)
		guard = nil
	}
	s.guard = guard

	// 7) 状态机：每 Interval 探测一次，健康就劫持，连续失败就撤回。
	machine := NewMachine(MachineConfig{
		Checker:       checker,
		Routes:        rm,
		Proxy:         px,
		Log:           log,
		Interval:      cfg.Interval,
		FailThreshold: cfg.FailThreshold,
		LoopGuard:     cfg.LoopGuard,
		// 非阻塞投递：状态机是改路由的关键协程，绝不能被 UI 拖住。
		OnChange: func(ch Change) {
			select {
			case s.changes <- ch:
			default:
			}
		},
	})

	s.group.Go("state-machine", func(runCtx context.Context) {
		defer close(s.machineDone)
		_ = machine.Run(runCtx)
	})

	ok = true
	return s, nil
}

// close 撤回路由、关闭网卡、释放看门狗。可重复调用。
//
// 顺序是有讲究的：先撤路由（流量立刻回到默认路径，用户马上恢复上网），
// 再关网卡（此时已经没有路由指向它），最后释放看门狗（清理全部成功之前，
// 兜底必须还在）。
func (s *session) close() {
	s.closeOnce.Do(func() {
		cleaned := s.routes != nil
		if leaked := s.group.Shutdown(5 * time.Second); len(leaked) > 0 {
			s.log.Warnf("以下协程未在 5s 内退出: %v", leaked)
		}
		if s.routes != nil {
			_ = s.routes.Close()
		}
		if s.tun != nil {
			_ = s.tun.Close()
		}
		if s.guard != nil {
			s.guard.Release()
		}
		// 只有真的建过网卡/路由才说"已清理"；建网卡就失败时
		// 打这句话会让用户以为系统被改过，属于误导性日志。
		if cleaned {
			s.log.Infof("[+] 路由已清理（TUN 已关闭，流量恢复直连）")
		}
	})
}

// proxyDesc 返回当前代理描述，可能为空。
func (s *session) proxyDesc() string {
	if s == nil || s.px == nil {
		return ""
	}
	return s.px.Describe()
}

// DetectProxy 按配置选择"手动指定"或"自动发现"。
//
// 自动发现顺序：
//  1. 上次成功的上游（upstream.json）优先；
//  2. 只枚举本机真实监听端口，不再盲扫固定端口表；
//  3. 用 SOCKS5 / HTTP CONNECT 做严格协议验证；
//  4. 成功后写回缓存。
func DetectProxy(ctx context.Context, cfg Config) (*proxy.Proxy, error) {
	if cfg.ProxyAddr != "" {
		cfg.Log.Infof("探测指定代理 %s …", cfg.ProxyAddr)
		px, err := proxy.Probe(ctx, cfg.ProxyAddr, 5*time.Second, cfg.ProxyUser, cfg.ProxyPass)
		if err != nil {
			return nil, fmt.Errorf("指定代理不可用: %w", err)
		}
		saveUpstreamCache(px)
		return px, nil
	}

	if addr, ok := loadUpstreamCache(); ok {
		cfg.Log.Infof("尝试上次上游 %s …", addr)
		if px, err := proxy.Probe(ctx, addr, 3*time.Second, cfg.ProxyUser, cfg.ProxyPass); err == nil {
			cfg.Log.Infof("上次上游仍可用: %s", px.Describe())
			saveUpstreamCache(px)
			return px, nil
		}
		cfg.Log.Warnf("上次上游 %s 不可用，重新发现", addr)
	}

	var ports []int
	if len(cfg.ProxyPorts) > 0 {
		ports = cfg.ProxyPorts
	} else if listeners, err := netstack.ListeningPorts(); err == nil && len(listeners) > 0 {
		ports = make([]int, 0, len(listeners))
		for _, p := range listeners {
			ports = append(ports, int(p))
		}
		cfg.Log.Infof("发现 %d 个本机监听端口，只探测这些端口", len(ports))
	} else {
		ports = proxy.DefaultPorts
		cfg.Log.Warnf("无法枚举本机监听端口，回退到常见端口表")
	}

	candidates := proxy.Candidates(proxy.DefaultHost, ports)
	cfg.Log.Infof("正在探测 %d 个本地端口（并发）…", len(candidates))
	start := time.Now()
	px, err := proxy.Scan(ctx, candidates, 2*time.Second, cfg.ProxyUser, cfg.ProxyPass)
	if err != nil {
		return nil, fmt.Errorf("%w；请先用 --proxy 手动指定", err)
	}
	cfg.Log.Infof("并发探测完成: %d 个端口，用时 %s", len(candidates), time.Since(start).Round(time.Millisecond))
	saveUpstreamCache(px)
	return px, nil
}

// ReportNetwork 扫描并打印局域网信息，不修改任何系统状态（供 --dry-run 使用）。
func ReportNetwork(tunName string, log *platform.Logger) {
	snap, err := netstack.Scan(tunName)
	if err != nil {
		log.Warnf("局域网扫描失败: %v", err)
		return
	}
	logNetwork(snap, log)
}

// logNetwork 把扫描结果翻译成人能看懂的中文日志。
func logNetwork(snap *netstack.Snapshot, log *platform.Logger) {
	if snap == nil {
		return
	}
	if len(snap.Segments) == 0 {
		log.Warnf("未发现活动的局域网网卡，局域网目标可能无法直连")
		return
	}
	for _, seg := range snap.Segments {
		if !seg.Physical {
			continue
		}
		gw := "无网关（内部虚拟交换机）"
		if seg.Gateway.IsValid() {
			gw = seg.Gateway.String()
		}
		log.Infof("网卡扫描：%s 网段 %s，网关 %s", seg.Interface, seg.Prefix, gw)
	}
	for _, skipped := range snap.Skipped {
		log.Debugf("网卡扫描：跳过 %s", skipped)
	}
	if gw := snap.Gateway(); gw.IsValid() {
		log.Infof("检测到当前局域网网关：%s（网卡 %s），已加入直连白名单", gw, snap.Primary.Interface)
	}
	if ex := snap.RouteExcludes(); len(ex) > 0 {
		log.Infof("局域网直连白名单（%d 条）：%v", len(ex), ex)
	}
}

// ParsePorts 解析 "7890,1080" 形式的端口列表。
func ParsePorts(s string) ([]int, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		var p int
		if _, err := fmt.Sscanf(part, "%d", &p); err != nil || p <= 0 || p > 65535 {
			return nil, fmt.Errorf("端口不合法: %q", part)
		}
		out = append(out, p)
	}
	return out, nil
}

// ParsePrefixes 解析 "10.0.0.0/8,1.2.3.4" 形式的排除列表。
func ParsePrefixes(s string) []netip.Prefix {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []netip.Prefix
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if p, err := netip.ParsePrefix(part); err == nil {
			out = append(out, p.Masked())
			continue
		}
		if a, err := netip.ParseAddr(part); err == nil {
			a = a.Unmap()
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	return out
}
