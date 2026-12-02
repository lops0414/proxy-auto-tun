package app

import (
	"context"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// TestShutdownStopsEveryone 验证取消后所有协程真的返回，而不是"发了信号就算"。
func TestShutdownStopsEveryone(t *testing.T) {
	g := NewLifecycleGroup(context.Background(), nil)

	const n = 64
	var exited atomic.Int32
	for i := 0; i < n; i++ {
		g.Go(fmt.Sprintf("worker-%d", i), func(ctx context.Context) {
			<-ctx.Done()
			exited.Add(1)
		})
	}

	// 先让协程进入阻塞态，确保测试的是"取消唤醒"而不是"还没启动"。
	waitFor(t, time.Second, func() bool { return len(g.Leaked()) == n })

	leaked := g.Shutdown(3 * time.Second)
	if len(leaked) != 0 {
		t.Fatalf("关闭后仍有协程未退出: %v", leaked)
	}
	if got := exited.Load(); got != n {
		t.Fatalf("只有 %d/%d 个协程收到取消", got, n)
	}
	if got := g.Leaked(); len(got) != 0 {
		t.Fatalf("登记表未清空: %v", got)
	}
}

// TestShutdownReportsStuckGoroutine 验证"卡死的协程会被点名"。
// 这是排查泄漏的关键能力：只报个数没用，要知道是谁。
func TestShutdownReportsStuckGoroutine(t *testing.T) {
	g := NewLifecycleGroup(context.Background(), nil)
	release := make(chan struct{})

	g.Go("stuck", func(ctx context.Context) {
		// 故意无视 ctx，模拟卡在 syscall 里拿不到取消信号的协程。
		<-release
	})
	waitFor(t, time.Second, func() bool { return len(g.Leaked()) == 1 })

	leaked := g.Shutdown(150 * time.Millisecond)
	if len(leaked) != 1 || leaked[0] != "stuck" {
		t.Fatalf("应报出 stuck，实际: %v", leaked)
	}

	close(release)
	waitFor(t, time.Second, func() bool { return len(g.Leaked()) == 0 })
}

// TestPanicIsContained 验证数据面协程 panic 不会带走整个进程。
func TestPanicIsContained(t *testing.T) {
	g := NewLifecycleGroup(context.Background(), nil)
	g.Go("boom", func(ctx context.Context) {
		panic("bad packet")
	})
	if leaked := g.Shutdown(2 * time.Second); len(leaked) != 0 {
		t.Fatalf("panic 后协程应正常结束，实际: %v", leaked)
	}
}

// TestNoGoroutineGrowth 是最接近"0 泄漏"断言的用例：
// 反复创建/关闭协程组，进程协程数不应随之增长。
func TestNoGoroutineGrowth(t *testing.T) {
	runtime.GC()
	base := runtime.NumGoroutine()

	for round := 0; round < 20; round++ {
		g := NewLifecycleGroup(context.Background(), nil)
		for i := 0; i < 8; i++ {
			g.Go("w", func(ctx context.Context) {
				select {
				case <-ctx.Done():
				case <-time.After(time.Second):
				}
			})
		}
		if leaked := g.Shutdown(2 * time.Second); len(leaked) != 0 {
			t.Fatalf("第 %d 轮泄漏: %v", round, leaked)
		}
	}

	waitFor(t, 2*time.Second, func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= base+2
	})
	if got := runtime.NumGoroutine(); got > base+2 {
		t.Fatalf("协程数增长: base=%d now=%d", base, got)
	}
}

// TestCancelBeforeGo 验证"先取消后启动"的协程也能立刻退出，不会永远阻塞。
func TestCancelBeforeGo(t *testing.T) {
	g := NewLifecycleGroup(context.Background(), nil)
	g.Cancel()

	ran := make(chan struct{})
	g.Go("late", func(ctx context.Context) {
		close(ran)
		<-ctx.Done()
	})

	select {
	case <-ran:
	case <-time.After(time.Second):
		t.Fatal("协程未启动")
	}
	if leaked := g.Shutdown(time.Second); len(leaked) != 0 {
		t.Fatalf("泄漏: %v", leaked)
	}
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待条件超时（%s）", d)
}
