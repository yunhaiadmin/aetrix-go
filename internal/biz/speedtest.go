package biz

import (
	"crypto/rand"
	"net/http"
	"strconv"
	"strings"
)

// 本文件是第 7 步第 0 批补缺口：main.py 的 /speedtest/bin 测速字节流
// （删 Python 前 Go 侧无实现）。用户端「线路测速」页从浏览器向所选
// 线路入口真下载本端点字节计量速度：线路域名与站点域名不同源、
// 前端裸 fetch 不带令牌，故免鉴权、响应自带
// Access-Control-Allow-Origin: *；预检由 OPTIONS 处理器同口径应答。
// EA 侧 emby_api 有同名端点服务直连 EA 的线路入口，档位口径不同
// （32/64/100 白名单 + 400），不在此列——本端点按 main.py 前端契约
// 钳制 1–100、非法回 32。防滥用靠 mb 钳制兜底字节量，nginx
// location 侧另有 limit_conn 限并发。

// speedtestBlock 是 1 MiB 不可压缩随机块（对齐 main.py 的
// _SPEEDTEST_BLOCK：进程启动时 os.urandom(1MiB) 生成一次，发出时
// 循环截取该块——故第 N 个 MiB 与第一个逐字相同）。
var speedtestBlock = func() []byte {
	b := make([]byte, 1024*1024)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 失败近乎不可能；退化填充也不许端点缺席。
		for i := range b {
			b[i] = byte(i*31 + 7)
		}
	}
	return b
}()

// speedtestMB 对齐 main.py _speedtest_mb：非法/缺失按 32，合法值
// 钳制到 1–100（不许 500/422）。Python int() 容忍首尾空白与正负
// 号、任意精度（溢出按符号方向钳制），逐项对齐。
func speedtestMB(raw string, present bool) int {
	if !present {
		return 32
	}
	t := strings.TrimSpace(raw)
	v, err := strconv.ParseInt(t, 10, 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			if strings.HasPrefix(t, "-") {
				return 1
			}
			return 100
		}
		return 32
	}
	if v < 1 {
		return 1
	}
	if v > 100 {
		return 100
	}
	return int(v)
}

// handleSpeedtestBin 对齐 main.py speedtest_bin：返回恰好 mb MiB
// 不可压缩字节（流式循环发出随机块）。
func (s *Server) handleSpeedtestBin(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	vals, present := r.URL.Query()["mb"]
	raw := ""
	if present && len(vals) > 0 {
		raw = vals[0]
	}
	total := speedtestMB(raw, present) * 1024 * 1024
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.Itoa(total))
	h.Set("Cache-Control", "no-store")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("X-Speedtest-Bytes", strconv.Itoa(total))
	w.WriteHeader(http.StatusOK)
	remaining := total
	for remaining > 0 {
		n := len(speedtestBlock)
		if remaining < n {
			n = remaining
		}
		if _, err := w.Write(speedtestBlock[:n]); err != nil {
			return
		}
		remaining -= n
	}
}

// handleSpeedtestPreflight 对齐 main.py speedtest_bin_preflight：
// 204 + 与 GET 一致口径的 CORS 头。
func (s *Server) handleSpeedtestPreflight(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "*")
	h.Set("Access-Control-Max-Age", "86400")
	w.WriteHeader(http.StatusNoContent)
}
