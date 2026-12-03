//go:build !windows

package platform

import (
	"errors"
	"os"
	"path/filepath"
)

func LogDir() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "proxy-auto-tun")
}

func OpenLogs() error {
	return errors.New("查看日志仅支持 Windows")
}
