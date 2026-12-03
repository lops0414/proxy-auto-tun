package app

import (
	"encoding/json"
	"os"
	"path/filepath"

	"proxy-auto-tun/proxy"
)

type upstreamCache struct {
	Addr string `json:"addr"`
}

func upstreamCachePath() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "proxy-auto-tun", "upstream.json")
}

func loadUpstreamCache() (string, bool) {
	data, err := os.ReadFile(upstreamCachePath())
	if err != nil {
		return "", false
	}
	var c upstreamCache
	if err := json.Unmarshal(data, &c); err != nil || c.Addr == "" {
		return "", false
	}
	return c.Addr, true
}

func saveUpstreamCache(px *proxy.Proxy) {
	if px == nil {
		return
	}
	data, err := json.Marshal(upstreamCache{Addr: px.Addr()})
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(upstreamCachePath()), 0o755)
	_ = os.WriteFile(upstreamCachePath(), data, 0o644)
}
