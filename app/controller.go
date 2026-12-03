package app

import (
	"context"
	"errors"
	"proxy-auto-tun/platform"
	"sync"
	"time"
)

// Controller 网络控制层。可反复启停，状态通过 Events() 推送。
//
// 内部是单协程 actor 模型：Start/Stop 这些"会改路由表"的命令排成队列，
// 由一个协程串行执行。这样既不会出现两次启动同时插路由，
// 也不会因为 UI 线程点得快而把系统网络弄乱。
type Controller struct {
	cfg Config
	log *platform.Logger

	events chan Event
	cmds   chan command
	done   chan struct{}

	mu     sync.Mutex
	state  State
	detail string

	// 以下字段只由 loop 协程访问，无需加锁。
	sess        *session
	hijacked    bool
	everRunning bool

	baseline  map[uint16]struct{}
	lastProbe map[uint16]time.Time
}

type cmdKind int

const (
	cmdStart cmdKind = iota
	cmdStop
	cmdClose
)

type command struct {
	kind  cmdKind
	ctx   context.Context
	reply chan error
}

// New 创建控制器并启动命令处理协程。
func New(cfg Config) *Controller {
	cfg.normalize()
	c := &Controller{
		cfg:       cfg,
		log:       cfg.Log,
		events:    make(chan Event, 32),
		lastProbe: make(map[uint16]time.Time),
		cmds:      make(chan command),
		done:      make(chan struct{}),
		state:     StateStopped,
		detail:    "未启用代理",
	}
	// 初始状态先塞进缓冲，UI 一上来就有东西可显示。
	c.events <- Event{State: StateStopped, Detail: c.detail, At: time.Now()}

	go c.loop()
	return c
}

// Events 返回状态事件流。UI 线程只从这里拿状态，不直接读网络层。
func (c *Controller) Events() <-chan Event { return c.events }

// State 返回当前状态与说明（并发安全）。
func (c *Controller) State() (State, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state, c.detail
}

// Start 启动代理。已经处于启动/运行状态时直接返回 nil。
// 该调用会阻塞到 TUN 与路由就绪（或失败），因此不要放在 UI 消息线程上调用。
func (c *Controller) Start(ctx context.Context) error {
	return c.call(command{kind: cmdStart, ctx: ctx})
}

// Stop 停止代理并同步清理路由、关闭网卡。
// 返回时路由表一定已经恢复，可以安全退出进程。
func (c *Controller) Stop() error {
	return c.call(command{kind: cmdStop})
}

// Close 停止代理并关闭事件通道与命令协程。进程退出前调用一次。
func (c *Controller) Close() {
	reply := make(chan error, 1)
	select {
	case c.cmds <- command{kind: cmdClose, reply: reply}:
	case <-c.done:
		return
	}
	select {
	case <-reply:
	case <-c.done:
	}
	<-c.done
}

func (c *Controller) call(cu command) error {
	cu.reply = make(chan error, 1)
	select {
	case c.cmds <- cu:
	case <-c.done:
		return errors.New("控制器已关闭")
	}
	return <-cu.reply
}

// loop 串行处理命令与状态机通知。所有路由增删最终都发生在这个协程里。
func (c *Controller) loop() {
	defer close(c.done)

	for {
		// 每一轮都重新读取会话：降级策略可能在本轮把它关掉。
		var (
			changes <-chan Change
			sessEnd <-chan struct{}
			watch   <-chan time.Time
		)
		if c.sess != nil {
			changes = c.sess.changes
			sessEnd = c.sess.machineDone
			watch = time.After(10 * time.Second)
		}

		select {
		case cu := <-c.cmds:
			switch cu.kind {
			case cmdStart:
				err := c.start(cu.ctx)
				cu.reply <- err
			case cmdStop:
				c.stop()
				cu.reply <- nil
			case cmdClose:
				c.stop()
				cu.reply <- nil
				close(c.events)
				return
			}
		case ch := <-changes:
			c.handleChange(ch)
		case <-sessEnd:
			// 状态机自己退出了（父 context 被取消等），这里兜底清理。
			c.stop()
		case <-watch:
			c.watchUpstream()
		}
	}
}

// start 探测代理并装配一次会话。阻塞执行。
func (c *Controller) start(ctx context.Context) error {
	if c.sess != nil {
		// 已经在运行：重复点击"启动"是幂等的。
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	c.emit(StateStarting, "正在探测本地代理并创建 TUN…", nil, "")
	if c.log != nil {
		c.log.Infof("启动: 探测代理并装配 TUN…")
	}

	s, err := newSession(ctx, c.cfg)
	if err != nil {
		// 代理不可用属于"可等待恢复"的失败：降级用红色，
		// 建网卡/权限之类的失败用黄色（中间警告）。
		st, detail := StateError, "启动失败："+err.Error()
		if c.everRunning && errors.Is(err, ErrProxyUnavailable) {
			st, detail = StateDegraded, "代理仍不可用，保持直连，等待恢复"
		}
		c.emit(st, detail, err, "")
		return err
	}

	c.sess = s
	c.refreshBaseline()
	if c.log != nil {
		c.log.Infof("启动: 会话已就绪（代理 %s）", s.proxyDesc())
	}
	// 建 TUN 前的体检没过：状态机暂时不会劫持，先按降级显示，
	// 等它第一次 Activate 成功再切绿。
	if s.initialHealthErr != nil {
		c.emit(StateDegraded, "代理当前不可用，已以直连模式运行", s.initialHealthErr, s.proxyDesc())
	}
	return nil
}

// stop 阻塞清理当前会话，并对外发出"已停止"事件。
func (c *Controller) stop() {
	s := c.sess
	c.sess = nil
	c.hijacked = false
	c.baseline = nil
	c.lastProbe = make(map[uint16]time.Time)
	if s == nil {
		return
	}

	c.emit(StateStopped, "正在清理路由与虚拟网卡…", nil, s.proxyDesc())
	s.close()
	c.emit(StateStopped, "已停止，流量恢复直连", nil, "")
}

// teardown 只清理、不发"已停止"事件。
//
// 降级时用它：对外要维持"降级（红点）"而不是"已停止"，
// 否则托盘会因为收到 Stopped 而取消自动重试。
func (c *Controller) teardown() {
	s := c.sess
	c.sess = nil
	c.hijacked = false
	c.baseline = nil
	c.lastProbe = make(map[uint16]time.Time)
	if s == nil {
		return
	}
	s.close()
}

// handleChange 把状态机的模式切换翻译成托盘能懂的状态。
func (c *Controller) handleChange(ch Change) {
	switch {
	case ch.Mode == ModeHijacked:
		c.hijacked = true
		c.everRunning = true
		c.emit(StateRunning, "TUN 运行中，流量正被劫持转发", nil, c.proxyDesc())

	case ch.Degraded:
		c.hijacked = false
		c.emit(StateDegraded, "代理失效，已自动降级为直连", ch.Err, c.proxyDesc())
		if c.cfg.TeardownOnDegrade && c.sess != nil {
			if c.log != nil {
				c.log.Warnf("降级策略：关闭 TUN 并撤回路由，等待代理恢复后重建")
			}
			c.teardown()
			c.emit(StateDegraded, "TUN 已关闭，当前直连；等待代理恢复", ch.Err, "")
		}

	case ch.Err != nil:
		// 想劫持但失败：路由写不进去、TUN 不可用、权限不足都属于这一类。
		c.emit(StateError, "开启流量劫持失败："+ch.Err.Error(), ch.Err, c.proxyDesc())
	}
}

// emit 投递状态事件。非阻塞：网络控制层永远不能等着 UI 消费。
func (c *Controller) emit(st State, detail string, err error, proxyDesc string) {
	ev := Event{State: st, Detail: detail, Err: err, Proxy: proxyDesc, At: time.Now()}
	c.mu.Lock()
	c.state, c.detail = st, detail
	c.mu.Unlock()

	if c.log != nil {
		c.log.Infof("状态: %s（%s）", st, detail)
	}

	select {
	case c.events <- ev:
	default:
		// 通道满说明 UI 卡住了。丢掉最旧的一条，保证最新状态一定能到达。
		select {
		case <-c.events:
		default:
		}
		select {
		case c.events <- ev:
		default:
		}
	}
}

// proxyDesc 返回当前会话的代理描述。
func (c *Controller) proxyDesc() string {
	if c.sess == nil {
		return ""
	}
	return c.sess.proxyDesc()
}
