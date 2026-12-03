// proxy-auto-tun —— 自动探测本地代理、TUN 全局劫持、失效自动直连。
//
// 两种运行形态共用同一套网络控制层：
//
//	CLI 模式（默认）：保留标准输出，实时打印日志，Ctrl+C 优雅退出；
//	GUI 模式（--tray，或无控制台时自动启用）：常驻系统托盘，
//	                      右键菜单启停，图标右下角用颜色表示运行状态。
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
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"proxy-auto-tun/app"
	"proxy-auto-tun/netstack"
	"proxy-auto-tun/platform"
	"proxy-auto-tun/proxy"
	"proxy-auto-tun/ui"
)

const appTitle = "proxy-auto-tun"

type options struct {
	proxyAddr     string
	ports         string
	user          string
	pass          string
	dnsAddr       string
	tunName       string
	mtu           int
	interval      time.Duration
	timeout       time.Duration
	threshold     int
	hijackIPv6    bool
	excludes      string
	lanDirect     bool
	dryRun        bool
	debug         bool
	logFile       string
	loopGuard     bool
	watchdogTo    string
	trayMode      bool
	installTask   bool
	uninstallTask bool
	revertPorts   bool
}

func main() {
	if err := realMain(); err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		os.Exit(1)
	}
}

func realMain() error {
	// -h/--help 需要控制台输出，解析前先尝试挂到父终端。
	// 托盘模式绝不能提前 AttachConsole：那会把父 PowerShell 的控制台窗口
	// 一起“带活”，双击/托盘启动就不再是静默的了。
	if hasHelpArg(os.Args[1:]) {
		ensureConsole()
	}

	var o options
	flag.StringVar(&o.proxyAddr, "proxy", "", "手动指定本地代理地址（如 127.0.0.1:57777），留空则自动探测")
	flag.StringVar(&o.ports, "ports", "", "自定义探测端口，逗号分隔（默认内置常见端口列表，含 57777）")
	flag.StringVar(&o.user, "user", "", "代理认证用户名")
	flag.StringVar(&o.pass, "pass", "", "代理认证密码")
	flag.StringVar(&o.dnsAddr, "dns", "1.1.1.1:53", "代理侧解析器（本地/国内域名仍优先走局域网 DNS，双查询竞速）")
	flag.StringVar(&o.tunName, "tun", "pxtun0", "TUN 虚拟网卡名")
	flag.IntVar(&o.mtu, "mtu", 1500, "TUN 网卡 MTU")
	flag.DurationVar(&o.interval, "interval", 5*time.Second, "健康检查间隔")
	flag.DurationVar(&o.timeout, "timeout", 3*time.Second, "单个健康检查目标超时")
	flag.IntVar(&o.threshold, "fail-threshold", 3, "连续失败多少次判定代理失效（1=立即降级）")
	flag.BoolVar(&o.hijackIPv6, "hijack-ipv6", false, "同时劫持 IPv6（黑洞，防止 IPv6 泄漏）")
	flag.StringVar(&o.excludes, "exclude", "", "额外始终直连的地址或网段，逗号分隔（如 10.0.0.0/8,1.2.3.4）")
	flag.BoolVar(&o.lanDirect, "lan-direct", true, "自动探测局域网网段/网关并加入直连白名单")
	flag.BoolVar(&o.dryRun, "dry-run", false, "只做探测与连通性检查，不创建 TUN、不改路由")
	flag.BoolVar(&o.debug, "debug", false, "输出调试日志")
	flag.StringVar(&o.logFile, "log-file", "", "把日志写入文件（托盘模式或无控制台时使用）")
	flag.BoolVar(&o.loopGuard, "loop-guard", true, "自动排除代理客户端出站地址，防止流量环路")
	flag.StringVar(&o.watchdogTo, "watchdog", "", "(内部使用) 看门狗子进程模式")
	flag.BoolVar(&o.trayMode, "tray", false, "强制以系统托盘（GUI）方式运行；默认：终端里走 CLI，双击走托盘")
	flag.BoolVar(&o.installTask, "install-task", false, "一次性安装高权限计划任务（之后可无 UAC 启动）")
	flag.BoolVar(&o.uninstallTask, "uninstall-task", false, "卸载计划任务")
	flag.BoolVar(&o.revertPorts, "revert-ports", false, "把 Windows 动态端口范围恢复为默认值")
	flag.Parse()

	// 看门狗子进程：不解析其它任何东西，直接进清理逻辑。
	if o.watchdogTo != "" {
		os.Exit(netstack.RunChild(o.watchdogTo))
	}

	// 一次性管理操作：安装/卸载计划任务、恢复动态端口范围。
	if o.installTask || o.uninstallTask || o.revertPorts {
		ensureConsole()
		if !isElevated() {
			return errors.New("该操作需要管理员权限")
		}
		if o.revertPorts {
			if err := revertDynamicPorts(); err != nil {
				return err
			}
			fmt.Println("动态端口范围已恢复为 Windows 默认值（49152 / 16384）")
		}
		if o.uninstallTask {
			if err := uninstallScheduledTask(); err != nil {
				return err
			}
			fmt.Println("计划任务已卸载")
		}
		if o.installTask {
			if err := installScheduledTask(); err != nil {
				return err
			}
			fmt.Println("计划任务已安装。之后可用：schtasks /Run /TN proxy-auto-tun")
		}
		return nil
	}

	// 单 exe 双形态（终端与双击严格分开）：
	//   - 显式 --tray / --tray=false 优先；
	//   - 父进程是 explorer.exe 且无参数 → 资源管理器双击 → 托盘（不注册控制台）；
	//   - 其余（终端里启动、带参数）→ CLI，不创建任何托盘图标。
	trayExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "tray" {
			trayExplicit = true
		}
	})
	parentExpl := parentIsExplorer()
	trayMode := app.DecideTrayMode(o.trayMode, trayExplicit, flag.NFlag()+flag.NArg(), parentExpl)

	// 只有 CLI 才尝试挂接父控制台；托盘模式保持零控制台。
	attached := false
	if !trayMode {
		attached = ensureConsole()
	}

	// 启动时的权限检查（syscall 级别）。
	//
	// 正常的 pxt.exe 带有 requireAdministrator 清单，Windows 会在进程启动前
	// 就完成提权，所以这里通常一定通过。保留这道检查是为了覆盖"清单丢失/手工
	// 构建"的情况：绝不能以中等权限去碰 TUN 和路由表，失败要立刻说清楚。
	if !isElevated() {
		msg := "需要管理员权限才能创建 TUN 并修改路由表。请右键选择“以管理员身份运行”。"
		if !attached {
			showError(appTitle, msg)
		}
		return errors.New(msg)
	}

	level := platform.LevelInfo
	if o.debug {
		level = platform.LevelDebug
	}
	log := platform.NewLogger(level)
	if o.logFile != "" {
		fileLog, err := platform.NewFileLogger(level, o.logFile)
		if err != nil {
			return err
		}
		log = fileLog
	}
	log.Infof("Go 调度器: GOMAXPROCS=%d, NumCPU=%d", runtime.GOMAXPROCS(0), runtime.NumCPU())

	if o.dryRun {
		return runDryRun(&o, log)
	}

	// 实验开关：engine.json 存在时，pxt 作为高权限 supervisor 拉起 sing-box。
	// 发布版内嵌引擎：没有 engine.json 时自动释放内嵌 sing-box 并启用 fake-IP。
	spec, hasEngine := loadEngineSpec()
	if !hasEngine {
		spec, hasEngine = bundledEngineSpec()
	}
	if hasEngine {
		if trayMode {
			if n, kerr := takeoverOtherInstances(); kerr == nil && n > 0 {
				log.Infof("已接管 %d 个旧 pxt 实例", n)
			}
		}
		release, err := app.AcquireInstance(`Local\` + appTitle)
		if err != nil {
			if errors.Is(err, app.ErrAlreadyRunning) {
				return err
			}
			return err
		}
		defer release()

		var (
			px     *proxy.Proxy
			snap   *netstack.Snapshot
			detect engineDetect
		)
		if spec.Generate {
			detect = func() (*proxy.Proxy, *netstack.Snapshot, error) {
				cfg, cerr := buildConfig(&o, log, false)
				if cerr != nil {
					return nil, nil, cerr
				}
				dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				px, cerr := app.DetectProxy(dctx, cfg)
				cancel()
				if cerr != nil {
					return nil, nil, cerr
				}
				snap, _ := netstack.Scan(o.tunName)
				return px, snap, nil
			}

			var derr error
			px, snap, derr = detect()
			if derr != nil {
				if fb, ok := app.SystemProxyFallback(); ok {
					px = fb
					snap, _ = netstack.Scan(o.tunName)
					log.Warnf("上游暂未监听，使用只读系统代理地址预建 TUN: %s（恢复后不再重建网卡）", px.Describe())
				} else {
					log.Warnf("启动时未发现上游: %v；进入等待，出现监听端口后自动探测", derr)
					px, snap = nil, nil
				}
			} else {
				log.Infof("引擎上游: %s", px.Describe())
			}
		}

		return runEngineSupervisor(spec, px, snap, o.tunName, o.mtu, log, detect, trayMode)
	}

	// 托盘启动是“接管”语义：先结束旧的 pxt（含旧版/看门狗），
	// 这样计划任务或双击都能无 UAC 地替换旧实例。
	if trayMode {
		if n, kerr := takeoverOtherInstances(); kerr == nil && n > 0 {
			log.Infof("已接管 %d 个旧 pxt 实例", n)
		}
	}

	// 单实例：两个进程同时改路由表会把网络撕成"忽通忽断"。
	release, err := app.AcquireInstance(`Local\` + appTitle)
	if err != nil {
		if errors.Is(err, app.ErrAlreadyRunning) {
			if trayMode {
				showInfo(appTitle, "已有一个实例在运行，请从系统托盘图标操作。")
				return nil
			}
			return err
		}
		return err
	}
	defer release()

	if trayMode {
		return runTray(&o, log)
	}
	return runCLI(&o, log)
}

// hasHelpArg 判断是否请求了帮助输出（需要提前挂接控制台）。
func hasHelpArg(args []string) bool {
	for _, a := range args {
		switch a {
		case "-h", "--help", "-help":
			return true
		}
	}
	return false
}

const taskName = "proxy-auto-tun"

// installScheduledTask 创建一个“按需运行、最高权限、交互式”的计划任务。
//
// 安装需要一次管理员权限；之后普通进程执行
//
//	schtasks /Run /TN proxy-auto-tun
//
// 即可拉起 pxt 托盘，不再弹 UAC。
func installScheduledTask() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logDir := filepath.Join(os.Getenv("LOCALAPPDATA"), "proxy-auto-tun")
	_ = os.MkdirAll(logDir, 0o755)
	logPath := filepath.Join(logDir, "ui.log")
	tr := fmt.Sprintf(`"%s" --tray --log-file "%s"`, exe, logPath)

	out, err := exec.Command("C:\\Windows\\System32\\schtasks.exe",
		"/Create", "/TN", taskName, "/TR", tr,
		"/SC", "ONCE", "/ST", "00:00", "/RL", "HIGHEST", "/IT", "/F",
	).CombinedOutput()
	fmt.Print(string(out))
	if err != nil {
		return fmt.Errorf("创建计划任务失败: %w", err)
	}
	return nil
}

func uninstallScheduledTask() error {
	out, err := exec.Command("C:\\Windows\\System32\\schtasks.exe",
		"/Delete", "/TN", taskName, "/F",
	).CombinedOutput()
	fmt.Print(string(out))
	if err != nil {
		return fmt.Errorf("删除计划任务失败: %w", err)
	}
	return nil
}

// revertDynamicPorts 恢复 Windows 默认动态端口范围。
func revertDynamicPorts() error {
	type spec struct {
		family string
		proto  string
	}
	for _, s := range []spec{
		{"ipv4", "tcp"}, {"ipv4", "udp"},
		{"ipv6", "tcp"}, {"ipv6", "udp"},
	} {
		out, err := exec.Command("C:\\Windows\\System32\\netsh.exe",
			"int", s.family, "set", "dynamicport", s.proto,
			"start=49152", "num=16384",
		).CombinedOutput()
		if err != nil && s.family == "ipv4" {
			return fmt.Errorf("恢复 %s/%s 端口范围失败: %v (%s)", s.family, s.proto, err, out)
		}
	}
	_ = exec.Command("C:\\Windows\\System32\\ipconfig.exe", "/flushdns").Run()
	return nil
}

// buildConfig 把命令行参数收敛成 app.Config。gui 决定降级/恢复策略。
func buildConfig(o *options, log *platform.Logger, gui bool) (app.Config, error) {
	dns, err := netip.ParseAddrPort(o.dnsAddr)
	if err != nil {
		return app.Config{}, fmt.Errorf("参数 --dns 不合法: %w", err)
	}
	ports, err := app.ParsePorts(o.ports)
	if err != nil {
		return app.Config{}, fmt.Errorf("参数 --ports 不合法: %w", err)
	}

	return app.Config{
		TUNName:       o.tunName,
		MTU:           o.mtu,
		DNS:           dns,
		Interval:      o.interval,
		Timeout:       o.timeout,
		FailThreshold: o.threshold,
		HijackIPv6:    o.hijackIPv6,
		Excludes:      app.ParsePrefixes(o.excludes),
		LANScan:       o.lanDirect,
		LoopGuard:     o.loopGuard,
		ProxyAddr:     o.proxyAddr,
		ProxyPorts:    ports,
		ProxyUser:     o.user,
		ProxyPass:     o.pass,
		// GUI 模式：健康检查不过就不建 TUN；降级时彻底关网卡，
		// 由托盘每 5 秒重试，代理恢复后自动重建。
		RequireHealthy:    gui,
		TeardownOnDegrade: gui,
		Log:               log,
	}, nil
}

// runDryRun 只探测代理并做连通性检查，不改动系统网络。
func runDryRun(o *options, log *platform.Logger) error {
	cfg, err := buildConfig(o, log, false)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	px, err := app.DetectProxy(ctx, cfg)
	if err != nil {
		return err
	}
	log.Infof("探测到可用代理: %s", px.Describe())
	log.Infof("UDP 能力: %v", px.SupportsUDP())

	checker := app.NewChecker(px, o.timeout)
	if err := checker.Check(ctx); err != nil {
		log.Errorf("连通性检查失败: %v", err)
		return err
	}
	log.Infof("连通性检查通过: %v", checker.Targets())

	// dry-run 也把网卡扫描结果打出来，方便正式启动前确认白名单是否正确。
	if o.lanDirect {
		app.ReportNetwork(o.tunName, log)
	}
	return nil
}

// runCLI 命令行模式：日志照常输出，Ctrl+C 优雅退出。
func runCLI(o *options, log *platform.Logger) error {
	cfg, err := buildConfig(o, log, false)
	if err != nil {
		return err
	}

	// 所有后台协程都挂在这个组上：共享一个 context，退出时统一等待。
	group := app.NewLifecycleGroup(context.Background(), log)
	defer func() {
		if leaked := group.Shutdown(3 * time.Second); len(leaked) > 0 {
			log.Warnf("退出时仍有协程未结束: %v", leaked)
		}
	}()
	ctx := group.Context()

	// 本地控制口：普通权限的调用方可以请求优雅退出，不需要再提权。
	if cs, cerr := app.StartControl(func() { group.Cancel() }, log); cerr != nil {
		log.Warnf("控制口启动失败（不影响代理）: %v", cerr)
	} else {
		defer cs.Close()
	}

	// 信号监听协程：收到 Ctrl+C 只做一件事——取消 context。
	// 真正的清理交给控制器串行执行，顺序才可控（先撤路由、再关网卡）。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	group.Go("signal", func(runCtx context.Context) {
		select {
		case s := <-sigCh:
			log.Infof("收到信号 %s，开始优雅退出…", s)
			// 取消注册后，再按 Ctrl+C 就恢复系统默认行为（进程直接结束，
			// 由看门狗子进程兜底清理路由），不会卡住用户。
			signal.Stop(sigCh)
			group.Cancel()
		case <-runCtx.Done():
		}
	})

	ctrl := app.New(cfg)
	defer ctrl.Close()

	if err := ctrl.Start(ctx); err != nil {
		if ctx.Err() != nil {
			log.Infof("启动过程被中断，已清理")
			return nil
		}
		return err
	}

	log.Infof("就绪。按 Ctrl+C 退出（会自动清理网卡与路由）")
	<-ctx.Done()

	log.Infof("正在停止后台协程…")
	if err := ctrl.Stop(); err != nil {
		log.Warnf("清理时出错: %v", err)
	}
	log.Infof("[+] 路由已清理，网络安全退出")
	return nil
}

// runTray 托盘模式。
//
// 线程模型：
//
//	主 goroutine  —— sysui.Run() 泵 Win32 消息，不做任何网络操作；
//	UI 协程      —— 消费状态事件，重绘图标/菜单，处理退出；
//	网络协程     —— app.Controller 内部的 actor，串行启停，绝不阻塞 UI。
func runTray(o *options, log *platform.Logger) error {
	cfg, err := buildConfig(o, log, true)
	if err != nil {
		return err
	}

	ctrl := app.New(cfg)
	defer ctrl.Close()

	ui := ui.New(ctrl, log, true)

	// 本地控制口：供任务/脚本请求优雅退出。
	if cs, cerr := app.StartControl(func() { ui.Quit() }, log); cerr != nil {
		log.Warnf("控制口启动失败（不影响代理）: %v", cerr)
	} else {
		defer cs.Close()
	}

	// 终端里 Ctrl+C 也要能退出（托盘模式下用户可能从控制台启动）。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	sigDone := make(chan struct{})
	defer close(sigDone)
	go func() {
		select {
		case s := <-sigCh:
			log.Infof("收到信号 %s，请求退出…", s)
			ui.Quit()
		case <-sigDone:
		}
	}()

	if err := ui.Run(); err != nil {
		showError(appTitle, "托盘运行失败: "+err.Error())
		return err
	}
	return nil
}
