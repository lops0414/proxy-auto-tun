// Package state 实现"劫持 / 直连"状态机。
//
// 状态只有两个，切换条件是真实连通性：
//
//	直连 --(健康检查通过)--> 劫持
//	劫持 --(连续 N 次健康检查失败)--> 直连
//
// 并发模型（刻意拆成两段，职责单一）：
//
//	checkLoop  —— 只负责探测，结果写进 channel；
//	controlLoop—— 只消费 channel，做状态切换与路由增删。
//
// 这样"改路由"这种危险操作始终只在主控协程里串行发生，
// 不会出现两个协程同时增删路由表把系统网络搞坏的情况。
package app

import (
	"context"
	"net/netip"
	"sync"
	"time"

	"proxy-auto-tun/netstack"
	"proxy-auto-tun/platform"
	"proxy-auto-tun/proxy"
)

// Mode 当前网络模式。
type Mode int

const (
	// ModeDirect 流量走系统默认路由（直连）。
	ModeDirect Mode = iota
	// ModeHijacked 流量被劫持进 TUN 并经由代理转发。
	ModeHijacked
)

func (m Mode) String() string {
	if m == ModeHijacked {
		return "劫持模式"
	}
	return "直连模式"
}

// Status 一次健康检查的结果。由探测协程投递，主控协程消费。
type Status struct {
	Healthy bool
	Err     error
	// At 本次探测完成时间，便于日志判断"结论有多新"。
	At time.Time
}

// MachineConfig 状态机配置。
type MachineConfig struct {
	Checker  *Checker
	Routes   netstack.RouteManager
	Proxy    *proxy.Proxy
	Log      *platform.Logger
	Interval time.Duration
	// FailThreshold 连续失败多少次判定失效。1 表示"立即"。
	FailThreshold int
	// LoopGuard 自动排除代理进程的出站地址。
	LoopGuard bool
	// OnChange 模式切换通知。会在控制协程里被调用，实现方必须立刻返回
	// （典型做法是往带缓冲的 channel 里非阻塞投递），否则会拖住路由操作。
	OnChange func(Change)
}

// Change 一次模式切换的通知。
//
// 托盘需要区分三种情况，因此不能只看 Mode：
//   - 成功进入劫持      -> Mode=Hijacked, Err=nil
//   - 开启劫持就失败    -> Mode=Direct,   Err!=nil, Degraded=false（TUN/路由问题）
//   - 劫持后代理失效    -> Mode=Direct,   Err!=nil, Degraded=true （代理问题）
type Change struct {
	Mode     Mode
	Err      error
	Degraded bool
}

// Machine 状态机。
type Machine struct {
	cfg MachineConfig

	mu       sync.RWMutex
	mode     Mode
	failures int
	proxyPID uint32
	pidKnown bool
	excluded map[netip.Addr]struct{}

	// directWarned 已经就"直连且探测失败"通知过一次，恢复前不重复刷屏。
	directWarned bool
}

// New 创建状态机。
func NewMachine(cfg MachineConfig) *Machine {
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Second
	}
	if cfg.FailThreshold <= 0 {
		cfg.FailThreshold = 1
	}
	return &Machine{cfg: cfg, excluded: make(map[netip.Addr]struct{})}
}

// Mode 返回当前模式（并发安全）。
func (m *Machine) Mode() Mode {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.mode
}

// Run 阻塞运行状态机，直到 ctx 被取消。
//
// 内部启两个协程：一个探测、一个控制。函数返回前一定等到探测协程
// 真正退出（不是"发个取消信号就走"），因此调用方返回后不会再有
// 协程去碰路由表。
func (m *Machine) Run(ctx context.Context) error {
	m.cfg.Log.Infof("状态机: 启动，检查间隔 %s，失败阈值 %d", m.cfg.Interval, m.cfg.FailThreshold)

	statusCh := make(chan Status, 1)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		m.checkLoop(ctx, statusCh)
	}()

	m.controlLoop(ctx, statusCh)
	wg.Wait()

	// 退出时如果还处于劫持模式，由调用方统一撤销路由（它还会关网卡，
	// 顺序更清楚）。这里只把内存状态落到直连，避免误导日志。
	m.mu.Lock()
	m.mode = ModeDirect
	m.mu.Unlock()
	return nil
}

// checkLoop 每 Interval 探测一次，把最新结论投递给主控协程。
//
// channel 容量 1 且"投递前清空旧值"：网络卡住时宁可丢旧结论，
// 也不让探测协程阻塞在发送上——那是典型的协程泄漏源头。
func (m *Machine) checkLoop(ctx context.Context, out chan Status) {
	ticker := time.NewTicker(m.cfg.Interval)
	defer ticker.Stop()

	probe := func() {
		err := m.cfg.Checker.Check(ctx)
		select {
		case <-out: // 丢掉上一次还没消费的结论
		default:
		}
		select {
		case out <- Status{Healthy: err == nil, Err: err, At: time.Now()}:
		default:
		}
	}

	probe()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			probe()
		}
	}
}

// controlLoop 串行处理状态切换。所有路由增删都发生在这里。
func (m *Machine) controlLoop(ctx context.Context, in <-chan Status) {
	for {
		select {
		case <-ctx.Done():
			return
		case st := <-in:
			m.apply(st)
		}
	}
}

func (m *Machine) apply(st Status) {
	m.mu.Lock()
	mode := m.mode
	if !st.Healthy {
		m.failures++
	} else {
		m.failures = 0
	}
	failures := m.failures
	m.mu.Unlock()

	if st.Healthy {
		// 恢复健康后重新武装"直连告警"，下次失效还能再通知一次。
		m.directWarned = false
	}

	switch {
	case st.Healthy && mode == ModeDirect:
		m.cfg.Log.Infof("健康检查通过，切换到劫持模式")
		if err := m.activate(); err != nil {
			m.cfg.Log.Errorf("开启劫持失败: %v", err)
		}
	case !st.Healthy && mode == ModeHijacked && failures >= m.cfg.FailThreshold:
		m.cfg.Log.Warnf("代理不可用（连续 %d 次）: %v", failures, st.Err)
		m.cfg.Log.Warnf("撤销劫持，回退到直连，保证不断网")
		if err := m.deactivate(); err != nil {
			m.cfg.Log.Errorf("撤销劫持失败: %v", err)
		}
	case !st.Healthy && mode == ModeDirect && failures >= m.cfg.FailThreshold && !m.directWarned:
		// 一直在直连，但探测持续失败：也要告诉 UI"代理确实挂了"，
		// 否则托盘会永远停在"启动中"。只通知一次，避免每 5 秒刷屏。
		m.directWarned = true
		m.cfg.Log.Warnf("代理持续不可用（连续 %d 次），保持直连等待恢复: %v", failures, st.Err)
		m.notify(Change{Mode: ModeDirect, Err: st.Err, Degraded: true})
	case !st.Healthy:
		m.cfg.Log.Debugf("健康检查失败(%d/%d): %v", failures, m.cfg.FailThreshold, st.Err)
	default:
		// 已处于劫持模式且健康：顺手补一次环路排除。
		if m.cfg.LoopGuard {
			m.syncExcludes()
		}
	}
}

func (m *Machine) activate() error {
	if m.cfg.LoopGuard {
		m.syncExcludes()
	}
	if err := m.cfg.Routes.Activate(); err != nil {
		m.notify(Change{Mode: ModeDirect, Err: err})
		return err
	}
	m.mu.Lock()
	m.mode = ModeHijacked
	m.failures = 0
	m.mu.Unlock()
	m.cfg.Log.Infof("状态机: %s", ModeHijacked)
	m.notify(Change{Mode: ModeHijacked})
	return nil
}

func (m *Machine) deactivate() error {
	err := m.cfg.Routes.Deactivate()
	m.mu.Lock()
	m.mode = ModeDirect
	m.failures = 0
	// route 包在撤销时会把排除路由一并删掉，这里同步清空记录，
	// 否则下次激活时不会再补加这些 /32 排除路由，环路会重现。
	m.excluded = make(map[netip.Addr]struct{})
	m.mu.Unlock()
	m.cfg.Log.Infof("状态机: %s", ModeDirect)
	m.notify(Change{Mode: ModeDirect, Err: err, Degraded: true})
	return err
}

// notify 把模式切换投递给订阅者。
//
// 刻意放在锁外调用：订阅者（托盘）可能立刻做日志或 UI 操作，
// 持锁回调是死锁的经典起点。
func (m *Machine) notify(c Change) {
	if m.cfg.OnChange != nil {
		m.cfg.OnChange(c)
	}
}

// syncExcludes 把代理客户端进程正在连接的远端 IP 加入直连排除表。
//
// 这一步必须在 Activate 之前完成，否则代理自身的第一批出站连接就会
// 被打进 TUN，形成环路。
func (m *Machine) syncExcludes() {
	if !m.pidKnown {
		pid, err := netstack.PIDByLocalPort(m.cfg.Proxy.Port)
		if err != nil {
			m.cfg.Log.Debugf("环路防护: 无法定位代理进程: %v", err)
			return
		}
		m.proxyPID = pid
		m.pidKnown = true
		m.cfg.Log.Infof("环路防护: 代理客户端 PID=%d", pid)
	}

	addrs, err := netstack.RemoteAddrs(m.proxyPID)
	if err != nil {
		m.cfg.Log.Debugf("环路防护: 读取连接表失败: %v", err)
		return
	}
	for _, addr := range addrs {
		if _, ok := m.excluded[addr]; ok {
			continue
		}
		if err := m.cfg.Routes.AddExclude(addr); err != nil {
			m.cfg.Log.Debugf("环路防护: 排除 %s 失败: %v", addr, err)
			continue
		}
		m.excluded[addr] = struct{}{}
		m.cfg.Log.Infof("环路防护: 排除代理服务器 %s", addr)
	}
}
