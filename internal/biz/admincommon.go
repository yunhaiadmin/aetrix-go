package biz

// S5a 管理面共用小工具：CPython float repr（JSON 数字渲染口径）。

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
)

// pyFloatRepr 对齐 CPython repr(float)（json.dumps 的浮点渲染）：
// 最短往返数字串；-4 <= decpt <= 16 用定点式（整数值带 .0），
// 否则科学计数（指数至少两位）。
func pyFloatRepr(f float64) string {
	if f == 0 {
		if strconv.FormatFloat(f, 'g', -1, 64) == "-0" {
			return "-0.0"
		}
		return "0.0"
	}
	neg := false
	if f < 0 {
		neg = true
		f = -f
	}
	s := strconv.FormatFloat(f, 'e', -1, 64) // d[.ddd]e±XX
	ePos := strings.IndexByte(s, 'e')
	exp, _ := strconv.Atoi(s[ePos+1:])
	mant := s[:ePos]
	digits := strings.Replace(mant, ".", "", 1)
	decpt := exp + 1
	var out string
	if decpt <= -4 || decpt > 16 {
		var b strings.Builder
		b.WriteByte(digits[0])
		if len(digits) > 1 {
			b.WriteByte('.')
			b.WriteString(digits[1:])
		}
		b.WriteByte('e')
		e := decpt - 1
		if e < 0 {
			b.WriteByte('-')
			e = -e
		} else {
			b.WriteByte('+')
		}
		es := strconv.Itoa(e)
		if len(es) < 2 {
			es = "0" + es
		}
		b.WriteString(es)
		out = b.String()
	} else if decpt <= 0 {
		out = "0." + strings.Repeat("0", -decpt) + digits
	} else if decpt >= len(digits) {
		out = digits + strings.Repeat("0", decpt-len(digits)) + ".0"
	} else {
		out = digits[:decpt] + "." + digits[decpt:]
	}
	if neg {
		return "-" + out
	}
	return out
}

// pyNumOfFloat 把 float64 包成 Python 口径的 JSON 数字。
// dumpPyJSONString 对齐 Python json.dumps(str, ensure_ascii=False)
// 的字符串字面量：只转义引号、反斜杠与控制字符。
func dumpPyJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString("\\\"")
		case '\\':
			b.WriteString("\\\\")
		case '\n':
			b.WriteString("\\n")
		case '\r':
			b.WriteString("\\r")
		case '\t':
			b.WriteString("\\t")
		case '\b':
			b.WriteString("\\b")
		case '\f':
			b.WriteString("\\f")
		default:
			if r < 0x20 {
				b.WriteString(fmt.Sprintf("\\u%04x", r))
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// dumpPyJSON 对齐 Python json.dumps(v, ensure_ascii=False)：
// 分隔符 ", " / ": "、非 ASCII 原样、浮点走 repr 口径。
func dumpPyJSON(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case bool:
		if t {
			return "true"
		}
		return "false"
	case string:
		return dumpPyJSONString(t)
	case int:
		return strconv.Itoa(t)
	case int8:
		return strconv.FormatInt(int64(t), 10)
	case int16:
		return strconv.FormatInt(int64(t), 10)
	case int32:
		return strconv.FormatInt(int64(t), 10)
	case int64:
		return strconv.FormatInt(t, 10)
	case uint:
		return strconv.FormatUint(uint64(t), 10)
	case uint8:
		return strconv.FormatUint(uint64(t), 10)
	case uint16:
		return strconv.FormatUint(uint64(t), 10)
	case uint32:
		return strconv.FormatUint(uint64(t), 10)
	case uint64:
		return strconv.FormatUint(t, 10)
	case PyNum:
		return t.Raw
	case *PyObj:
		parts := make([]string, 0, len(t.Keys))
		for _, k := range t.Keys {
			parts = append(parts, dumpPyJSONString(k)+": "+dumpPyJSON(t.Vals[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case []any:
		parts := make([]string, 0, len(t))
		for _, e := range t {
			parts = append(parts, dumpPyJSON(e))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	default:
		return dumpPyJSONString(fmt.Sprint(t))
	}
}

func pyNumOfFloat(f float64) PyNum { return PyNum{Raw: pyFloatRepr(f)} }

// pyFloatField 解析 pydantic float 字段（lax：数字与数字串都收）：
// 缺失用默认；类型不合 → 422（float_type / float_parsing）。
func pyFloatField(w http.ResponseWriter, body *PyObj, name string, def float64) (float64, bool) {
	raw, present := body.Get(name)
	if !present || raw == nil {
		return def, true
	}
	switch t := raw.(type) {
	case PyNum:
		if f, err := strconv.ParseFloat(t.Raw, 64); err == nil {
			return f, true
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(t), 64); err == nil {
			return f, true
		}
		writeFieldErrors(w, []fieldError{{
			typ: "float_parsing", loc: []any{"body", name},
			msg:   "Input should be a valid number, unable to parse string as a number",
			input: raw,
		}})
		return 0, false
	}
	writeFieldErrors(w, []fieldError{{
		typ: "float_type", loc: []any{"body", name},
		msg: "Input should be a valid number", input: raw,
	}})
	return 0, false
}

// pyRawText 把 JSON 值渲染成 Python str() 近似文本（_rate 的 float()
// 入参口径）：数字用原文、字符串原样、其余走 json 形态。
func pyRawText(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case PyNum:
		return t.Raw
	case bool:
		if t {
			return "True"
		}
		return "False"
	default:
		return dumpPyJSON(v)
	}
}

// truncateRunes 按码点截断（Python s[:n] 口径）。
func truncateRunesBiz(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// pyIntOf 把 JSON 值读成 int64（PyNum 取整、其余 0）。
func pyIntOf(v any) int64 {
	switch t := v.(type) {
	case PyNum:
		if n, err := strconv.ParseInt(t.Raw, 10, 64); err == nil {
			return n
		}
		if f, err := strconv.ParseFloat(t.Raw, 64); err == nil {
			return int64(f)
		}
	case int64:
		return t
	}
	return 0
}

// intOrNil *int64 → int64 或 nil。
func intOrNil(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// pyIntExact 对齐 pydantic int 的宽松口径：整数 PyNum、整数值浮点
// PyNum、整数字符串可入；其余（bool/小数/对象）拒绝。
func pyIntExact(v any) (int64, bool) {
	switch t := v.(type) {
	case PyNum:
		if n, err := strconv.ParseInt(t.Raw, 10, 64); err == nil {
			return n, true
		}
		if f, err := strconv.ParseFloat(t.Raw, 64); err == nil && f == math.Trunc(f) {
			return int64(f), true
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64); err == nil {
			return n, true
		}
	case int64:
		return t, true
	}
	return 0, false
}
