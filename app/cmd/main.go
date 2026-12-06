// proxy-auto-tun —— 探测可访问国外的提供商，自动配置宿主工具代理，不可用自动还原。
//
// 两种运行形态共用同一套网络控制层：
//
//	CLI 模式（默认）：保留标准输出，实时打印日志，Ctrl+C 优雅退出；
//	GUI 模式（--tray，或无控制台时自动启用）：常驻系统托盘，
//	                      右键菜单启停，图标右下角用颜色表示运行状态。
//
// 设计要点（详见 README）：
//  1. 不创建 TUN、不改路由；只写当前用户的 git/pip/npm/环境变量；
//     因此"撤销"永远是安全的。
//  2. 提供商端口动态探测，不写死；不可用时还原原始配置。
//  3. 工具配置的所有权/原始值落盘，停止或异常时可恢复。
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
	"proxy-auto-tun/ui"
)

const appTitle = "proxy-auto-tun"

type options struct {
	proxyAddr          string
	ports              string
	user               string
	pass               string
	dnsAddr            string
	tunName            string
	mtu                int
	interval           time.Duration
	timeout            time.Duration
	threshold          int
	hijackIPv6         bool
	excludes           string
	lanDirect          bool
	dryRun             bool
	debug              bool
	logFile            string
	loopGuard          bool
	watchdogTo         string
	trayMode           bool
	installTask        bool
	uninstallTask      bool
	revertPorts        bool
	installAutostart   bool
	uninstallAutostart bool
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
	flag.StringVar(&o.proxyAddr, "proxy", "", "手动指定提供商地址（host:port），留空则自动探测")
	flag.StringVar(&o.user, "user", "", "代理认证用户名")
	flag.StringVar(&o.pass, "pass", "", "代理认证密码")
	flag.DurationVar(&o.interval, "interval", 10*time.Second, "后台探测间隔")
	flag.DurationVar(&o.timeout, "timeout", 3*time.Second, "单个探测目标超时")
	flag.BoolVar(&o.dryRun, "dry-run", false, "只探测提供商，不写任何工具配置")
	flag.BoolVar(&o.debug, "debug", false, "输出调试日志")
	flag.StringVar(&o.logFile, "log-file", "", "把日志写入文件（托盘模式或无控制台时使用）")
	flag.BoolVar(&o.trayMode, "tray", false, "强制以系统托盘（GUI）方式运行；默认：终端里走 CLI，双击走托盘")
	flag.BoolVar(&o.installAutostart, "install-autostart", false, "安装当前用户登录自启（无需管理员）")
	flag.BoolVar(&o.uninstallAutostart, "uninstall-autostart", false, "移除当前用户登录自启")
	flag.Parse()

	// 看门狗子进程：不解析其它任何东西，直接进清理逻辑。
	if o.watchdogTo != "" {
		os.Exit(netstack.RunChild(o.watchdogTo))
	}

	// 宿主代理模式的登录自启：只写 HKCU Run，不需要管理员。
	if o.installAutostart || o.uninstallAutostart {
		ensureConsole()
		if o.uninstallAutostart {
			if err := uninstallAutostart(); err != nil {
				return err
			}
			fmt.Println("已移除登录自启")
		}
		if o.installAutostart {
			if err := installAutostart(); err != nil {
				return err
			}
			fmt.Println("已安装登录自启（--tray）")
		}
		return nil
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
	if !trayMode {
		ensureConsole()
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
		TUNName:               o.tunName,
		MTU:                   o.mtu,
		DNS:                   dns,
		Interval:              o.interval,
		Timeout:               o.timeout,
		FailThreshold:         o.threshold,
		HijackIPv6:            o.hijackIPv6,
		Excludes:              app.ParsePrefixes(o.excludes),
		LANScan:               o.lanDirect,
		LoopGuard:             o.loopGuard,
		ProxyAddr:             o.proxyAddr,
		ProxyPorts:            ports,
		ProxyUser:             o.user,
		ProxyPass:             o.pass,
		AllowUnavailableProxy: true,
		// TUN 常驻：健康检查失败也不拆网卡，只撤回劫持；
		// 上游恢复后只恢复连接，不重建 TUN。
		RequireHealthy:    false,
		TeardownOnDegrade: false,
		Log:               log,
	}, nil
}

// runDryRun 只探测提供商和国外连通性，不写任何配置。
func runDryRun(o *options, log *platform.Logger) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	px, err := app.DetectHostProvider(ctx, buildHostConfig(o, log))
	if err != nil {
		return err
	}
	log.Infof("探测到可访问国外的提供商: %s", px.Describe())
	log.Infof("宿主工具将使用: http://%s", px.Addr())
	return nil
}

// runCLI 命令行模式：日志照常输出，Ctrl+C 优雅退出并还原宿主工具配置。
func runCLI(o *options, log *platform.Logger) error {
	agent := app.NewHostAgent(buildHostConfig(o, log))
	defer agent.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if cs, cerr := app.StartControl(func() { cancel() }, log); cerr != nil {
		log.Warnf("控制口启动失败（不影响代理）: %v", cerr)
	} else {
		defer cs.Close()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case s := <-sigCh:
			log.Infof("收到信号 %s，开始优雅退出…", s)
			cancel()
		case <-ctx.Done():
		}
	}()

	if err := agent.Start(ctx); err != nil {
		return err
	}
	log.Infof("就绪。按 Ctrl+C 退出（自动还原宿主工具配置）")
	<-ctx.Done()
	if err := agent.Stop(); err != nil {
		log.Warnf("还原时出错: %v", err)
	}
	log.Infof("[+] 宿主工具配置已还原")
	return nil
}

// runTray 托盘模式。控制面只维护宿主工具代理，不创建 TUN。
func runTray(o *options, log *platform.Logger) error {
	agent := app.NewHostAgent(buildHostConfig(o, log))
	defer agent.Close()

	u := ui.New(agent, log, false)

	if cs, cerr := app.StartControl(func() { u.Quit() }, log); cerr != nil {
		log.Warnf("控制口启动失败（不影响代理）: %v", cerr)
	} else {
		defer cs.Close()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	sigDone := make(chan struct{})
	defer close(sigDone)
	go func() {
		select {
		case s := <-sigCh:
			log.Infof("收到信号 %s，请求退出…", s)
			u.Quit()
		case <-sigDone:
		}
	}()

	if err := u.Run(); err != nil {
		showError(appTitle, "托盘运行失败: "+err.Error())
		return err
	}
	return nil
}

// buildHostConfig 构建宿主工具代理配置；不使用任何 TUN 参数。
func buildHostConfig(o *options, log *platform.Logger) app.HostConfig {
	return app.HostConfig{
		ProxyAddr: o.proxyAddr,
		ProxyUser: o.user,
		ProxyPass: o.pass,
		Interval:  10 * time.Second,
		Timeout:   o.timeout,
		Log:       log,
	}
}
