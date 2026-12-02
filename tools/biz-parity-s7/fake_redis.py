"""S5a 对拍用极简假 Redis（RESP 协议，内存存储）。

两侧（Python redis-py 与 Go biz 的 RESP 客户端）连同一个实例、
同一批种子键。命令集只覆盖 S5a 读面用到的：PING/AUTH/SELECT/
GET/SET/DEL/EXISTS/HGETALL/HSET/HINCRBY/LLEN/LRANGE/LREM/RPUSH/
SADD/SREM/SISMEMBER/EXPIRE/PUBLISH/CLIENT/COMMAND/INFO/RESET。
未知命令回 +OK 兜底（连接期握手类）。

用法：PORT=6399 python fake_redis.py
"""
import os
import socket
import threading

PORT = int(os.environ.get("PORT", "6399"))

STORE = {}  # (db, key) -> (kind, value)
LOCK = threading.Lock()
DBS = 16


def enc_simple(s):
    return ("+" + s + "\r\n").encode()


def enc_err(s):
    return ("-ERR " + s + "\r\n").encode()


def enc_int(n):
    return (":" + str(n) + "\r\n").encode()


def enc_bulk(v):
    if v is None:
        return b"$-1\r\n"
    if isinstance(v, str):
        v = v.encode()
    return b"$" + str(len(v)).encode() + b"\r\n" + v + b"\r\n"


def enc_array(items):
    out = b"*" + str(len(items)).encode() + b"\r\n"
    for it in items:
        out += enc_bulk(it)
    return out


class Reader:
    def __init__(self, sock):
        self.buf = b""
        self.sock = sock

    def read_line(self):
        while b"\r\n" not in self.buf:
            chunk = self.sock.recv(65536)
            if not chunk:
                raise ConnectionError("closed")
            self.buf += chunk
        line, self.buf = self.buf.split(b"\r\n", 1)
        return line

    def read_n(self, n):
        while len(self.buf) < n + 2:
            chunk = self.sock.recv(65536)
            if not chunk:
                raise ConnectionError("closed")
            self.buf += chunk
        data, self.buf = self.buf[:n], self.buf[n + 2:]
        return data

    def read_cmd(self):
        line = self.read_line()
        if line.startswith(b"*"):
            n = int(line[1:])
            parts = []
            for _ in range(n):
                hdr = self.read_line()
                ln = int(hdr[1:])
                parts.append(self.read_n(ln).decode("utf-8", "replace"))
            return parts
        # inline command
        return line.decode("utf-8", "replace").split()


def get(db, key):
    return STORE.get((db, key))


def handle(db, parts):
    if not parts:
        return enc_err("empty command"), db
    cmd = parts[0].upper()
    args = parts[1:]
    if cmd == "PING":
        return enc_simple("PONG"), db
    if cmd in ("AUTH", "CLIENT", "RESET"):
        return enc_simple("OK"), db
    if cmd == "SELECT":
        return enc_simple("OK"), int(args[0])
    if cmd == "COMMAND":
        return enc_array([]), db
    if cmd == "INFO":
        return enc_bulk("# Server\r\nredis_version:7.0.0\r\n"), db
    with LOCK:
        if cmd == "GET":
            e = get(db, args[0])
            if e is None or e[0] != "str":
                return enc_bulk(None), db
            return enc_bulk(e[1]), db
        if cmd == "SET":
            STORE[(db, args[0])] = ("str", args[1])
            return enc_simple("OK"), db
        if cmd == "DEL":
            n = 0
            for k in args:
                if STORE.pop((db, k), None) is not None:
                    n += 1
            return enc_int(n), db
        if cmd == "EXISTS":
            return enc_int(1 if get(db, args[0]) else 0), db
        if cmd == "HGETALL":
            e = get(db, args[0])
            if e is None or e[0] != "hash":
                return enc_array([]), db
            out = []
            for k, v in e[1].items():
                out += [k, v]
            return enc_array(out), db
        if cmd == "HSET":
            e = get(db, args[0])
            h = dict(e[1]) if e and e[0] == "hash" else {}
            n = 0
            for i in range(1, len(args) - 1, 2):
                if args[i] not in h:
                    n += 1
                h[args[i]] = args[i + 1]
            STORE[(db, args[0])] = ("hash", h)
            return enc_int(n), db
        if cmd == "HINCRBY":
            e = get(db, args[0])
            h = dict(e[1]) if e and e[0] == "hash" else {}
            cur = int(h.get(args[1], "0")) + int(args[2])
            h[args[1]] = str(cur)
            STORE[(db, args[0])] = ("hash", h)
            return enc_int(cur), db
        if cmd == "LLEN":
            e = get(db, args[0])
            return enc_int(len(e[1]) if e and e[0] == "list" else 0), db
        if cmd == "LRANGE":
            e = get(db, args[0])
            if e is None or e[0] != "list":
                return enc_array([]), db
            lst = e[1]
            start, stop = int(args[1]), int(args[2])
            if start < 0:
                start = max(0, len(lst) + start)
            if stop < 0:
                stop = len(lst) + stop
            return enc_array(lst[start:stop + 1]), db
        if cmd == "RPUSH":
            e = get(db, args[0])
            lst = list(e[1]) if e and e[0] == "list" else []
            lst.extend(args[1:])
            STORE[(db, args[0])] = ("list", lst)
            return enc_int(len(lst)), db
        if cmd == "LREM":
            e = get(db, args[0])
            if e is None or e[0] != "list":
                return enc_int(0), db
            count, val = int(args[1]), args[2]
            lst = list(e[1])
            removed = 0
            if count >= 0:
                out = []
                for x in lst:
                    if x == val and (count == 0 or removed < count):
                        removed += 1
                        continue
                    out.append(x)
                lst = out
            STORE[(db, args[0])] = ("list", lst)
            return enc_int(removed), db
        if cmd == "SADD":
            e = get(db, args[0])
            st = set(e[1]) if e and e[0] == "set" else set()
            n = 0
            for m in args[1:]:
                if m not in st:
                    st.add(m)
                    n += 1
            STORE[(db, args[0])] = ("set", st)
            return enc_int(n), db
        if cmd == "SREM":
            e = get(db, args[0])
            if e is None or e[0] != "set":
                return enc_int(0), db
            st = set(e[1])
            n = 0
            for m in args[1:]:
                if m in st:
                    st.discard(m)
                    n += 1
            STORE[(db, args[0])] = ("set", st)
            return enc_int(n), db
        if cmd == "SISMEMBER":
            e = get(db, args[0])
            ok = 1 if e and e[0] == "set" and args[1] in e[1] else 0
            return enc_int(ok), db
        if cmd == "SMEMBERS":
            e = get(db, args[0])
            if e is None or e[0] != "set":
                return enc_array([]), db
            return enc_array(sorted(e[1])), db
        if cmd == "EXPIRE":
            return enc_int(1 if get(db, args[0]) else 0), db
        if cmd == "PUBLISH":
            return enc_int(0), db
    return enc_simple("OK"), db


def serve(conn):
    db = 0
    rd = Reader(conn)
    try:
        while True:
            parts = rd.read_cmd()
            out, db = handle(db, parts)
            conn.sendall(out)
    except (ConnectionError, OSError, ValueError):
        pass
    finally:
        conn.close()


def main():
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", PORT))
    srv.listen(64)
    print(f"fake redis on {PORT}", flush=True)
    while True:
        conn, _ = srv.accept()
        threading.Thread(target=serve, args=(conn,), daemon=True).start()


if __name__ == "__main__":
    main()
