package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestParseLevel(t *testing.T) {
	cases := []struct {
		raw   string
		level slog.Level
		ok    bool
	}{
		{"", slog.LevelInfo, true},
		{"info", slog.LevelInfo, true},
		{" DEBUG ", slog.LevelDebug, true},
		{"warn", slog.LevelWarn, true},
		{"Warning", slog.LevelWarn, true},
		{"error", slog.LevelError, true},
		{"verbose", slog.LevelInfo, false},
		{"0", slog.LevelInfo, false},
	}
	for _, c := range cases {
		level, ok := ParseLevel(c.raw)
		if level != c.level || ok != c.ok {
			t.Errorf("ParseLevel(%q) = %v,%v want %v,%v", c.raw, level, ok, c.level, c.ok)
		}
	}
}

func decodeLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("日志行不是合法 JSON：%v，行：%s", err, line)
		}
		out = append(out, m)
	}
	return out
}

func TestNewDebugLevelEmitsDebugAndService(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "proto", "debug")
	log.Debug("access", "status", 200)
	log.Info("started")
	lines := decodeLines(t, &buf)
	if len(lines) != 2 {
		t.Fatalf("行数 = %d, want 2，输出：%s", len(lines), buf.String())
	}
	if lines[0]["level"] != "DEBUG" || lines[0]["service"] != "proto" {
		t.Fatalf("debug 行字段不符：%v", lines[0])
	}
}

func TestNewWarnLevelSuppressesInfo(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "biz", "warn")
	log.Info("started")
	log.Warn("degraded")
	lines := decodeLines(t, &buf)
	if len(lines) != 1 || lines[0]["msg"] != "degraded" {
		t.Fatalf("warn 级别应只剩 warn 行：%s", buf.String())
	}
}

func TestNewInvalidLevelFallsBackInfoWithWarning(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "relay", "verbose")
	log.Debug("hidden")
	log.Info("visible")
	lines := decodeLines(t, &buf)
	if len(lines) != 2 {
		t.Fatalf("行数 = %d, want 2（回落 Warn + info），输出：%s", len(lines), buf.String())
	}
	if lines[0]["level"] != "WARN" || lines[1]["msg"] != "visible" {
		t.Fatalf("非法 LOG_LEVEL 应回落 info 并先打 Warn：%v", lines)
	}
}
