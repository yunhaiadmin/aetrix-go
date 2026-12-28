// Package testdbguard 是真库测试的 DSN 护栏：MB_TEST_DATABASE_URL
// 指向非回环主机时在测试二进制 init 阶段直接 panic，拒绝运行。
//
// 真库用例会对 public schema 固定表名 DROP/CREATE；DSN 一旦误指
// 生产库，跑一次 go test 即毁库。CI 的 DSN 恒为 127.0.0.1，本地
// 真库也应在本机；确需连远程测试库时显式设
// MB_TEST_ALLOW_NONLOOPBACK=1 放行。
//
// 用法：每个含真库用例的包加一个 _test.go 文件 blank import 本包，
// 护栏在任何用例运行前生效。本包只被 _test.go 引用，不进生产二进制。
package testdbguard

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
)

func init() {
	dsn := strings.TrimSpace(os.Getenv("MB_TEST_DATABASE_URL"))
	if dsn == "" || os.Getenv("MB_TEST_ALLOW_NONLOOPBACK") == "1" {
		return
	}
	if err := Check(dsn); err != nil {
		// 不回显 DSN 原文（可能带密码）。
		panic(fmt.Sprintf("testdbguard: %v；拒绝运行真库测试（确为远程测试库请设 MB_TEST_ALLOW_NONLOOPBACK=1）", err))
	}
}

// Check 校验 DSN 的主机是否回环/本机 socket；非回环返回 error。
// 支持 URL 形态（postgres://…）与 keyword=value 形态。
func Check(dsn string) error {
	hosts, err := dsnHosts(dsn)
	if err != nil {
		return err
	}
	for _, host := range hosts {
		if !isLoopbackHost(host) {
			return fmt.Errorf("MB_TEST_DATABASE_URL 主机 %q 非回环", host)
		}
	}
	return nil
}

func dsnHosts(dsn string) ([]string, error) {
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return nil, fmt.Errorf("MB_TEST_DATABASE_URL 解析失败")
		}
		// ?host=/socket/dir 是 unix socket 口径，优先于 authority。
		if qh := u.Query().Get("host"); qh != "" {
			return splitHosts(qh), nil
		}
		host := u.Hostname()
		if host == "" {
			return []string{""}, nil // 无主机 = 本机 socket
		}
		return splitHosts(host), nil
	}
	// keyword=value 形态：只取 host=（值可单引号包裹）。
	for _, field := range strings.Fields(dsn) {
		if v, ok := strings.CutPrefix(field, "host="); ok {
			return splitHosts(strings.Trim(v, "'")), nil
		}
	}
	return []string{""}, nil
}

// splitHosts 拆多主机列表（host1,host2），逐个校验。
func splitHosts(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, strings.TrimSpace(p))
	}
	return out
}

func isLoopbackHost(host string) bool {
	switch {
	case host == "", host == "localhost":
		return true
	case strings.HasPrefix(host, "/"):
		return true // unix socket 目录
	case strings.HasSuffix(host, ".localhost"):
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
