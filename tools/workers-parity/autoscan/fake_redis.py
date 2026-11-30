"""最小假 Redis（RESP 协议子集，对拍专用）。

用法：fake_redis.py <port>
支持：PING / AUTH / SELECT / SADD / SREM / SMEMBERS / RPUSH / LRANGE /
LLEN / EXPIRE / GET / SETEX / FLUSHALL / TYPE。单机内存态，无持久化。
Go 侧 RedisMini 与 godriver 的队列快照都走它。
"""
import socket
import sys
import threading

PORT = int(sys.argv[1])
SETS = {}
LISTS = {}
KV = {}
LOCK = threading.Lock()


def encode_simple(s):
    return ("+%s\r\n" % s).encode()


def encode_err(s):
    return ("-%s\r\n" % s).encode()


def encode_int(n):
    return (":%d\r\n" % n).encode()


def encode_bulk(s):
    if s is None:
        return b"$-1\r\n"
    raw = s.encode() if isinstance(s, str) else s
    return b"$%d\r\n%s\r\n" % (len(raw), raw)


def encode_array(items):
    out = b"*%d\r\n" % len(items)
    for it in items:
        out += encode_bulk(it)
    return out


def read_cmd(buf):
    """从 buf（bytearray）里解析一条 RESP 数组命令；不完整回 None。"""
    if len(buf) < 1 or buf[0:1] != b"*":
        return None, 0
    nl = buf.find(b"\r\n")
    if nl < 0:
        return None, 0
    try:
        n = int(buf[1:nl])
    except ValueError:
        return None, 0
    pos = nl + 2
    args = []
    for _ in range(n):
        if pos >= len(buf) or buf[pos:pos + 1] != b"$":
            return None, 0
        nl = buf.find(b"\r\n", pos)
        if nl < 0:
            return None, 0
        try:
            ln = int(buf[pos + 1:nl])
        except ValueError:
            return None, 0
        start = nl + 2
        if len(buf) < start + ln + 2:
            return None, 0
        args.append(buf[start:start + ln].decode())
        pos = start + ln + 2
    return args, pos


def execute(args):
    if not args:
        return encode_err("ERR empty command")
    cmd = args[0].upper()
    with LOCK:
        if cmd == "PING":
            return encode_simple("PONG")
        if cmd in ("AUTH", "SELECT", "CLIENT"):
            return encode_simple("OK")
        if cmd == "FLUSHALL":
            SETS.clear(); LISTS.clear(); KV.clear()
            return encode_simple("OK")
        if cmd == "SADD":
            s = SETS.setdefault(args[1], set())
            before = len(s)
            s.add(args[2])
            return encode_int(len(s) - before)
        if cmd == "SREM":
            s = SETS.get(args[1], set())
            had = args[2] in s
            s.discard(args[2])
            return encode_int(1 if had else 0)
        if cmd == "SMEMBERS":
            return encode_array(sorted(SETS.get(args[1], set())))
        if cmd == "RPUSH":
            lst = LISTS.setdefault(args[1], [])
            lst.append(args[2])
            return encode_int(len(lst))
        if cmd == "LRANGE":
            lst = LISTS.get(args[1], [])
            start, stop = int(args[2]), int(args[3])
            if stop < 0:
                stop = len(lst) + stop
            return encode_array(lst[start:stop + 1])
        if cmd == "LLEN":
            return encode_int(len(LISTS.get(args[1], [])))
        if cmd == "EXPIRE":
            exists = args[1] in SETS or args[1] in LISTS or args[1] in KV
            return encode_int(1 if exists else 0)
        if cmd == "GET":
            return encode_bulk(KV.get(args[1]))
        if cmd == "SET":
            KV[args[1]] = args[2]
            return encode_simple("OK")
        if cmd == "TYPE":
            if args[1] in SETS:
                return encode_simple("set")
            if args[1] in LISTS:
                return encode_simple("list")
            if args[1] in KV:
                return encode_simple("string")
            return encode_simple("none")
    return encode_err("ERR unknown command " + cmd)


def handle(conn):
    buf = bytearray()
    try:
        while True:
            data = conn.recv(65536)
            if not data:
                return
            buf += data
            while True:
                args, used = read_cmd(buf)
                if args is None:
                    break
                del buf[:used]
                conn.sendall(execute(args))
    except OSError:
        return
    finally:
        conn.close()


def main():
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", PORT))
    srv.listen(64)
    while True:
        conn, _ = srv.accept()
        threading.Thread(target=handle, args=(conn,), daemon=True).start()


if __name__ == "__main__":
    main()
