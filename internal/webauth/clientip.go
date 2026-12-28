package webauth

import (
	"net"
	"net/http"
	"strconv"
	"strings"
)

// ---- client_ip（ratelimit.get_client_ip 全口径） ----

// UvicornTrustedClient / UvicornParseHostPort 是上面两个内部
// 助手的导出形态（proto 的 proxyClientHost 与 readapi 共用）。
func UvicornTrustedClient(xff string) string { return uvicornTrustedClient(xff) }
func UvicornParseHostPort(v string) string   { return uvicornParseHostPort(v) }

// ProxyClientHost 对齐 uvicorn ProxyHeadersMiddleware 改写后的
// request.client.host：直连对端在信任集（CLI 默认
// forwarded-allow-ips = "127.0.0.1"）内且带 XFF 时，按
// get_trusted_client_address 改写；否则直连对端。
func ProxyClientHost(r *http.Request) string {
	peer := r.RemoteAddr
	if h, _, err := net.SplitHostPort(peer); err == nil {
		peer = h
	}
	peer = strings.TrimSpace(peer)
	if peer != "127.0.0.1" {
		return peer
	}
	if vals := r.Header.Values("X-Forwarded-For"); len(vals) > 0 {
		if host := uvicornTrustedClient(strings.Join(vals, ", ")); host != "" {
			return host
		}
	}
	return peer
}

// uvicornTrustedClient 对齐 uvicorn 的
// _TrustedHosts.get_trusted_client_address（信任集 {"127.0.0.1"}）：
// XFF 自右向左取首个不在信任集的主机（条目先剥端口）；全部可信
// 时取首项。
func uvicornTrustedClient(xff string) string {
	hosts := strings.Split(xff, ",")
	for i := range hosts {
		hosts[i] = strings.TrimSpace(hosts[i])
	}
	for i := len(hosts) - 1; i >= 0; i-- {
		if host := uvicornParseHostPort(hosts[i]); host != "127.0.0.1" {
			return host
		}
	}
	return uvicornParseHostPort(hosts[0])
}

// uvicornParseHostPort 对齐 uvicorn _parse_host_port：方括号 IPv6
// 取括号内（可带 :port）；恰一个冒号且尾随为整数端口时剥端口；
// 其余原样（不校验 IP 合法性）。
func uvicornParseHostPort(v string) string {
	if strings.HasPrefix(v, "[") {
		if end := strings.Index(v, "]"); end >= 0 {
			return v[1:end]
		}
		return v
	}
	if strings.Count(v, ":") == 1 {
		host, port, _ := strings.Cut(v, ":")
		if _, err := strconv.Atoi(port); err == nil {
			return host
		}
	}
	return v
}

var infraPeerNets = func() []*net.IPNet {
	var nets []*net.IPNet
	for _, cidr := range []string{
		"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16",
		"169.254.0.0/16", "::1/128", "fc00::/7", "fe80::/10",
	} {
		if _, n, err := net.ParseCIDR(cidr); err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}()

// IPInNets 是 ipInNets 的导出形态（net.ParseIP 解析失败 → False，
// 对齐 Python ipaddress 解析失败回 False）。
func IPInNets(ipStr string, nets []*net.IPNet) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// TrustedProxyNets 对齐 ratelimit._parse_trusted_proxies：
// env TRUSTED_PROXIES 原文（逗号分隔 IP/CIDR，非法项忽略）恒并入
// 127.0.0.0/8 与 ::1/128。Python 侧按 env 原文缓存——Go 侧每次
// 解析（无状态差异，结果等价）。
func TrustedProxyNets(rawEnv string) []*net.IPNet {
	nets := []*net.IPNet{}
	for _, cidr := range []string{"127.0.0.0/8", "::1/128"} {
		if _, n, err := net.ParseCIDR(cidr); err == nil {
			nets = append(nets, n)
		}
	}
	for _, part := range strings.Split(rawEnv, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "/") {
			if _, n, err := net.ParseCIDR(part); err == nil {
				nets = append(nets, n)
			}
			continue
		}
		if ip := net.ParseIP(part); ip != nil {
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		}
	}
	return nets
}

// ClientIP 取真实客户端 IP（登录日志与限流统一口径，2026-12-28
// 生产证据修）：直连对端是自有代理层（回环/RFC1918/链路本地）
// 或 TRUSTED_PROXIES 名单内时，先采信 X-Real-IP——内层 nginx
// 只透传上层硬写的 $http_x_real_ip（tls-bridge 以
// CF-Connecting-IP 还原、直连回落 $remote_addr），该头在链路上
// 每跳都被覆盖重写，客户端伪造不进来；X-Real-IP 缺失/非法时
// 回落 XFF 首个合法 IP。直连对端是公网时转发头一律不采信，
// 用直连 IP。
//
// 旧口径先经 uvicorn 式 ProxyClientHost 改写：XFF 尾项是
// Cloudflare 边缘 IP 时 direct 被改写成边缘 IP 且不在可信集，
// 直接短路返回边缘 IP——login_logs 记的全是 CF 边缘、限流按
// 边缘分桶（72h 失败 1179 条同桶）。ProxyClientHost 保留给
// session remote_addr 等历史对拍口径，ClientIP 不再走它。
func ClientIP(r *http.Request, trustedProxiesEnv string) string {
	peer := r.RemoteAddr
	if h, _, err := net.SplitHostPort(peer); err == nil {
		peer = h
	}
	peer = strings.TrimSpace(peer)
	if peer == "" {
		return "unknown"
	}
	if !IPInNets(peer, TrustedProxyNets(trustedProxiesEnv)) && !IPInNets(peer, infraPeerNets) {
		return peer
	}
	if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" && net.ParseIP(real) != nil {
		return real
	}
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		for _, part := range strings.Split(fwd, ",") {
			ip := strings.TrimSpace(part)
			if ip != "" && net.ParseIP(ip) != nil {
				return ip
			}
		}
	}
	return peer
}
