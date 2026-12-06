package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// AdapterValue 是某个工具当前/原始配置的快照。
// key 是配置项名，value 为空表示该项不存在。
type AdapterValue map[string]string

// Adapter 管理一个宿主工具的代理配置。
type Adapter interface {
	Name() string
	Snapshot() (AdapterValue, error)
	Apply(proxyURL string) error
	Restore(original AdapterValue) error
}

func runCommand(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func commandExists(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func gitAdapter() Adapter {
	if !commandExists("git") {
		return nil
	}
	keys := []string{"http.proxy", "https.proxy"}
	return &configCommandAdapter{
		name: "git",
		get: func(key string) (string, error) {
			out, err := runCommand("git", "config", "--global", "--get", key)
			if err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
					return "", nil
				}
				if out == "" {
					return "", nil
				}
				return "", err
			}
			return out, nil
		},
		set: func(key, value string) error {
			_, err := runCommand("git", "config", "--global", key, value)
			return err
		},
		unset: func(key string) error {
			_, err := runCommand("git", "config", "--global", "--unset", key)
			if err != nil {
				// git 的 unset 在键不存在时返回非零；没有输出即可视为处理完。
				return nil
			}
			return nil
		},
		keys: keys,
	}
}

func pipAdapter() Adapter {
	python := ""
	for _, name := range []string{"python", "python3", "py"} {
		if commandExists(name) {
			python = name
			break
		}
	}
	if python == "" {
		return nil
	}
	return &configCommandAdapter{
		name: "pip",
		get: func(key string) (string, error) {
			out, err := runCommand(python, "-m", "pip", "config", "get", key)
			if err != nil {
				return "", nil
			}
			return out, nil
		},
		set: func(key, value string) error {
			_, err := runCommand(python, "-m", "pip", "config", "set", key, value)
			return err
		},
		unset: func(key string) error {
			_, _ = runCommand(python, "-m", "pip", "config", "unset", key)
			return nil
		},
		keys: []string{"global.proxy"},
	}
}

func npmAdapter() Adapter {
	npm := ""
	for _, name := range []string{"npm.cmd", "npm"} {
		if commandExists(name) {
			npm = name
			break
		}
	}
	if npm == "" {
		return nil
	}
	return &configCommandAdapter{
		name: "npm",
		get: func(key string) (string, error) {
			out, err := runCommand(npm, "config", "get", key)
			if err != nil || out == "null" {
				return "", nil
			}
			return out, nil
		},
		set: func(key, value string) error {
			_, err := runCommand(npm, "config", "set", key, value)
			return err
		},
		unset: func(key string) error {
			_, _ = runCommand(npm, "config", "delete", key)
			return nil
		},
		keys: []string{"proxy", "https-proxy"},
	}
}

// configCommandAdapter 用命令读写 git/pip/npm 配置。
type configCommandAdapter struct {
	name  string
	keys  []string
	get   func(string) (string, error)
	set   func(string, string) error
	unset func(string) error
}

func (a *configCommandAdapter) Name() string { return a.name }

func (a *configCommandAdapter) Snapshot() (AdapterValue, error) {
	v := AdapterValue{}
	for _, k := range a.keys {
		got, err := a.get(k)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", a.name, k, err)
		}
		v[k] = got
	}
	return v, nil
}

func (a *configCommandAdapter) Apply(proxyURL string) error {
	for _, k := range a.keys {
		if err := a.set(k, proxyURL); err != nil {
			return fmt.Errorf("%s %s: %w", a.name, k, err)
		}
	}
	return nil
}

func (a *configCommandAdapter) Restore(original AdapterValue) error {
	for _, k := range a.keys {
		if v := original[k]; v != "" {
			if err := a.set(k, v); err != nil {
				return err
			}
		} else if err := a.unset(k); err != nil {
			return err
		}
	}
	return nil
}

// availableAdapters 返回本机实际可用的适配器；缺失的工具只记日志，不阻塞其它工具。
func availableAdapters() []Adapter {
	out := []Adapter{}
	if a := gitAdapter(); a != nil {
		out = append(out, a)
	}
	if a := pipAdapter(); a != nil {
		out = append(out, a)
	}
	if a := npmAdapter(); a != nil {
		out = append(out, a)
	}
	if a := envAdapter(); a != nil {
		out = append(out, a)
	}
	return out
}

func hostStatePath() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	return strings.TrimRight(base, `\ /`) + `\proxy-auto-tun\host-proxy-state.json`
}
