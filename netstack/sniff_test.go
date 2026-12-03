package netstack

import (
	"crypto/tls"
	"net"
	"testing"
	"time"
)

func TestSniffHTTPHost(t *testing.T) {
	raw := []byte("GET / HTTP/1.1\r\nHost: Example.COM:443\r\nUser-Agent: x\r\n\r\n")
	if got := sniffDomain(raw); got != "example.com" {
		t.Fatalf("sniff=%q", got)
	}
}

func TestSniffTLSSNI(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	go func() {
		c := tls.Client(c1, &tls.Config{ServerName: "example.com", InsecureSkipVerify: true})
		_ = c.Handshake()
	}()

	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	n, err := c2.Read(buf)
	if err != nil || n == 0 {
		t.Fatalf("read hello: %v n=%d", err, n)
	}
	if got := sniffDomain(buf[:n]); got != "example.com" {
		t.Fatalf("sni=%q", got)
	}
}
