package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// pipeLog 输出必须是合法 JSON 行（批 1 观测先行）：角色以 role
// 字段区分，禁止再用 "[role] " 前缀破坏 JSON 结构。

func pipeLogOutput(t *testing.T, role, input string) []string {
	t.Helper()
	var buf bytes.Buffer
	pipeLog(role, io.NopCloser(strings.NewReader(input)), &buf)
	out := strings.TrimRight(buf.String(), "\n")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func mustJSONLine(t *testing.T, line string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("pipeLog 输出不是合法 JSON：%v，行：%s", err, line)
	}
	return m
}

func TestPipeLogJSONLineKeepsFieldsAndAddsRole(t *testing.T) {
	lines := pipeLogOutput(t, "proto",
		`{"time":"2026-12-10T04:00:00Z","level":"INFO","msg":"hello","service":"proto"}`+"\n")
	if len(lines) != 1 {
		t.Fatalf("行数 = %d, want 1，输出：%v", len(lines), lines)
	}
	m := mustJSONLine(t, lines[0])
	if m["role"] != "proto" {
		t.Fatalf("role = %v, want proto", m["role"])
	}
	if m["msg"] != "hello" || m["service"] != "proto" || m["time"] != "2026-12-10T04:00:00Z" {
		t.Fatalf("原字段被改写或丢失：%v", m)
	}
	if strings.Contains(lines[0], "[proto]") {
		t.Fatalf("仍含 [role] 前缀：%s", lines[0])
	}
}

func TestPipeLogJSONLineExistingRoleOverwrittenByConductor(t *testing.T) {
	lines := pipeLogOutput(t, "proto",
		`{"time":"2026-12-10T04:00:00Z","level":"INFO","msg":"hello","role":"web"}`+"\n")
	if len(lines) != 1 {
		t.Fatalf("行数 = %d, want 1", len(lines))
	}
	m := mustJSONLine(t, lines[0])
	if m["role"] != "proto" {
		t.Fatalf("role = %v, want proto（conductor 是角色归属的权威）", m["role"])
	}
}

func TestPipeLogPlainLineWrappedAsJSONEnvelope(t *testing.T) {
	lines := pipeLogOutput(t, "biz", "plain text line\n")
	if len(lines) != 1 {
		t.Fatalf("行数 = %d, want 1", len(lines))
	}
	m := mustJSONLine(t, lines[0])
	if m["msg"] != "plain text line" {
		t.Fatalf("msg = %v, want plain text line", m["msg"])
	}
	if m["role"] != "biz" {
		t.Fatalf("role = %v, want biz", m["role"])
	}
	if m["level"] != "INFO" || m["time"] == nil || m["time"] == "" {
		t.Fatalf("信封缺 level/time：%v", m)
	}
}

func TestPipeLogNonObjectJSONWrapped(t *testing.T) {
	lines := pipeLogOutput(t, "relay", "[1,2,3]\n")
	if len(lines) != 1 {
		t.Fatalf("行数 = %d, want 1", len(lines))
	}
	m := mustJSONLine(t, lines[0])
	if m["msg"] != "[1,2,3]" || m["role"] != "relay" {
		t.Fatalf("非对象 JSON 应进信封：%v", m)
	}
}

func TestPipeLogTruncatedJSONWrapped(t *testing.T) {
	raw := `{"time":"2026-12-10T04:00:00`
	lines := pipeLogOutput(t, "worker", raw+"\n")
	if len(lines) != 1 {
		t.Fatalf("行数 = %d, want 1", len(lines))
	}
	m := mustJSONLine(t, lines[0])
	if m["msg"] != raw || m["role"] != "worker" {
		t.Fatalf("截断 JSON 应原样进信封 msg：%v", m)
	}
}

// L-083：nginx [error] 等纯文本行不得再被包成 INFO，ERROR grep
// 必须能捞到 web 侧错误；panic 行同理。
func TestPipeLogPlainLineLevelInference(t *testing.T) {
	cases := []struct{ line, level string }{
		{"2026/12/10 07:41:39 [error] 137#137: aetrix-api could not be resolved", "ERROR"},
		{"2026/12/10 07:41:39 [crit] 137#137: connect() failed", "ERROR"},
		{"2026/12/10 07:41:39 [emerg] bind() failed", "ERROR"},
		{"2026/12/10 07:41:39 [warn] 137#137: upstream server temporarily disabled", "WARN"},
		{"2026/12/10 07:41:39 [notice] 137#137: start worker processes", "INFO"},
		{"2026/12/10 07:41:39 [debug] 137#137: http run request", "DEBUG"},
		{"panic: runtime error: index out of range", "ERROR"},
		{"goroutine 42 [running]:", "ERROR"},
		{"plain startup line", "INFO"},
		// 正文深处偶然出现的 [error] 字样不误升级别（标记须在行首附近）。
		{"some long access line with a user agent mentioning [error] far into the text body here", "INFO"},
	}
	for _, c := range cases {
		lines := pipeLogOutput(t, "web", c.line+"\n")
		if len(lines) != 1 {
			t.Fatalf("行数 = %d, want 1（%q）", len(lines), c.line)
		}
		m := mustJSONLine(t, lines[0])
		if m["level"] != c.level {
			t.Errorf("pipeLog(%q) level = %v, want %s", c.line, m["level"], c.level)
		}
		if m["msg"] != c.line || m["role"] != "web" {
			t.Errorf("信封 msg/role 被改写：%v", m)
		}
	}
}

func TestPipeLogJSONLineMissingLevelInferredFromMsg(t *testing.T) {
	lines := pipeLogOutput(t, "web",
		`{"msg":"2026/12/10 07:41:39 [error] 137#137: boom"}`+"\n")
	m := mustJSONLine(t, lines[0])
	if m["level"] != "ERROR" {
		t.Fatalf("缺 level 的 JSON 行应按 msg 推断 ERROR：%v", m)
	}
	lines = pipeLogOutput(t, "proto", `{"level":"WARN","msg":"degraded"}`+"\n")
	m = mustJSONLine(t, lines[0])
	if m["level"] != "WARN" {
		t.Fatalf("已有 level 不得被覆盖：%v", m)
	}
}
