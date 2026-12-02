// Package control 提供 pxt 的本地控制口。
//
// 高权限进程（计划任务拉起的 pxt.exe）在 127.0.0.1 上监听一个随机端口，
// 把端口和一次性 token 写到 %LOCALAPPDATA%\\proxy-auto-tun\\control.json。
// 普通权限的调用方读取该文件后，用一条 JSON 命令请求退出/探活。
//
// 这样“启动”靠一次性安装的计划任务（schtasks /Run 不需要 UAC），
// “停止”靠这个 IPC，不需要再提权。
package app

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"proxy-auto-tun/platform"
	"sync"
	"time"
)

// ControlEndpoint 是 json 的内容。
type ControlEndpoint struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

// ControlServer 本地控制口。
type ControlServer struct {
	ln    net.Listener
	path  string
	token string
	log   *platform.Logger
	quit  func()
	once  sync.Once
}

func endpointPath() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "proxy-auto-tun", "control.json")
}

// Start 启动控制口。失败只记录警告，不影响主程序。
func StartControl(quit func(), log *platform.Logger) (*ControlServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		_ = ln.Close()
		return nil, err
	}
	s := &ControlServer{
		ln:    ln,
		path:  endpointPath(),
		token: hex.EncodeToString(raw[:]),
		log:   log,
		quit:  quit,
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		_ = ln.Close()
		return nil, err
	}
	ep := ControlEndpoint{Port: ln.Addr().(*net.TCPAddr).Port, Token: s.token, PID: os.Getpid()}
	data, _ := json.Marshal(ep)
	if err := os.WriteFile(s.path, data, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	go s.serve()
	return s, nil
}

func (s *ControlServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

type request struct {
	Token string `json:"token"`
	Cmd   string `json:"cmd"`
}

func (s *ControlServer) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	var req request
	dec := json.NewDecoder(io.LimitReader(conn, 4096))
	if err := dec.Decode(&req); err != nil {
		return
	}
	if req.Token != s.token {
		_, _ = io.WriteString(conn, `{"ok":false,"error":"bad token"}`+"\n")
		return
	}

	switch req.Cmd {
	case "ping":
		_, _ = fmt.Fprintf(conn, `{"ok":true,"pid":%d}`+"\n", os.Getpid())
	case "quit":
		_, _ = io.WriteString(conn, `{"ok":true}`+"\n")
		s.once.Do(func() {
			if s.log != nil {
				s.log.Infof("控制口收到退出请求")
			}
			go s.quit()
		})
	default:
		_, _ = io.WriteString(conn, `{"ok":false,"error":"unknown command"}`+"\n")
	}
}

// Close 关闭监听并删除 endpoint 文件。
func (s *ControlServer) Close() {
	if s == nil {
		return
	}
	_ = s.ln.Close()
	_ = os.Remove(s.path)
}
