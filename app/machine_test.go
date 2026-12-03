package app

import (
	"errors"
	"net/netip"
	"proxy-auto-tun/netstack"
	"testing"
)

// fakeRoutes 记录路由操作，用来验证状态机在什么时机真正改路由表。
type fakeRoutes struct {
	activated   int
	deactivated int
}

func (f *fakeRoutes) Activate() error                     { f.activated++; return nil }
func (f *fakeRoutes) Deactivate() error                   { f.deactivated++; return nil }
func (f *fakeRoutes) AddTunRoute(netip.Prefix) error      { return nil }
func (f *fakeRoutes) AddExclude(netip.Addr) error         { return nil }
func (f *fakeRoutes) AddExcludePrefix(netip.Prefix) error { return nil }
func (f *fakeRoutes) Close() error                        { return f.Deactivate() }
func (f *fakeRoutes) Describe() string                    { return "fake" }

var _ netstack.RouteManager = (*fakeRoutes)(nil)

// 状态机的通知语义：直连且持续失败要通知一次降级；恢复后只通知一次 Running。
func TestMachineChangeNotifications(t *testing.T) {
	changes := make(chan Change, 8)
	routes := &fakeRoutes{}
	m := NewMachine(MachineConfig{
		Routes:        routes,
		FailThreshold: 2,
		OnChange:      func(c Change) { changes <- c },
	})

	probeErr := errors.New("probe failed")

	// 1) 连续两次失败：直连状态下也要通知一次降级。
	m.apply(Status{Healthy: false, Err: probeErr})
	m.apply(Status{Healthy: false, Err: probeErr})
	select {
	case c := <-changes:
		if !c.Degraded || c.Mode != ModeDirect || c.Err == nil {
			t.Fatalf("期望降级通知，得到 %+v", c)
		}
	default:
		t.Fatal("连续失败达到阈值后应发出降级通知")
	}

	// 2) 继续失败不应重复刷屏。
	m.apply(Status{Healthy: false, Err: probeErr})
	select {
	case c := <-changes:
		t.Fatalf("不应重复通知: %+v", c)
	default:
	}

	// 3) 恢复健康：切到劫持模式并通知 Running。
	m.apply(Status{Healthy: true})
	select {
	case c := <-changes:
		if c.Mode != ModeHijacked || c.Degraded || c.Err != nil {
			t.Fatalf("期望劫持通知，得到 %+v", c)
		}
	default:
		t.Fatal("健康后应通知进入劫持模式")
	}
	if routes.activated != 1 {
		t.Fatalf("Activate 调用次数 = %d, 期望 1", routes.activated)
	}

	// 4) 再连续失败：撤回劫持并通知降级。
	m.apply(Status{Healthy: false, Err: probeErr})
	m.apply(Status{Healthy: false, Err: probeErr})
	select {
	case c := <-changes:
		if !c.Degraded || c.Mode != ModeDirect {
			t.Fatalf("期望撤销劫持的降级通知，得到 %+v", c)
		}
	default:
		t.Fatal("劫持状态下连续失败应通知降级")
	}
	if routes.deactivated != 1 {
		t.Fatalf("Deactivate 调用次数 = %d, 期望 1", routes.deactivated)
	}

	// 5) 恢复后再次劫持。
	m.apply(Status{Healthy: true})
	select {
	case c := <-changes:
		if c.Mode != ModeHijacked {
			t.Fatalf("期望重新劫持，得到 %+v", c)
		}
	default:
		t.Fatal("恢复后应再次通知劫持")
	}
}
