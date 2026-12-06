package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"proxy-auto-tun/platform"
)

type adapterRecord struct {
	Original map[string]string `json:"original"`
	Applied  map[string]string `json:"applied"`
}

type hostProxyState struct {
	Provider string                   `json:"provider"`
	Adapters map[string]adapterRecord `json:"adapters"`
}

type hostManager struct {
	path     string
	adapters []Adapter
	log      *platform.Logger

	mu    sync.Mutex
	state hostProxyState
}

func newHostManager(path string, adapters []Adapter, log *platform.Logger) *hostManager {
	m := &hostManager{path: path, adapters: adapters, log: log}
	m.state = hostProxyState{Adapters: map[string]adapterRecord{}}
	return m
}

func (m *hostManager) adapter(name string) Adapter {
	for _, a := range m.adapters {
		if a.Name() == name {
			return a
		}
	}
	return nil
}

func (m *hostManager) load() {
	data, err := os.ReadFile(m.path)
	if err != nil {
		return
	}
	var st hostProxyState
	if err := json.Unmarshal(data, &st); err != nil {
		return
	}
	if st.Adapters == nil {
		st.Adapters = map[string]adapterRecord{}
	}
	m.state = st
}

func (m *hostManager) write() {
	_ = os.MkdirAll(filepath.Dir(m.path), 0o755)
	data, err := json.MarshalIndent(m.state, "", "  ")
	if err != nil {
		return
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, m.path)
}

func equalValue(current, applied map[string]string) bool {
	for k, v := range applied {
		if current[k] != v {
			return false
		}
	}
	return true
}

// Recover 清理上次异常退出留下的、仍由 pxt 拥有的配置。
func (m *hostManager) Recover() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.load()
	m.restoreLocked(true)
}

// Apply 把提供商 URL 写给所有可用适配器；已有配置若已被用户修改则不覆盖。
func (m *hostManager) Apply(proxyURL string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.Provider == proxyURL && len(m.state.Adapters) > 0 {
		return nil
	}

	m.load()
	blocked := map[string]bool{}
	if len(m.state.Adapters) > 0 && m.state.Provider != proxyURL {
		for name, rec := range m.state.Adapters {
			a := m.adapter(name)
			if a == nil {
				continue
			}
			current, err := a.Snapshot()
			if err != nil {
				blocked[name] = true
				continue
			}
			if !equalValue(current, rec.Applied) {
				// 用户改过，不再归 pxt 管理，也不覆盖新提供商。
				blocked[name] = true
				if m.log != nil {
					m.log.Warnf("hostproxy: %s 已被用户修改，保持用户值", name)
				}
				continue
			}
			_ = a.Restore(rec.Original)
		}
		m.state = hostProxyState{Adapters: map[string]adapterRecord{}}
		m.write()
	}

	records := map[string]adapterRecord{}
	for _, a := range m.adapters {
		if blocked[a.Name()] {
			continue
		}
		snap, err := a.Snapshot()
		if err != nil {
			if m.log != nil {
				m.log.Warnf("hostproxy: %s 快照失败，跳过: %v", a.Name(), err)
			}
			continue
		}
		applied := map[string]string{}
		for k := range snap {
			applied[k] = proxyURL
		}
		records[a.Name()] = adapterRecord{Original: snap, Applied: applied}
	}
	m.state = hostProxyState{Provider: proxyURL, Adapters: records}
	m.write() // 先落盘，崩溃后可恢复

	failed := false
	for _, a := range m.adapters {
		rec, ok := records[a.Name()]
		if !ok {
			continue
		}
		if err := a.Apply(proxyURL); err != nil {
			if m.log != nil {
				m.log.Errorf("hostproxy: %s 应用失败: %v", a.Name(), err)
			}
			failed = true
			break
		}
		if actual, snapErr := a.Snapshot(); snapErr == nil {
			rec.Applied = actual
			records[a.Name()] = rec
			m.state.Adapters[a.Name()] = rec
			m.write()
		}
		if m.log != nil {
			m.log.Infof("hostproxy: %s -> %s", a.Name(), proxyURL)
		}
	}
	if failed {
		m.restoreLocked(false)
		return errors.New("hostproxy: 应用工具代理失败，已回滚")
	}
	return nil
}

// Restore 只在当前值仍是 pxt 写入值时恢复；用户改过的保持不动。
func (m *hostManager) Restore() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.load()
	m.restoreLocked(false)
}

func (m *hostManager) restoreLocked(silent bool) {
	for name, rec := range m.state.Adapters {
		a := m.adapter(name)
		if a == nil {
			continue
		}
		current, err := a.Snapshot()
		if err != nil {
			if m.log != nil {
				m.log.Warnf("hostproxy: %s 读取失败，跳过恢复: %v", name, err)
			}
			continue
		}
		if !equalValue(current, rec.Applied) {
			if m.log != nil && !silent {
				m.log.Warnf("hostproxy: %s 已被用户修改，不覆盖", name)
			}
			continue
		}
		if err := a.Restore(rec.Original); err != nil {
			if m.log != nil {
				m.log.Errorf("hostproxy: %s 恢复失败: %v", name, err)
			}
			continue
		}
		if m.log != nil && !silent {
			m.log.Infof("hostproxy: %s 已恢复", name)
		}
	}
	m.state = hostProxyState{Adapters: map[string]adapterRecord{}}
	m.write()
}
