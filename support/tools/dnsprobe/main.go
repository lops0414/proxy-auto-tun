//go:build ignore

// dnsprobe 诊断本地代理对 DNS 的支持情况：
//
//  1. SOCKS5/HTTP CONNECT 到 1.1.1.1:53（DNS-over-TCP）
//
//  2. SOCKS5 UDP ASSOCIATE 到 1.1.1.1:53
//
//  3. HTTPS DoH (1.1.1.1/dns-query) 经代理
//
//     go run tools/dnsprobe/main.go
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"

	"proxy-auto-tun/proxy"
)

func buildQuery(name string) []byte {
	msg := make([]byte, 12)
	binary.BigEndian.PutUint16(msg[0:2], 0x1234)
	binary.BigEndian.PutUint16(msg[2:4], 0x0100)
	binary.BigEndian.PutUint16(msg[4:6], 1)
	for _, label := range bytes.Split([]byte(name), []byte(".")) {
		msg = append(msg, byte(len(label)))
		msg = append(msg, label...)
	}
	msg = append(msg, 0, 0, 1, 0, 1)
	return msg
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	px, err := proxy.Probe(ctx, "127.0.0.1:57777", 5*time.Second, "", "")
	if err != nil {
		fmt.Println("探测代理失败:", err)
		return
	}
	fmt.Println("代理:", px.Describe(), "UDP:", px.SupportsUDP())

	query := buildQuery("www.google.com")

	// 1) DNS-over-TCP 经代理
	if conn, err := px.DialContext(ctx, "tcp", "1.1.1.1:53"); err != nil {
		fmt.Println("TCP53 经代理失败:", err)
	} else {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		msg := make([]byte, 2+len(query))
		binary.BigEndian.PutUint16(msg[:2], uint16(len(query)))
		copy(msg[2:], query)
		_, _ = conn.Write(msg)
		var head [2]byte
		if _, err := io.ReadFull(conn, head[:]); err != nil {
			fmt.Println("TCP53 读长度失败:", err)
		} else {
			n := int(binary.BigEndian.Uint16(head[:]))
			resp := make([]byte, n)
			if _, err := io.ReadFull(conn, resp); err != nil {
				fmt.Println("TCP53 读响应失败:", err)
			} else {
				fmt.Println("TCP53 经代理成功, 响应", len(resp), "字节")
			}
		}
		_ = conn.Close()
	}

	// 2) DNS-over-UDP 经 SOCKS5
	if px.SupportsUDP() {
		if u, err := px.DialUDP(ctx); err != nil {
			fmt.Println("UDP53 关联失败:", err)
		} else {
			_ = u.SetReadDeadline(time.Now().Add(5 * time.Second))
			if err := u.WriteTo(query, netip.MustParseAddrPort("1.1.1.1:53")); err != nil {
				fmt.Println("UDP53 写失败:", err)
			} else {
				buf := make([]byte, 4096)
				if n, from, err := u.ReadFrom(buf); err != nil {
					fmt.Println("UDP53 读失败:", err)
				} else {
					fmt.Println("UDP53 经代理成功, 响应", n, "字节, from", from)
				}
			}
			_ = u.Close()
		}
	}

	// 3) DoH 经代理
	client := &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return px.DialContext(ctx, network, addr)
			},
			ForceAttemptHTTP2: false,
		},
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://1.1.1.1/dns-query", bytes.NewReader(query))
	req.Header.Set("Content-Type", "application/dns-message")
	req.Header.Set("Accept", "application/dns-message")
	if resp, err := client.Do(req); err != nil {
		fmt.Println("DoH 经代理失败:", err)
	} else {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		fmt.Println("DoH 经代理成功, HTTP", resp.StatusCode, "响应", len(body), "字节")
	}
}
