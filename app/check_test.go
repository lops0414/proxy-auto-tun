package app

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"proxy-auto-tun/proxy"
)

// directDialer 直连拨号器，用于在不依赖真实代理的情况下测试检查器逻辑。
type directDialer struct{}

func (directDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, network, address)
}
func (directDialer) DialUDP(ctx context.Context) (proxy.UDPConn, error) {
	return nil, proxy.ErrUDPUnsupported
}
func (directDialer) SupportsUDP() bool { return true }
func (directDialer) Describe() string  { return "direct" }

func TestCheckAllTargetsMustPass(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ok.Close()

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()

	c := NewChecker(directDialer{}, 2*time.Second, ok.URL)
	if err := c.Check(context.Background()); err != nil {
		t.Fatalf("expect pass, got %v", err)
	}

	c = NewChecker(directDialer{}, 2*time.Second, ok.URL, bad.URL)
	if err := c.Check(context.Background()); err == nil {
		t.Fatal("5xx target should fail the check")
	}
}

func TestCheckDetectsDeadEndpoint(t *testing.T) {
	// 拿一个必然关闭的端口。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	c := NewChecker(directDialer{}, 500*time.Millisecond, "http://"+addr+"/")
	if err := c.Check(context.Background()); err == nil {
		t.Fatal("expect error for closed port")
	}
}
