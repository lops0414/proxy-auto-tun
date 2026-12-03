//go:build windows

package platform

import (
	"os"
	"os/exec"
	"path/filepath"
)

// LogDir 返回 pxt 的日志与运行时文件目录。
func LogDir() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "proxy-auto-tun")
}

// OpenLogs 在资源管理器中定位日志文件；找不到就打开日志目录。
func OpenLogs() error {
	dir := LogDir()
	_ = os.MkdirAll(dir, 0o755)

	for _, name := range []string{"tray.log", "singbox.log"} {
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); err == nil {
			return exec.Command("explorer.exe", "/select,"+path).Start()
		}
	}
	return exec.Command("explorer.exe", dir).Start()
}
