package ui

import (
	"context"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/gogpu/systray"
	"proxy-auto-tun/app"
	"proxy-auto-tun/platform"
)

// retryDelay 降级/失败后的自动重试间隔，与健康检查的 5 秒节奏保持一致。
const retryDelay = 5 * time.Second

// Controller 是托盘需要的控制面接口。TUN 控制器和宿主代理 agent 都实现它。
type Controller interface {
	Start(context.Context) error
	Stop() error
	Events() <-chan app.Event
}

// UI 系统托盘。它不直接操作网络，只做三件事：
//  1. 把菜单点击转成控制器的 Start/Stop 命令；
//  2. 消费控制器推来的状态事件，重绘图标与提示文字；
//  3. 退出时同步阻塞地清理网络，然后销毁托盘。
type UI struct {
	ctrl      Controller
	log       *platform.Logger
	autoRetry bool

	ctx    context.Context
	cancel context.CancelFunc

	tray       *systray.SystemTray
	menu       *systray.Menu
	itemStart  *systray.MenuItem
	itemStop   *systray.MenuItem
	itemStatus *systray.MenuItem
	itemProxy  *systray.MenuItem

	quitCh  chan struct{}
	retryCh chan struct{}
	done    chan struct{}

	mu            sync.Mutex
	starting      bool
	stoppedByUser bool

	retryTimer   *time.Timer
	shutdownOnce sync.Once
}

// New 创建托盘 UI。autoRetry 为 true 时，降级/失败后每 5 秒自动重试。
func New(ctrl Controller, log *platform.Logger, autoRetry bool) *UI {
	ctx, cancel := context.WithCancel(context.Background())
	return &UI{
		ctrl:      ctrl,
		log:       log,
		autoRetry: autoRetry,
		ctx:       ctx,
		cancel:    cancel,
		quitCh:    make(chan struct{}, 1),
		retryCh:   make(chan struct{}, 1),
		done:      make(chan struct{}),
	}
}

// Run 阻塞运行托盘消息循环，直到用户选择"退出"或托盘被移除。
//
// 注意：systray.Run() 必须在创建托盘窗口的那个 goroutine 上执行。
// Go 的 goroutine 可能被调度到不同 OS 线程，而 Win32 消息队列是
// "按线程"的，所以这里显式 LockOSThread，避免消息循环跑偏。
func (u *UI) Run() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	u.tray = systray.New()
	u.buildMenu()

	if err := u.apply(app.Event{State: app.StateStopped, Detail: "未启用代理"}); err != nil {
		return err
	}
	u.tray.SetMenu(u.menu).SetAppName("proxy-auto-tun").Show()

	// 事件循环与自动启动都放在独立协程：
	// 主 goroutine 只负责泵消息，绝不做网络操作（那会卡死托盘）。
	go u.loop()
	go u.startAsync()

	runErr := u.tray.Run()

	// Run 可能因为外部原因提前返回（例如消息循环异常）。保证收尾一次。
	u.Quit()
	<-u.done
	return runErr
}

// Quit 请求退出。可重复调用（例如同时收到 Ctrl+C 与菜单点击）。
func (u *UI) Quit() {
	select {
	case u.quitCh <- struct{}{}:
	default:
	}
}

// buildMenu 构建右键菜单。
func (u *UI) buildMenu() {
	u.menu = systray.NewMenu()
	u.itemStart = u.menu.Add("启动代理", u.requestStart)
	u.itemStop = u.menu.Add("停止代理", u.requestStop)
	u.menu.AddSeparator()

	u.itemStatus = u.menu.Add("状态：未启用代理", nil)
	u.itemStatus.SetDisabled(true)
	u.itemProxy = u.menu.Add("代理：自动探测", nil)
	u.itemProxy.SetDisabled(true)

	u.menu.AddSeparator()
	u.menu.Add("查看日志", func() {
		if err := platform.OpenLogs(); err != nil && u.log != nil {
			u.log.Warnf("打开日志失败: %v", err)
		}
	})
	u.menu.AddSeparator()
	u.menu.Add("退出", u.Quit)
}

// loop 是 UI 线程的"大脑"：串行消费状态事件与退出请求。
func (u *UI) loop() {
	defer close(u.done)

	for {
		select {
		case <-u.quitCh:
			u.shutdown()
			return

		case ev, ok := <-u.ctrl.Events():
			if !ok {
				u.shutdown()
				return
			}
			if err := u.apply(ev); err != nil && u.log != nil {
				u.log.Warnf("托盘图标刷新失败: %v", err)
			}
			u.afterState(ev)

		case <-u.retryCh:
			u.startAsync()
		}
	}
}

// apply 根据状态重绘图标、更新 Tooltip 与菜单。
func (u *UI) apply(ev app.Event) error {
	icon, err := Icon(ev.State)
	if err != nil {
		return err
	}

	u.tray.SetIcon(icon)
	u.tray.SetTooltip(Tooltip(ev.State, ev.Detail, ev.Proxy))

	u.itemStatus.SetLabel("状态：" + ev.State.String())
	if ev.Proxy != "" {
		u.itemProxy.SetLabel("代理：" + ev.Proxy)
	}

	switch ev.State {
	case app.StateStarting, app.StateRunning:
		u.itemStart.SetDisabled(true)
		u.itemStop.SetDisabled(false)
	case app.StateStopped, app.StateDegraded, app.StateError:
		u.itemStart.SetDisabled(false)
		u.itemStop.SetDisabled(true)
	}
	return nil
}

// afterState 决定要不要安排自动重试。
//
// 设计上只在"没在跑"的状态下重试：运行中有状态机自己的 5 秒健康检查，
// 不需要 UI 再插一脚，避免两套探测互相打架。
func (u *UI) afterState(ev app.Event) {
	switch ev.State {
	case app.StateStarting, app.StateRunning, app.StateStopped:
		u.cancelRetry()
	case app.StateDegraded, app.StateError:
		u.mu.Lock()
		stopped := u.stoppedByUser
		u.mu.Unlock()
		if u.autoRetry && !stopped {
			u.scheduleRetry()
		}
	}
}

// requestStart 菜单"启动代理"。
func (u *UI) requestStart() {
	u.mu.Lock()
	u.stoppedByUser = false
	u.mu.Unlock()
	u.cancelRetry()
	u.startAsync()
}

// requestStop 菜单"停止代理"。
//
// 点击回调运行在消息循环线程上，清理可能耗时数秒，因此必须丢给后台协程，
// 否则整个托盘会在这几秒里失去响应。
func (u *UI) requestStop() {
	u.mu.Lock()
	u.stoppedByUser = true
	u.mu.Unlock()
	u.cancelRetry()

	go func() {
		if err := u.ctrl.Stop(); err != nil && u.log != nil {
			u.log.Warnf("停止失败: %v", err)
		}
	}()
}

// startAsync 在后台启动代理。同一时刻只允许一个启动流程在跑。
func (u *UI) startAsync() {
	u.mu.Lock()
	if u.starting || u.stoppedByUser {
		u.mu.Unlock()
		return
	}
	u.starting = true
	u.mu.Unlock()

	go func() {
		defer func() {
			u.mu.Lock()
			u.starting = false
			u.mu.Unlock()
		}()

		if err := u.ctrl.Start(u.ctx); err != nil && u.log != nil {
			// 状态事件已经由控制器发出，这里只补一条带原因的日志。
			u.log.Warnf("启动未完成: %v", err)
		}
	}()
}

// scheduleRetry 延迟 5 秒再试一次，重复调用会重置计时器。
func (u *UI) scheduleRetry() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.stoppedByUser {
		return
	}
	if u.retryTimer != nil {
		u.retryTimer.Stop()
	}
	u.retryTimer = time.AfterFunc(retryDelay, func() {
		select {
		case u.retryCh <- struct{}{}:
		default:
		}
	})
}

// cancelRetry 取消尚未触发的重试。
func (u *UI) cancelRetry() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.retryTimer != nil {
		u.retryTimer.Stop()
		u.retryTimer = nil
	}
}

// shutdown 退出路径：先同步清理网络，再销毁托盘。
//
// 顺序不能反过来：托盘先消失的话，用户会以为程序已经退出，
// 而宿主工具配置可能还挂着代理，必须同步还原。
func (u *UI) shutdown() {
	u.shutdownOnce.Do(func() {
		u.cancelRetry()
		u.mu.Lock()
		u.stoppedByUser = true
		u.mu.Unlock()

		// 取消启动中的会话（如果有），让阻塞的探测尽快返回。
		u.cancel()

		if u.log != nil {
			u.log.Infof("正在退出：还原宿主工具代理配置…")
		}
		if err := u.ctrl.Stop(); err != nil && u.log != nil {
			u.log.Warnf("清理时出错: %v", err)
		}
		if u.log != nil {
			u.log.Infof("[+] 宿主工具配置已还原，安全退出")
		}

		// 清理已经完成。极端情况下 Shell_NotifyIcon / 消息循环可能卡住，
		// 导致进程占着单实例锁不退出——这里兜底，3 秒后强制结束。
		time.AfterFunc(3*time.Second, func() { os.Exit(0) })

		u.tray.Remove()
	})
}
