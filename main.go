// proxy-auto-tun —— 自动探测本地代理、TUN 全局劫持、失效自动直连的命令行客户端。
//
// 设计要点（详见 README）：
//  1. 只加 0.0.0.0/1 与 128.0.0.0/1 两条路由，不碰系统默认路由，
//     因此"撤销"永远是安全的。
//  2. 数据面交给 sing-tun 的 gVisor 用户态协议栈，不手写 TCP/IP。
//  3. 代理的 TCP 走 SOCKS5 CONNECT / HTTP CONNECT，UDP 走
//     SOCKS5 UDP ASSOCIATE，HTTP 代理下 DNS 自动降级为 DNS-over-TCP。
package main

import (
	"context"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"proxy-auto-tun/health"
	"proxy-auto-tun/lifecycle"
	"proxy-auto-tun/netcfg"
	"proxy-auto-tun/proxy"
	"proxy-auto-tun/route"
	"proxy-auto-tun/state"
	"proxy-auto-tun/tunmgr"
	"proxy-auto-tun/watchdog"
	"proxy-auto-tun/wlog"
)

type options struct {
	proxyAddr  string
	ports      string
	user       string
	pass       string
	dnsAddr    string
	tunName    string
	mtu        int
	interval   time.Duration
	timeout    time.Duration
	threshold  int
	hijackIPv6 bool
	excludes   string
	lanDirect  bool
	dryRun     bool
	debug      bool
	noElevate  bool
	logFile    string
	loopGuard  bool
	watchdogTo string
}

func main() {
	if err := realMain(); err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		os.Exit(1)
	}
}

func realMain() error {
	var o options
	flag.StringVar(&o.proxyAddr, "proxy", "", "手动指定本地代理地址（如 127.0.0.1:7890），留空则自动探测")
	flag.StringVar(&o.ports, "ports", "", "自定义探测端口，逗号分隔（默认内置常见端口列表）")
	flag.StringVar(&o.user, "user", "", "代理认证用户名")
	flag.StringVar(&o.pass, "pass", "", "代理认证密码")
	flag.StringVar(&o.dnsAddr, "dns", "1.1.1.1:53", "被劫持的 DNS 查询统一改投到该解析器")
	flag.StringVar(&o.tunName, "tun", "pxtun0", "TUN 虚拟网卡名")
	flag.IntVar(&o.mtu, "mtu", 1500, "TUN 网卡 MTU")
	flag.DurationVar(&o.interval, "interval", 5*time.Second, "健康检查间隔")
	flag.DurationVar(&o.timeout, "timeout", 3*time.Second, "单个健康检查目标超时")
	flag.IntVar(&o.threshold, "fail-threshold", 3, "连续失败多少次判定代理失效（1=立即降级）")
	flag.BoolVar(&o.hijackIPv6, "hijack-ipv6", false, "同时劫持 IPv6（黑洞，防止 IPv6 泄漏）")
	flag.StringVar(&o.excludes, "exclude", "", "额外始终直连的地址或网段，逗号分隔（如 10.0.0.0/8,1.2.3.4）")
	flag.BoolVar(&o.lanDirect, "lan-direct", true, "自动探测局域网网段/网关并加入直连白名单（路由器/NAS/打印机不走代理）")
	flag.BoolVar(&o.dryRun, "dry-run", false, "只做探测与连通性检查，不创建 TUN、不改路由")
	flag.BoolVar(&o.debug, "debug", false, "输出调试日志")
	flag.BoolVar(&o.noElevate, "no-elevate", false, "不自动申请管理员权限")
	flag.StringVar(&o.logFile, "log-file", "", "把日志追加写入文件（提权后无控制台时使用）")
	flag.BoolVar(&o.loopGuard, "loop-guard", true, "自动排除代理客户端出站地址，防止流量环路")
	flag.StringVar(&o.watchdogTo, "watchdog", "", "(内部使用) 看门狗子进程模式")
	flag.Parse()

	// 看门狗子进程：不解析其它任何东西，直接进清理逻辑。
	if o.watchdogTo != "" {
		os.Exit(watchdog.RunChild(o.watchdogTo))
	}

	level := wlog.LevelInfo
	if o.debug {
		level = wlog.LevelDebug
	}
	log := wlog.New(level)
	if o.logFile != "" {
		fileLog, err := wlog.NewFile(level, o.logFile)
		if err != nil {
			return err
		}
		log = fileLog
	}

	if o.dryRun {
		return runDryRun(&o, log)
	}

	// 创建虚拟网卡、修改路由表都需要管理员权限。
	if !o.noElevate && !isElevated() {
		log.Warnf("当前不是管理员，尝试以管理员身份重新启动…")
		if err := relaunchAsAdmin(); err != nil {
			return fmt.Errorf("%w（可右键以管理员身份运行，或加 --no-elevate 后手动提权）", err)
		}
		return nil
	}

	return run(&o, log)
}

// runDryRun 只探测代理并做连通性检查，不改动系统网络。
func runDryRun(o *options, log *wlog.Logger) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	px, err := detectProxy(ctx, o, log)
	if err != nil {
		return err
	}
	log.Infof("探测到可用代理: %s", px.Describe())
	log.Infof("UDP 能力: %v", px.SupportsUDP())

	checker := health.New(px, o.timeout)
	if err := checker.Check(ctx); err != nil {
		log.Errorf("连通性检查失败: %v", err)
		return err
	}
	log.Infof("连通性检查通过: %v", checker.Targets())

	// dry-run 也把网卡扫描结果打出来，方便正式启动前确认白名单是否正确。
	if o.lanDirect {
		reportNetwork(o.tunName, log)
	}
	return nil
}

func run(o *options, log *wlog.Logger) error {
	// 所有后台协程都挂在这个组上：共享一个 context，退出时统一等待。
	group := lifecycle.New(context.Background(), log)
	ctx := group.Context()
	baseGoroutines := lifecycle.NumGoroutine()

	// 兜底：任何中途 return（探测失败、建 TUN 失败…）都要把已启动的
	// 协程收干净，绝不能留下一个还在监听信号的协程。
	defer func() {
		if leaked := group.Shutdown(3 * time.Second); len(leaked) > 0 {
			log.Warnf("退出时仍有协程未结束: %v", leaked)
		}
	}()

	// 信号监听协程：收到 Ctrl+C 只做一件事——取消 context。
	// 真正的清理交给主流程的 defer，顺序才可控（先撤路由、再关网卡）。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	group.Go("signal", func(ctx context.Context) {
		select {
		case s := <-sigCh:
			log.Infof("收到信号 %s，开始优雅退出…", s)
			// 取消注册后，再按 Ctrl+C 就恢复系统默认行为（进程直接结束，
			// 由看门狗子进程兜底清理路由），不会卡住用户。
			signal.Stop(sigCh)
			group.Cancel()
		case <-ctx.Done():
		}
	})

	px, err := detectProxy(ctx, o, log)
	if err != nil {
		return err
	}
	log.Infof("使用代理: %s (UDP=%v)", px.Describe(), px.SupportsUDP())

	checker := health.New(px, o.timeout)
	if err := checker.Check(ctx); err != nil {
		log.Warnf("代理当前不可用，将以直连模式启动并持续重试: %v", err)
	} else {
		log.Infof("代理连通性正常")
	}

	dnsAddr, err := netip.ParseAddrPort(o.dnsAddr)
	if err != nil {
		return fmt.Errorf("参数 --dns 不合法: %w", err)
	}

	// 关键顺序：网卡扫描必须在创建 TUN 之前完成，否则会把自己的
	// TUN 网卡（198.18.0.1/16）也扫进来，白名单就变成了笑话。
	var (
		snap   *netcfg.Snapshot
		direct []netip.Prefix
	)
	if o.lanDirect {
		snap, err = netcfg.Scan(o.tunName)
		if err != nil {
			log.Warnf("局域网扫描失败，将只依赖代理地址排除: %v", err)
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

	policy := netcfg.NewDirectSet(direct)
	handler := tunmgr.NewHandler(px, dnsAddr, log, policy)

	tm, err := tunmgr.New(ctx, tunmgr.Config{
		Name:    o.tunName,
		MTU:     uint32(o.mtu),
		Handler: handler,
		Logger:  log,
	})
	if err != nil {
		return err
	}
	// TUN 创建成功，从这里开始必须保证清理。
	defer func() {
		_ = tm.Close()
	}()

	if err := tm.Start(); err != nil {
		return err
	}
	log.Infof("TUN 启动成功：%s（%s, mtu=%d）", o.tunName, tunmgr.DefaultAddress(), o.mtu)
	log.Infof("DNS 强制劫持：所有 53 端口查询 -> %s（经代理转发，防污染）", dnsAddr)

	excludes := parsePrefixes(o.excludes)
	if snap != nil {
		excludes = append(excludes, snap.RouteExcludes()...)
	}
	if addr := proxy.AddrOf(px.Host, px.Port); addr.IsValid() && !addr.Addr().IsLoopback() {
		// 代理本身不在本机时，必须先把它的地址排除，否则一定环路。
		excludes = append(excludes, netip.PrefixFrom(addr.Addr(), addr.Addr().BitLen()))
	}

	rm, err := route.New(route.Config{
		TunName:         o.tunName,
		ExcludePrefixes: excludes,
		HijackIPv6:      o.hijackIPv6,
		Logger:          log,
	})
	if err != nil {
		return err
	}

	guard, err := watchdog.Spawn(o.tunName, log)
	if err != nil {
		// 看门狗失败不影响主流程，但要让用户知道兜底没了。
		log.Warnf("看门狗启动失败，异常退出时可能需要手动清理路由: %v", err)
		guard = nil
	}

	// 统一清理：顺序必须是 撤路由 -> 关网卡 -> 释放看门狗。
	// 看门狗必须最后释放，否则一旦前面的清理过程崩溃，就没人兜底了。
	defer func() {
		_ = rm.Close()
		_ = tm.Close()
		guard.Release()
	}()

	machine := state.New(state.Config{
		Checker:       checker,
		Routes:        rm,
		Proxy:         px,
		Log:           log,
		Interval:      o.interval,
		FailThreshold: o.threshold,
		LoopGuard:     o.loopGuard,
	})

	log.Infof("就绪。按 Ctrl+C 退出（会自动清理网卡与路由）")
	runErr := machine.Run(ctx)

	log.Infof("正在停止后台协程…")
	if leaked := group.Shutdown(5 * time.Second); len(leaked) > 0 {
		log.Warnf("以下协程未在 5s 内退出: %v", leaked)
	} else {
		log.Infof("后台协程已全部退出（0 泄漏）")
	}
	log.Infof("协程数：启动 %d -> 退出 %d", baseGoroutines, lifecycle.NumGoroutine())

	log.Infof("收到退出信号，正在清理…")
	return runErr
}

// detectProxy 按参数选择"手动指定"或"自动扫描"。
func detectProxy(ctx context.Context, o *options, log *wlog.Logger) (*proxy.Proxy, error) {
	if o.proxyAddr != "" {
		log.Infof("探测指定代理 %s …", o.proxyAddr)
		px, err := proxy.Probe(ctx, o.proxyAddr, 5*time.Second, o.user, o.pass)
		if err != nil {
			return nil, fmt.Errorf("指定代理不可用: %w", err)
		}
		return px, nil
	}

	ports := proxy.DefaultPorts
	if o.ports != "" {
		ports = nil
		for _, part := range strings.Split(o.ports, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			var p int
			if _, err := fmt.Sscanf(part, "%d", &p); err != nil {
				return nil, fmt.Errorf("参数 --ports 不合法: %q", part)
			}
			ports = append(ports, p)
		}
	}

	candidates := proxy.Candidates(proxy.DefaultHost, ports)
	log.Infof("正在扫描 %d 个本地端口…", len(candidates))
	px, err := proxy.Scan(ctx, candidates, 2*time.Second, o.user, o.pass)
	if err != nil {
		return nil, fmt.Errorf("%w；请先用 --proxy 手动指定", err)
	}
	return px, nil
}

// reportNetwork 扫描并打印局域网信息，不修改任何系统状态。
func reportNetwork(tunName string, log *wlog.Logger) {
	snap, err := netcfg.Scan(tunName)
	if err != nil {
		log.Warnf("局域网扫描失败: %v", err)
		return
	}
	logNetwork(snap, log)
}

// logNetwork 把扫描结果翻译成人能看懂的中文日志。
func logNetwork(snap *netcfg.Snapshot, log *wlog.Logger) {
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

// parsePrefixes 解析 --exclude：既接受单个地址，也接受 CIDR。
func parsePrefixes(s string) []netip.Prefix {
	if s == "" {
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
