package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"proxy-auto-tun/app"
	"proxy-auto-tun/netstack"
	"proxy-auto-tun/platform"
	"proxy-auto-tun/proxy"
	"proxy-auto-tun/ui"
)

// engineSpec 是“用外部引擎替代内置 TUN”的实验开关。
//
// 文件位置：%LOCALAPPDATA%\proxy-auto-tun\engine.json
//
//	{"engine":"singbox","exe":"C:\\...\\sing-box.exe","args":["run","-c","C:\\...\\config.json"],"log":"..."}
//
// pxt 由计划任务以高权限启动时读取它；存在则作为 supervisor 拉起 sing-box，
// 不存在则走原来的内置 TUN。切换只改这个文件，不需要再提权。
type engineSpec struct {
	Engine   string   `json:"engine"`
	Exe      string   `json:"exe"`
	Args     []string `json:"args"`
	Log      string   `json:"log"`
	Generate bool     `json:"generate"`
	Stack    string   `json:"stack"`
}

func engineSpecPath() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "proxy-auto-tun", "engine.json")
}

func loadEngineSpec() (*engineSpec, bool) {
	data, err := os.ReadFile(engineSpecPath())
	if err != nil {
		return nil, false
	}
	var spec engineSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil, false
	}
	if spec.Engine != "singbox" || spec.Exe == "" {
		return nil, false
	}
	if !spec.Generate && len(spec.Args) == 0 {
		return nil, false
	}
	// 只允许 sing-box.exe，避免这个文件变成任意提权执行入口。
	if filepath.Base(spec.Exe) != "sing-box.exe" {
		return nil, false
	}
	if _, err := os.Stat(spec.Exe); err != nil {
		return nil, false
	}
	if spec.Log == "" {
		spec.Log = filepath.Join(filepath.Dir(engineSpecPath()), "singbox.log")
	}
	return &spec, true
}

// engineDetect 运行时重新探测上游与本地网络。
type engineDetect func() (*proxy.Proxy, *netstack.Snapshot, error)

// runEngineSupervisor 以高权限拉起 sing-box，并通过本地 IPC / 托盘控制。
//
// 运行中每 5 秒检查当前上游端口；端口失效就重新扫描，
// 发现新端口/协议后自动重启数据面，不需要重启 pxt。
// 托盘可以停止/启动数据面，但 supervisor 本身常驻。
func runEngineSupervisor(spec *engineSpec, px *proxy.Proxy, snap *netstack.Snapshot, tunName string, mtu int, log *platform.Logger, detect engineDetect, showTray bool) error {
	_ = os.MkdirAll(filepath.Dir(spec.Log), 0o755)
	logFile, err := os.OpenFile(spec.Log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer logFile.Close()

	quit := make(chan struct{}, 1)
	startReq := make(chan struct{}, 1)
	stopReq := make(chan struct{}, 1)
	cs, err := app.StartControl(func() {
		select {
		case quit <- struct{}{}:
		default:
		}
	}, log)
	if err != nil {
		log.Warnf("控制口启动失败: %v", err)
	} else {
		defer cs.Close()
	}

	var (
		mu          sync.Mutex
		cmd         *exec.Cmd
		done        chan error
		current     = px
		currentSnap = snap
		running     atomic.Bool
	)

	start := func(px *proxy.Proxy, snap *netstack.Snapshot) error {
		args := spec.Args
		if spec.Generate {
			if px == nil {
				return fmt.Errorf("引擎配置生成失败: 上游代理为空")
			}
			cfgPath, cerr := writeFakeIPConfig(px, snap, tunName, mtu, spec.Stack)
			if cerr != nil {
				return cerr
			}
			args = []string{"run", "-c", cfgPath}
			log.Infof("已生成 fake-IP 引擎配置: %s（上游 %s）", cfgPath, px.Describe())
		}

		c := exec.Command(spec.Exe, args...)
		hideCmd(c)
		c.Stdout = logFile
		c.Stderr = logFile
		if cerr := c.Start(); cerr != nil {
			return fmt.Errorf("启动 sing-box 失败: %w", cerr)
		}
		d := make(chan error, 1)
		mu.Lock()
		cmd = c
		done = d
		mu.Unlock()
		go func(c *exec.Cmd) { d <- c.Wait() }(c)
		running.Store(true)
		log.Infof("已启动 sing-box（pid=%d）: %s", c.Process.Pid, spec.Exe)
		return nil
	}

	stop := func() {
		mu.Lock()
		c, d := cmd, done
		cmd, done = nil, nil
		mu.Unlock()
		if c == nil {
			running.Store(false)
			return
		}
		running.Store(false)
		_ = c.Process.Kill()
		if d != nil {
			<-d
		}
		_ = netstack.CleanupTunInterface(tunName)
		log.Infof("已停止 sing-box 数据面")
	}

	if showTray {
		go ui.RunEngineTray(log,
			func() bool { return running.Load() },
			func() {
				select {
				case startReq <- struct{}{}:
				default:
				}
			},
			func() {
				select {
				case stopReq <- struct{}{}:
				default:
				}
			},
			func() {
				select {
				case quit <- struct{}{}:
				default:
				}
			},
		)
	}

	if err := start(px, snap); err != nil {
		return err
	}

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	failures := 0
	var lastScan time.Time

	for {
		mu.Lock()
		d := done
		mu.Unlock()

		select {
		case err := <-d:
			mu.Lock()
			cmd, done = nil, nil
			mu.Unlock()
			running.Store(false)
			if !showTray {
				return err
			}
			log.Warnf("sing-box 已退出: %v，2 秒后自动重启", err)
			time.AfterFunc(2*time.Second, func() {
				select {
				case startReq <- struct{}{}:
				default:
				}
			})
		case <-quit:
			stop()
			return nil
		case <-stopReq:
			stop()
		case <-startReq:
			if running.Load() {
				continue
			}
			np, ns := current, currentSnap
			if spec.Generate && detect != nil {
				p, s, derr := detect()
				if derr == nil && p != nil {
					np, ns = p, s
				}
			}
			if err := start(np, ns); err != nil {
				log.Warnf("手动启动数据面失败: %v", err)
				continue
			}
			current, currentSnap = np, ns
			failures = 0
		case <-ticker.C:
			if !running.Load() || !spec.Generate || detect == nil || current == nil {
				continue
			}
			// 只做 TCP 端口存活探测，不做 SOCKS/HTTP 握手，避免把
			// 瞬时握手失败误判成“上游消失”而触发全端口扫描。
			if tcpPortAlive(current.Addr()) {
				failures = 0
				continue
			}
			failures++
			if failures < 3 {
				continue
			}
			if !lastScan.IsZero() && time.Since(lastScan) < 60*time.Second {
				continue
			}
			lastScan = time.Now()
			log.Infof("上游端口连续 %d 次不可用，开始重新扫描", failures)

			newPx, newSnap, derr := detect()
			if derr != nil || newPx == nil {
				log.Warnf("当前上游不可用，重新探测失败: %v", derr)
				continue
			}
			if newPx.Addr() == current.Addr() && newPx.Protocol == current.Protocol {
				failures = 0
				continue
			}

			log.Infof("检测到上游变化: %s → %s，重启数据面", current.Describe(), newPx.Describe())
			stop()
			if err := start(newPx, newSnap); err != nil {
				return err
			}
			current, currentSnap = newPx, newSnap
		}
	}
}

// writeFakeIPConfig 根据运行时探测结果生成 sing-box fake-IP 配置。
//
// 关键点：上游是域名白名单代理，TUN 必须用 fake-IP 把域名保留下来，
// 不能把真实 IP 交给上游；本地 DNS 只用于 .lan/.local。
func writeFakeIPConfig(px *proxy.Proxy, snap *netstack.Snapshot, tunName string, mtu int, stack string) (string, error) {
	if mtu <= 0 {
		mtu = 1500
	}
	if tunName == "" {
		tunName = "pxtun0"
	}
	if stack == "" {
		stack = "gvisor"
	}

	localDNS := "1.1.1.1"
	if snap != nil {
		for _, a := range snap.DNS {
			if a.Is4() && !a.IsLoopback() && !a.IsUnspecified() {
				localDNS = a.String()
				break
			}
		}
		if localDNS == "1.1.1.1" && snap.Gateway().IsValid() {
			localDNS = snap.Gateway().String()
		}
	}

	proxyOut := map[string]any{
		"type":        "socks",
		"tag":         "proxy",
		"server":      px.Host,
		"server_port": px.Port,
		"version":     "5",
	}
	if px.Protocol == proxy.ProtocolHTTP {
		proxyOut["type"] = "http"
		delete(proxyOut, "version")
	}
	if px.Username != "" {
		proxyOut["username"] = px.Username
		proxyOut["password"] = px.Password
	}

	cfg := map[string]any{
		"log": map[string]any{"level": "warn", "timestamp": true},
		"dns": map[string]any{
			"servers": []any{
				map[string]any{"type": "udp", "tag": "local", "server": localDNS},
				map[string]any{"type": "fakeip", "tag": "fakeip", "inet4_range": "198.18.0.0/15"},
			},
			"rules": []any{
				map[string]any{"domain_suffix": []string{".lan", ".local"}, "server": "local"},
				map[string]any{"query_type": []string{"A", "AAAA"}, "server": "fakeip"},
			},
			"final":    "local",
			"strategy": "ipv4_only",
		},
		"inbounds": []any{
			map[string]any{
				"type":           "tun",
				"tag":            "tun-in",
				"interface_name": tunName,
				"mtu":            mtu,
				"address":        []string{"172.19.0.1/30"},
				"auto_route":     true,
				"strict_route":   true,
				"stack":          stack,
			},
		},
		"outbounds": []any{
			proxyOut,
			map[string]any{"type": "direct", "tag": "direct"},
		},
		"route": map[string]any{
			"rules": []any{
				map[string]any{"port": 53, "action": "hijack-dns"},
			},
			"final":                   "proxy",
			"auto_detect_interface":   true,
			"default_domain_resolver": "local",
		},
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", err
	}
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "proxy-auto-tun")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "engine.generated.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// tcpPortAlive 只检查端口是否还能建立 TCP 连接。
// 不做 SOCKS/HTTP 握手，避免瞬时握手失败触发全端口扫描。
func tcpPortAlive(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
