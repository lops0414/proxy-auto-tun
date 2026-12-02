// Package lifecycle 统一管理后台协程的"生老病死"。
//
// 设计目标只有三条：
//  1. 所有后台协程共享同一个 context，取消即全体收到通知；
//  2. 所有后台协程都登记在 WaitGroup 上，退出时必须等到它们真的返回；
//  3. 每个协程有名字，关闭超时能准确报出"谁没退"，而不是靠猜。
//
// 这套约束是为了避免这类网络工具最常见的两种事故：
// 主流程 return 了但健康检查协程还在跑（继续改路由表），
// 或者 io.Copy 的协程卡在 socket 上导致进程无法退出。
package app

import (
	"context"
	"proxy-auto-tun/platform"
	"runtime"
	"sync"
	"time"
)

// Group 协程组。零值不可用，必须用 New 构造。
type Group struct {
	ctx    context.Context
	cancel context.CancelFunc
	log    *platform.Logger

	wg sync.WaitGroup

	mu      sync.Mutex
	running map[string]struct{}
}

// New 基于 parent 派生一个可取消的协程组。
// log 可以为 nil（例如单元测试里不需要日志）。
func NewLifecycleGroup(parent context.Context, log *platform.Logger) *Group {
	ctx, cancel := context.WithCancel(parent)
	return &Group{
		ctx:     ctx,
		cancel:  cancel,
		log:     log,
		running: make(map[string]struct{}),
	}
}

// Context 返回组内共享的 context。传给所有需要感知退出的函数。
func (g *Group) Context() context.Context { return g.ctx }

// Cancel 只发取消信号，不等待。适合在信号处理里调用。
func (g *Group) Cancel() { g.cancel() }

// Go 启动一个受管协程。fn 返回即视为该协程结束。
//
// 注意：这里 recover 了 panic。数据面里一个畸形报文绝不该让整个进程
// 挂掉——代理失效时用户至少要还能上网，这是本工具的核心承诺。
func (g *Group) Go(name string, fn func(ctx context.Context)) {
	g.mu.Lock()
	g.running[name] = struct{}{}
	g.mu.Unlock()

	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				if g.log != nil {
					g.log.Errorf("协程 %s panic: %v", name, r)
				}
			}
			g.mu.Lock()
			delete(g.running, name)
			g.mu.Unlock()
		}()
		fn(g.ctx)
	}()
}

// Wait 阻塞直到所有受管协程返回。调用前应先 Cancel，否则会一直等。
func (g *Group) Wait() { g.wg.Wait() }

// Shutdown 取消并等待，最多阻塞 timeout。
//
// 返回值是"超时后仍未退出"的协程名列表：正常情况下必须是空切片。
// 空即证明 0 协程阻塞；非空时调用方可以直接把名字打进日志定位。
func (g *Group) Shutdown(timeout time.Duration) []string {
	g.cancel()

	done := make(chan struct{})
	go func() {
		g.wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-done:
		return nil
	case <-timer.C:
		g.mu.Lock()
		defer g.mu.Unlock()
		leaked := make([]string, 0, len(g.running))
		for name := range g.running {
			leaked = append(leaked, name)
		}
		return leaked
	}
}

// Leaked 返回当前仍在运行的协程名（用于退出前的自检日志）。
func (g *Group) Leaked() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]string, 0, len(g.running))
	for name := range g.running {
		out = append(out, name)
	}
	return out
}

// NumGoroutine 暴露给调用方做"退出前后协程数对比"。
func NumGoroutine() int { return runtime.NumGoroutine() }
