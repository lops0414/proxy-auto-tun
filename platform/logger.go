// Package wlog 提供一个极简的带级别日志器。
//
// 它同时实现了 sing-box 的 logger.Logger 接口（Trace/Debug/...
// 变参版本），因此可以直接传给 sing-tun，无需额外适配层。
package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Level 日志级别。
type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
)

// Logger 并发安全的日志器。
type Logger struct {
	mu    sync.Mutex
	level Level
	out   *os.File
}

// New 创建日志器。
func NewLogger(level Level) *Logger {
	return &Logger{level: level, out: os.Stdout}
}

// NewFile 把日志写到文件。提权后的进程在独立控制台里，
// 没有这个入口就只能靠猜它到底跑到哪一步了。
func NewFileLogger(level Level, path string) (*Logger, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("创建日志目录 %s 失败: %w", dir, err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, fmt.Errorf("打开日志文件 %s 失败: %w", path, err)
	}
	return &Logger{level: level, out: f}, nil
}

// SetLevel 调整输出级别。
func (l *Logger) SetLevel(level Level) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.level = level
}

func (l *Logger) output(lv Level, tag, msg string) {
	if l == nil || lv < l.level {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(l.out, "%s [%s] %s\n", time.Now().Format("15:04:05.000"), tag, msg)
}

// Debugf 调试日志。
func (l *Logger) Debugf(format string, args ...any) {
	l.output(LevelDebug, "DBG", fmt.Sprintf(format, args...))
}

// Infof 普通日志。
func (l *Logger) Infof(format string, args ...any) {
	l.output(LevelInfo, "INF", fmt.Sprintf(format, args...))
}

// Warnf 警告日志。
func (l *Logger) Warnf(format string, args ...any) {
	l.output(LevelWarn, "WRN", fmt.Sprintf(format, args...))
}

// Errorf 错误日志。
func (l *Logger) Errorf(format string, args ...any) {
	l.output(LevelError, "ERR", fmt.Sprintf(format, args...))
}

// 以下方法让 *Logger 满足 sing/common/logger.Logger。
func (l *Logger) Trace(args ...any) { l.output(LevelDebug, "TRC", fmt.Sprint(args...)) }
func (l *Logger) Debug(args ...any) { l.output(LevelDebug, "DBG", fmt.Sprint(args...)) }
func (l *Logger) Info(args ...any)  { l.output(LevelInfo, "INF", fmt.Sprint(args...)) }
func (l *Logger) Warn(args ...any)  { l.output(LevelWarn, "WRN", fmt.Sprint(args...)) }
func (l *Logger) Error(args ...any) { l.output(LevelError, "ERR", fmt.Sprint(args...)) }
func (l *Logger) Fatal(args ...any) {
	l.output(LevelError, "FTL", fmt.Sprint(args...))
	os.Exit(1)
}
func (l *Logger) Panic(args ...any) { panic(fmt.Sprint(args...)) }
