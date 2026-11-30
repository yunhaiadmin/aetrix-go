package scan

import (
	"path"
	"strings"
	"time"
)

// 小工具：指针解包/构造与路径处理（全包共用）。

func strp(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func strOr(p *string, def ...string) string {
	d := ""
	if len(def) > 0 {
		d = def[0]
	}
	if p == nil || *p == "" {
		return d
	}
	return *p
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func strPtrKeep(s string) *string { return &s }

func intPtrV(v int) *int { return &v }

func int64PtrV(v int64) *int64 { return &v }

func boolPtrV(v bool) *bool { return &v }

func intVal(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func int64Val(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func boolVal(p *bool) bool {
	return p != nil && *p
}

// dirOfSlash 返回 slash 路径的目录部分（posix 语义，对应 os.path.dirname
// 在正斜杠路径上的行为；无斜杠返回 ""）。
func dirOfSlash(p string) string {
	return path.Dir(strings.ReplaceAll(p, "\\", "/"))
}

// baseOfSlash 返回 slash 路径的最后一段。
func baseOfSlash(p string) string {
	return path.Base(strings.ReplaceAll(p, "\\", "/"))
}

// extOf 返回小写扩展名（含点），对应 os.path.splitext 的扩展部分口径。
func extOf(name string) string {
	i := strings.LastIndex(name, ".")
	if i <= 0 {
		return ""
	}
	return strings.ToLower(name[i:])
}

// trimSpaceEq 是 Python 的 (a or "").strip() == (b or "").strip() 口径。
func trimEq(a, b string) bool {
	return strings.TrimSpace(a) == strings.TrimSpace(b)
}

// timePtr 取地址辅助。
func timePtr(t time.Time) *time.Time { return &t }
