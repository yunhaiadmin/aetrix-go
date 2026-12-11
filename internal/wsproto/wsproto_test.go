package wsproto

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// rawClient 是手写 RFC 6455 客户端（掩码帧），验证服务端帧口径。
type rawClient struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialRaw(t *testing.T, url string) *rawClient {
	t.Helper()
	host := strings.TrimPrefix(url, "http://")
	conn, err := net.DialTimeout("tcp", host, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", host, key)
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status, "101") {
		t.Fatalf("handshake status = %q", status)
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	wantAccept := base64.StdEncoding.EncodeToString(sum[:])
	found := false
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(strings.ToLower(line), "sec-websocket-accept:") &&
			strings.Contains(line, wantAccept) {
			found = true
		}
		if line == "\r\n" {
			break
		}
	}
	if !found {
		t.Fatal("missing/wrong Sec-WebSocket-Accept")
	}
	return &rawClient{conn: conn, br: br}
}

func (c *rawClient) sendFrame(fin bool, opcode byte, payload []byte) {
	var hdr []byte
	b0 := opcode
	if fin {
		b0 |= 0x80
	}
	hdr = append(hdr, b0)
	mask := []byte{1, 2, 3, 4}
	switch n := len(payload); {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xffff:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(n))
		hdr = append(hdr, b[:]...)
	}
	hdr = append(hdr, mask...)
	masked := make([]byte, len(payload))
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	c.conn.Write(hdr)
	c.conn.Write(masked)
}

func (c *rawClient) readFrame(t *testing.T) (bool, byte, []byte) {
	t.Helper()
	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	h := make([]byte, 2)
	if _, err := readFull(c.br, h); err != nil {
		t.Fatal(err)
	}
	fin := h[0]&0x80 != 0
	op := h[0] & 0x0f
	if h[1]&0x80 != 0 {
		t.Fatal("server frame must not be masked")
	}
	n := int64(h[1] & 0x7f)
	switch n {
	case 126:
		b := make([]byte, 2)
		readFull(c.br, b)
		n = int64(binary.BigEndian.Uint16(b))
	case 127:
		b := make([]byte, 8)
		readFull(c.br, b)
		n = int64(binary.BigEndian.Uint64(b))
	}
	payload := make([]byte, n)
	if _, err := readFull(c.br, payload); err != nil {
		t.Fatal(err)
	}
	return fin, op, payload
}

func echoServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), typ, data); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestEchoTextAndBinary(t *testing.T) {
	srv := echoServer(t)
	c := dialRaw(t, srv.URL)
	defer c.conn.Close()
	c.sendFrame(true, 0x1, []byte("hello"))
	fin, op, payload := c.readFrame(t)
	if !fin || op != 0x1 || string(payload) != "hello" {
		t.Fatalf("echo = fin=%v op=%d %q", fin, op, payload)
	}
	big := make([]byte, 70000) // >64KiB 长度编码；但超默认读上限会被关，见下
	_ = big
	c.sendFrame(true, 0x2, []byte{0, 1, 2, 255})
	_, op, payload = c.readFrame(t)
	if op != 0x2 || len(payload) != 4 || payload[3] != 255 {
		t.Fatalf("binary echo op=%d %v", op, payload)
	}
}

func TestFragmentedMessageAndPingPong(t *testing.T) {
	srv := echoServer(t)
	c := dialRaw(t, srv.URL)
	defer c.conn.Close()
	c.sendFrame(false, 0x1, []byte("hel"))
	c.sendFrame(true, 0x9, []byte("p")) // 控制帧可插入分片之间
	_, op, payload := c.readFrame(t)
	if op != 0xA || string(payload) != "p" {
		t.Fatalf("pong op=%d %q", op, payload)
	}
	c.sendFrame(true, 0x0, []byte("lo"))
	_, op, payload = c.readFrame(t)
	if op != 0x1 || string(payload) != "hello" {
		t.Fatalf("fragmented echo op=%d %q", op, payload)
	}
}

func TestCloseHandshakeEchoesCode(t *testing.T) {
	srv := echoServer(t)
	c := dialRaw(t, srv.URL)
	defer c.conn.Close()
	c.sendFrame(true, 0x8, []byte{0x03, 0xe8}) // 1000
	_, op, payload := c.readFrame(t)
	if op != 0x8 || len(payload) < 2 || binary.BigEndian.Uint16(payload) != 1000 {
		t.Fatalf("close echo op=%d %v", op, payload)
	}
}

func TestUnmaskedClientFrameRejected(t *testing.T) {
	srv := echoServer(t)
	c := dialRaw(t, srv.URL)
	defer c.conn.Close()
	c.conn.Write([]byte{0x81, 0x02, 'h', 'i'}) // 未掩码
	_, op, payload := c.readFrame(t)
	if op != 0x8 || len(payload) < 2 || binary.BigEndian.Uint16(payload) != 1002 {
		t.Fatalf("unmasked: op=%d %v, want close 1002", op, payload)
	}
}

func TestReadLimitCloses1009(t *testing.T) {
	srv := echoServer(t)
	c := dialRaw(t, srv.URL)
	defer c.conn.Close()
	// coder/websocket 默认 ReadLimit=32768，超限以 1009 关闭。
	c.sendFrame(true, 0x1, make([]byte, 32769))
	_, op, payload := c.readFrame(t)
	if op != 0x8 || len(payload) < 2 || binary.BigEndian.Uint16(payload) != 1009 {
		t.Fatalf("oversize: op=%d %v, want close 1009", op, payload)
	}
}

func TestServerCloseCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r)
		if err != nil {
			return
		}
		_ = c.Close(StatusPolicyViolation, "")
		_ = c.CloseNow()
	}))
	defer srv.Close()
	c := dialRaw(t, srv.URL)
	defer c.conn.Close()
	_, op, payload := c.readFrame(t)
	if op != 0x8 || len(payload) < 2 || binary.BigEndian.Uint16(payload) != 1008 {
		t.Fatalf("server close op=%d %v, want 1008", op, payload)
	}
}

func TestAcceptRejectsNonUpgrade(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := Accept(w, r); err != nil {
			return // Accept 已写错误响应
		}
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		t.Fatal("plain GET must not upgrade")
	}
	_ = context.Background
}
