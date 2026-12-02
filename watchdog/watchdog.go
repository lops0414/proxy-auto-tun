// Package watchdog 解决"进程被强杀 / 崩溃后路由残留"的问题。
//
// 思路：主进程启动时 fork 一个同程序的守护子进程，两者之间用 stdin 管道
// 相连。子进程阻塞在管道读取上：
//
//	主进程正常退出 -> 写入 "done" -> 子进程安静退出，不做任何清理
//	主进程崩溃/被杀 -> 管道 EOF   -> 子进程立即清理 TUN 路由后退出
//
// 之所以用管道而不是轮询 PID，是因为管道关闭由内核保证，主进程无论
// 怎么死（包括 Task Manager 结束进程），读端都会立刻拿到 EOF。
package watchdog

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"proxy-auto-tun/route"
	"proxy-auto-tun/wlog"
)

// FlagName 触发"守护子进程模式"的命令行参数名。
const FlagName = "watchdog"

const doneToken = "done"

// Guard 主进程侧持有的看门狗句柄。
type Guard struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	log   *wlog.Logger
	once  sync.Once
}

// Spawn 启动看门狗子进程。
func Spawn(tunName string, log *wlog.Logger) (*Guard, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("watchdog: 无法获取自身路径: %w", err)
	}

	cmd := exec.Command(exe, "--"+FlagName+"="+tunName)
	cmd.Stdout = nil
	cmd.Stderr = nil
	hideWindow(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("watchdog: 创建管道失败: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("watchdog: 启动子进程失败: %w", err)
	}

	// 子进程不需要主进程回收，这里单独等待，避免僵尸。
	go func() {
		_ = cmd.Wait()
	}()

	if log != nil {
		log.Infof("看门狗: 已启动 (pid=%d, tun=%s)", cmd.Process.Pid, tunName)
	}
	return &Guard{cmd: cmd, stdin: stdin, log: log}, nil
}

// Release 通知看门狗"这是正常退出"，随后关闭管道。
func (g *Guard) Release() {
	if g == nil {
		return
	}
	g.once.Do(func() {
		_, _ = g.stdin.Write([]byte(doneToken + "\n"))
		_ = g.stdin.Close()
	})
}

// RunChild 在子进程侧运行，返回进程退出码。
func RunChild(tunName string) int {
	// 父进程还没写完就直接关闭了管道，说明是非正常退出。
	reader := bufio.NewReader(os.Stdin)
	line, _ := reader.ReadString('\n')
	if strings.TrimSpace(line) == doneToken {
		return 0
	}

	cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- route.CleanupTunInterface(tunName) }()

	select {
	case err := <-done:
		if err != nil {
			fmt.Fprintf(os.Stderr, "watchdog: 清理 %s 失败: %v\n", tunName, err)
			return 1
		}
	case <-cleanupCtx.Done():
		fmt.Fprintf(os.Stderr, "watchdog: 清理 %s 超时\n", tunName)
		return 1
	}

	// 顺带把残留的 /1 路由也删掉（部分平台 CleanupTunInterface 已覆盖）。
	_ = route.CleanupTunInterface(tunName)
	fmt.Fprintf(os.Stderr, "watchdog: 主进程异常退出，已清理 %s 的路由\n", tunName)
	return 1
}
