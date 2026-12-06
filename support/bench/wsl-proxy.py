#!/usr/bin/env python3
# WSL-side SOCKS5 + HTTP CONNECT proxy for host fallback.
# Run as root with BIND_IF=eth1 to bypass the mirrored pxt TUN interface.
import os
import socket
import struct
import threading

BIND_IF = os.environ.get("BIND_IF", "").encode()

def outbound(host, port):
    infos = socket.getaddrinfo(host, port, socket.AF_INET, socket.SOCK_STREAM)
    last = None
    for family, socktype, proto, _, sockaddr in infos:
        s = socket.socket(family, socktype, proto)
        s.settimeout(10)
        if BIND_IF:
            s.setsockopt(socket.SOL_SOCKET, getattr(socket, "SO_BINDTODEVICE", 25), BIND_IF)
        try:
            s.connect(sockaddr)
            s.settimeout(None)
            return s
        except Exception as e:
            last = e
            s.close()
    raise last or OSError("no address")

def pipe(src, dst):
    try:
        while True:
            data = src.recv(65536)
            if not data:
                break
            dst.sendall(data)
    except Exception:
        pass
    finally:
        for s in (src, dst):
            try:
                s.shutdown(socket.SHUT_RDWR)
            except Exception:
                pass
            s.close()

def reply(c, code):
    c.sendall(b"\x05" + bytes([code]) + b"\x00\x01" + b"\x00" * 6)

def socks(c):
    try:
        ver, nm = c.recv(2, socket.MSG_WAITALL)
        c.recv(nm, socket.MSG_WAITALL)
        c.sendall(b"\x05\x00")
        ver, cmd, _, atyp = c.recv(4, socket.MSG_WAITALL)
        if cmd != 1:
            reply(c, 7)
            return
        if atyp == 1:
            host = socket.inet_ntoa(c.recv(4, socket.MSG_WAITALL))
        elif atyp == 3:
            n = c.recv(1, socket.MSG_WAITALL)[0]
            host = c.recv(n, socket.MSG_WAITALL).decode()
        elif atyp == 4:
            host = socket.inet_ntop(socket.AF_INET6, c.recv(16, socket.MSG_WAITALL))
        else:
            reply(c, 8)
            return
        port = struct.unpack("!H", c.recv(2, socket.MSG_WAITALL))[0]
        u = outbound(host, port)
        reply(c, 0)
        threading.Thread(target=pipe, args=(u, c), daemon=True).start()
        pipe(c, u)
    except Exception:
        c.close()

def http(c):
    try:
        data = b""
        while b"\r\n\r\n" not in data:
            chunk = c.recv(4096)
            if not chunk:
                return
            data += chunk
        head, _, rest = data.partition(b"\r\n\r\n")
        line = head.split(b"\r\n", 1)[0].decode()
        method, target, _ = line.split(" ")
        if method != "CONNECT":
            c.sendall(b"HTTP/1.1 405 Method Not Allowed\r\n\r\n")
            return
        host, port = target.rsplit(":", 1)
        u = outbound(host, int(port))
        c.sendall(b"HTTP/1.1 200 Connection Established\r\n\r\n")
        if rest:
            u.sendall(rest)
        threading.Thread(target=pipe, args=(u, c), daemon=True).start()
        pipe(c, u)
    except Exception:
        c.close()

def serve(port, handler):
    s = socket.socket()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("0.0.0.0", port))
    s.listen(128)
    while True:
        c, _ = s.accept()
        threading.Thread(target=handler, args=(c,), daemon=True).start()

threading.Thread(target=serve, args=(1080, socks), daemon=True).start()
serve(1081, http)
