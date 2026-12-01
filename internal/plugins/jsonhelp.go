package plugins

import (
	"bytes"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 本文件是 plugins 包内的 Python 语义小助手（各包自带一份是仓内既有
// 惯例）：truthiness、str()、json.dumps 形态、本地墙钟时间。

// PyTruthy 对齐 Python bool()：None/False/0/空串/空容器为假。
func PyTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case json.Number:
		f, err := t.Float64()
		return err == nil && f != 0
	case float64:
		return t != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	default:
		return true
	}
}

// PyStr 对齐 Python str() 对 JSON 标量的渲染。
func PyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		return pyNumStr(t.String())
	case float64:
		return pyFloatStr(t)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	default:
		return ""
	}
}

func pyNumStr(raw string) string {
	if !strings.ContainsAny(raw, ".eE") {
		return raw
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return raw
	}
	return pyFloatStr(f)
}

func pyFloatStr(f float64) string {
	if f == float64(int64(f)) && f < 1e16 && f > -1e16 {
		return strconv.FormatFloat(f, 'f', 1, 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// PyInt 对齐 Python int() 对 JSON 值的转换（浮点截断、字符串解析、
// bool→0/1）；失败 ok=false。
func PyInt(v any) (int64, bool) {
	switch t := v.(type) {
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	case json.Number:
		if i, err := strconv.ParseInt(t.String(), 10, 64); err == nil {
			return i, true
		}
		f, err := t.Float64()
		if err != nil {
			return 0, false
		}
		return int64(f), true
	case float64:
		return int64(t), true
	case string:
		return pyIntStr(t)
	case int:
		return int64(t), true
	case int64:
		return t, true
	}
	return 0, false
}

// pyIntStr 对齐 Python int(str)：去首尾空白、符号、数字间下划线。
func pyIntStr(s string) (int64, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, false
	}
	neg := false
	if t[0] == '+' || t[0] == '-' {
		neg = t[0] == '-'
		t = t[1:]
	}
	if t == "" || strings.HasPrefix(t, "_") || strings.HasSuffix(t, "_") || strings.Contains(t, "__") {
		return 0, false
	}
	digits := strings.ReplaceAll(t, "_", "")
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, false
	}
	if neg {
		n = -n
	}
	return n, true
}

// DumpJSON 对齐 Python json.dumps(v, ensure_ascii=False) 的默认分隔符
// 形态（', ' / ': '）。键序：map 按键名排序（存储文本只做解析后比对，
// 键序不进判据）；PyObj-like 的有序结构由调用方自行拼装。
func DumpJSON(v any) string {
	var buf bytes.Buffer
	writePyValue(&buf, v)
	return buf.String()
}

func writePyValue(buf *bytes.Buffer, v any) {
	switch t := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if t {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		writePyString(buf, t)
	case json.Number:
		buf.WriteString(t.String())
	case float64:
		buf.WriteString(pyFloatJSON(t))
	case int:
		buf.WriteString(strconv.Itoa(t))
	case int64:
		buf.WriteString(strconv.FormatInt(t, 10))
	case []any:
		buf.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				buf.WriteString(", ")
			}
			writePyValue(buf, e)
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteString(", ")
			}
			writePyString(buf, k)
			buf.WriteString(": ")
			writePyValue(buf, t[k])
		}
		buf.WriteByte('}')
	case []string:
		buf.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				buf.WriteString(", ")
			}
			writePyString(buf, e)
		}
		buf.WriteByte(']')
	default:
		b, _ := json.Marshal(t)
		buf.Write(b)
	}
}

// pyFloatJSON 对齐 Python json 对 float 的渲染（repr 最短往返）。
func pyFloatJSON(f float64) string {
	if f == float64(int64(f)) && f < 1e16 && f > -1e16 {
		return strconv.FormatFloat(f, 'f', 1, 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

func writePyString(buf *bytes.Buffer, s string) {
	// ensure_ascii=False：只转义 JSON 必需字符（引号、反斜杠、控制符）。
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString("\\\"")
		case '\\':
			buf.WriteString("\\\\")
		case '\n':
			buf.WriteString("\\n")
		case '\r':
			buf.WriteString("\\r")
		case '\t':
			buf.WriteString("\\t")
		case '\b':
			buf.WriteString("\\b")
		case '\f':
			buf.WriteString("\\f")
		default:
			if r < 0x20 {
				buf.WriteString("\\u")
				const hexd = "0123456789abcdef"
				buf.WriteByte(hexd[(r>>12)&0xf])
				buf.WriteByte(hexd[(r>>8)&0xf])
				buf.WriteByte(hexd[(r>>4)&0xf])
				buf.WriteByte(hexd[r&0xf])
			} else {
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
}

// CanonicalJSON 对齐 signing_util.canonical_bytes：键排序、紧凑分隔
// 符、ensure_ascii=False 的 UTF-8 字节。
func CanonicalJSON(v any) []byte {
	var buf bytes.Buffer
	writeCanonical(&buf, v)
	return buf.Bytes()
}

func writeCanonical(buf *bytes.Buffer, v any) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writePyString(buf, k)
			buf.WriteByte(':')
			writeCanonical(buf, t[k])
		}
		buf.WriteByte('}')
	case []any:
		buf.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeCanonical(buf, e)
		}
		buf.WriteByte(']')
	default:
		writeCompactScalar(buf, v)
	}
}

func writeCompactScalar(buf *bytes.Buffer, v any) {
	switch t := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if t {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		writePyString(buf, t)
	case json.Number:
		// Python json 对 int 原样、对 float 走 repr；JSON 文本解析后
		// 无 .eE 的按 int 原样，其余按 float 渲染。
		if strings.ContainsAny(t.String(), ".eE") {
			f, err := t.Float64()
			if err == nil {
				buf.WriteString(pyFloatJSON(f))
				return
			}
		}
		buf.WriteString(t.String())
	case float64:
		buf.WriteString(pyFloatJSON(t))
	case int:
		buf.WriteString(strconv.Itoa(t))
	case int64:
		buf.WriteString(strconv.FormatInt(t, 10))
	default:
		b, _ := json.Marshal(t)
		buf.Write(b)
	}
}

// NowWall 本地墙钟时间（与 readapi nowWall 同口径：以本地时区读数
// 构造 UTC 定位时间，pgx 按无时区 timestamp 落库，与 Python
// datetime.now() 的 naive 值同形态）。
func NowWall() time.Time {
	n := time.Now()
	return time.Date(n.Year(), n.Month(), n.Day(), n.Hour(), n.Minute(),
		n.Second(), n.Nanosecond(), time.UTC)
}

// ISOFormat 对齐 Python datetime.isoformat()（微秒为 0 时不带小数，
// 非 0 时固定 6 位微秒）。
func ISOFormat(t time.Time) string {
	base := t.Format("2006-01-02T15:04:05")
	if t.Nanosecond() != 0 {
		base += "." + pad6(t.Nanosecond()/1000)
	}
	return base
}

func pad6(n int) string {
	s := strconv.Itoa(n)
	for len(s) < 6 {
		s = "0" + s
	}
	return s
}

// ParseJSONMap 把 JSON 文本解析为 map（UseNumber）；失败回 nil。
func ParseJSONMap(text string) map[string]any {
	if text == "" {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil
	}
	return m
}

// ParseJSONValue 把 JSON 文本解析为任意值（UseNumber）；失败回 nil。
func ParseJSONValue(text string) any {
	if text == "" {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	return v
}
