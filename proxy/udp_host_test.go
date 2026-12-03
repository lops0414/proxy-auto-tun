package proxy

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

func TestSocks5UDPWriteToHost(t *testing.T) {
	srv, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client, err := net.DialUDP("udp", nil, srv.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	c := &socks5UDPConn{sock: client}
	if err := c.WriteToHost([]byte("ping"), "example.com", 443); err != nil {
		t.Fatal(err)
	}
	_ = srv.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 256)
	n, _, err := srv.ReadFromUDP(buf)
	if err != nil {
		t.Fatal(err)
	}
	packet := buf[:n]
	if len(packet) < 7 || packet[0] != 0 || packet[1] != 0 || packet[2] != 0 || packet[3] != 0x03 {
		t.Fatalf("bad header: %x", packet)
	}
	nameLen := int(packet[4])
	if len(packet) < 5+nameLen+2+4 {
		t.Fatalf("short packet: %x", packet)
	}
	if got := string(packet[5 : 5+nameLen]); got != "example.com" {
		t.Fatalf("host=%q", got)
	}
	if !bytes.Equal(packet[5+nameLen+2:], []byte("ping")) {
		t.Fatalf("payload=%q", packet[5+nameLen+2:])
	}
	if port := binary.BigEndian.Uint16(packet[5+nameLen : 5+nameLen+2]); port != 443 {
		t.Fatalf("port=%d", port)
	}
}
