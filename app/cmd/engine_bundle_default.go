package main

import (
	"os"
	"path/filepath"
	"strings"
)

const bundledEngineVersion = "1.13.21"

// bundledEngineSpec 在没有 engine.json 时，把内嵌引擎释放到用户目录并返回默认配置。
// 发布版只分发一个 pxt.exe，首次启动时自动落盘 sing-box.exe。
func bundledEngineSpec() (*engineSpec, bool) {
	if len(embeddedEngine) == 0 {
		return nil, false
	}

	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "proxy-auto-tun", "engine")
	exe := filepath.Join(dir, "sing-box.exe")
	verFile := filepath.Join(dir, "VERSION")

	if data, err := os.ReadFile(verFile); err == nil && strings.TrimSpace(string(data)) == bundledEngineVersion {
		if fi, serr := os.Stat(exe); serr == nil && fi.Size() == int64(len(embeddedEngine)) {
			return defaultSpec(exe), true
		}
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, false
	}
	if err := os.WriteFile(exe, embeddedEngine, 0o755); err != nil {
		return nil, false
	}
	_ = os.WriteFile(verFile, []byte(bundledEngineVersion+"\n"), 0o644)
	return defaultSpec(exe), true
}

func defaultSpec(exe string) *engineSpec {
	logPath := filepath.Join(filepath.Dir(engineSpecPath()), "singbox.log")
	return &engineSpec{
		Engine:   "singbox",
		Exe:      exe,
		Generate: true,
		Stack:    "gvisor",
		Log:      logPath,
	}
}
