package netstack

import (
	"bytes"
	"net/netip"
	"strings"
)

// sniffDomain 从 TCP 首包提取 TLS SNI 或 HTTP Host。
// 用于在系统 DNS 返回真实 IP 时，仍把域名交给上游白名单。
func sniffDomain(b []byte) string {
	if len(b) >= 6 && b[0] == 0x16 {
		return tlsSNI(b)
	}
	return httpHost(b)
}

func tlsSNI(b []byte) string {
	if len(b) < 9 || b[5] != 0x01 { // handshake ClientHello
		return ""
	}
	recLen := int(b[3])<<8 | int(b[4])
	end := 5 + recLen
	if end > len(b) {
		end = len(b)
	}
	p := 11 // record(5) + handshake type/len(3) + client version(2)

	if p+32 > end {
		return ""
	}
	p += 32 // random
	if p >= end {
		return ""
	}
	sidLen := int(b[p])
	p++
	if p+sidLen > end {
		return ""
	}
	p += sidLen
	if p+2 > end {
		return ""
	}
	csLen := int(b[p])<<8 | int(b[p+1])
	p += 2 + csLen
	if p >= end {
		return ""
	}
	compLen := int(b[p])
	p++
	p += compLen
	if p+2 > end {
		return ""
	}
	extLen := int(b[p])<<8 | int(b[p+1])
	p += 2
	extEnd := p + extLen
	if extEnd > end {
		extEnd = end
	}

	for p+4 <= extEnd {
		typ := int(b[p])<<8 | int(b[p+1])
		l := int(b[p+2])<<8 | int(b[p+3])
		p += 4
		if p+l > extEnd {
			return ""
		}
		if typ == 0 { // server_name
			q := p
			if q+2 > p+l {
				return ""
			}
			listLen := int(b[q])<<8 | int(b[q+1])
			q += 2
			qEnd := q + listLen
			if qEnd > p+l {
				qEnd = p + l
			}
			for q+3 <= qEnd {
				nameType := b[q]
				nameLen := int(b[q+1])<<8 | int(b[q+2])
				q += 3
				if q+nameLen > qEnd {
					return ""
				}
				if nameType == 0 {
					return cleanSniffName(string(b[q : q+nameLen]))
				}
				q += nameLen
			}
		}
		p += l
	}
	return ""
}

func httpHost(b []byte) string {
	if len(b) < 8 {
		return ""
	}
	lineEnd := bytes.Index(b, []byte("\r\n"))
	if lineEnd < 0 {
		return ""
	}
	first := strings.Fields(string(b[:lineEnd]))
	if len(first) < 3 || !strings.HasPrefix(first[2], "HTTP/") {
		return ""
	}
	head := b[lineEnd+2:]
	if i := bytes.Index(head, []byte("\r\n\r\n")); i >= 0 {
		head = head[:i]
	}
	for _, line := range bytes.Split(head, []byte("\r\n")) {
		text := string(line)
		if i := strings.IndexByte(text, ':'); i > 0 {
			if strings.EqualFold(strings.TrimSpace(text[:i]), "host") {
				host := strings.TrimSpace(text[i+1:])
				if h, _, ok := strings.Cut(host, ":"); ok {
					host = h
				}
				return cleanSniffName(host)
			}
		}
	}
	return ""
}

func cleanSniffName(name string) string {
	name = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
	if name == "" || strings.ContainsAny(name, " /\\") {
		return ""
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return ""
	}
	return name
}
