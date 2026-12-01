"""S4 对拍假 SMTP 服务器（TLS 隐式 465 口径）：最小 SMTP 对话
（EHLO / AUTH PLAIN+LOGIN / MAIL / RCPT / DATA / RSET / QUIT），
把每封 DATA 报文以 JSONL 追加到 SMTP_LOG 文件，driver 按行数
分段比对（解析后头 + 解码正文，不比原始字节）。

拒绝口径：密码为 badpass 时 AUTH 回 535；收件人含 reject 时
RCPT 回 550。

环境：SMTP_LOG（必填）、SMTP_PORT（默认 18465）、SMTP_CERT /
SMTP_KEY（run.sh 用本地 CA 现签，SAN=IP:127.0.0.1）。
"""
import base64
import json
import os
import socket
import ssl
import threading

LOG = os.environ["SMTP_LOG"]
PORT = int(os.environ.get("SMTP_PORT", "18465"))


def log_msg(record):
    with open(LOG, "a", encoding="utf-8") as fh:
        fh.write(json.dumps(record, ensure_ascii=False) + "\n")


class LineReader:
    def __init__(self, conn):
        self.buf = b""
        self.conn = conn

    def line(self):
        while b"\r\n" not in self.buf:
            chunk = self.conn.recv(4096)
            if not chunk:
                raise ConnectionError("closed")
            self.buf += chunk
        line, self.buf = self.buf.split(b"\r\n", 1)
        return line.decode("utf-8", "replace")


def handle(conn):
    try:
        r = LineReader(conn)

        def send(s):
            conn.sendall((s + "\r\n").encode())

        send("220 fake-smtp ready")
        mail_from = None
        rcpts = []
        authed = False
        while True:
            line = r.line()
            verb = line.split(" ", 1)[0].upper()
            if verb in ("EHLO", "HELO"):
                send("250-fake-smtp greets")
                send("250 AUTH PLAIN LOGIN")
            elif verb == "AUTH":
                parts = line.split(" ")
                mech = parts[1].upper() if len(parts) > 1 else ""
                if mech == "PLAIN":
                    blob = parts[2] if len(parts) > 2 else ""
                    if not blob:
                        send("334 ")
                        blob = r.line()
                    try:
                        decoded = base64.b64decode(blob).decode("utf-8", "replace")
                    except Exception:
                        decoded = ""
                    password = decoded.split("\x00")[-1]
                    if password == "badpass":
                        send("535 authentication failed")
                    else:
                        authed = True
                        send("235 authentication successful")
                elif mech == "LOGIN":
                    send("334 VXNlcm5hbWU6")
                    r.line()
                    send("334 UGFzc3dvcmQ6")
                    pw = r.line()
                    try:
                        password = base64.b64decode(pw).decode("utf-8", "replace")
                    except Exception:
                        password = ""
                    if password == "badpass":
                        send("535 authentication failed")
                    else:
                        authed = True
                        send("235 authentication successful")
                else:
                    send("504 unsupported mechanism")
            elif verb == "MAIL":
                mail_from = line
                send("250 ok")
            elif verb == "RCPT":
                if "reject" in line:
                    send("550 mailbox unavailable")
                else:
                    rcpts.append(line)
                    send("250 ok")
            elif verb == "DATA":
                send("354 end with <CR><LF>.<CR><LF>")
                chunks = []
                while True:
                    l = r.line()
                    if l == ".":
                        break
                    chunks.append(l)
                log_msg({"mail_from": mail_from, "rcpt": rcpts,
                         "authed": authed, "data": "\r\n".join(chunks)})
                mail_from, rcpts = None, []
                send("250 queued")
            elif verb == "RSET":
                mail_from, rcpts = None, []
                send("250 ok")
            elif verb == "NOOP":
                send("250 ok")
            elif verb == "QUIT":
                send("221 bye")
                break
            else:
                send("502 not implemented")
    except (ConnectionError, ssl.SSLError, OSError):
        pass
    finally:
        try:
            conn.close()
        except OSError:
            pass


def main():
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(os.environ["SMTP_CERT"], os.environ["SMTP_KEY"])
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", PORT))
    srv.listen(8)
    while True:
        raw, _ = srv.accept()
        try:
            conn = ctx.wrap_socket(raw, server_side=True)
        except ssl.SSLError:
            raw.close()
            continue
        threading.Thread(target=handle, args=(conn,), daemon=True).start()


if __name__ == "__main__":
    main()
