package biz

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// writeJSON 对齐 Starlette JSONResponse 的渲染形状：紧凑分隔符、
// 不转义 HTML、无尾随换行。
func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	body := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// writeDetail 写 FastAPI HTTPException 的标准形状 {"detail": msg}；
// 5xx 走批 11a 错误信封（detail 原文案保留 + code/message/
// request_id），非 5xx 逐字节不变。
func writeDetail(w http.ResponseWriter, status int, msg string) {
	if code := httpx.DefaultCodeFor(status, msg); code != "" {
		httpx.WriteError(w, status, code, msg)
		return
	}
	writeJSON(w, status, map[string]any{"detail": msg})
}

// writeInternalError 写带专属稳定码的 500（批 11a 逐失败点换码用）：
// 文案保持「服务器内部错误」不变，只把 code 细化到失败点。
func writeInternalError(w http.ResponseWriter, code string) {
	writeCodedError(w, http.StatusInternalServerError, code, "服务器内部错误")
}

// writeCodedError 写带专属稳定码的错误信封，文案原样保留。
// code 命名口径：<领域>_<操作>_failed，与同点位日志消息同名蛇形化
// （如日志 "favorites scan failed" → favorites_scan_failed），
// 拿 code 能直接 grep 到失败点。
func writeCodedError(w http.ResponseWriter, status int, code, msg string) {
	httpx.WriteError(w, status, code, msg)
}

// ---- 保序 JSON 对象（请求体键序在 save_config 等路径上可观察） ----

// PyObj 是保序的 JSON 对象。
type PyObj struct {
	Keys []string
	Vals map[string]any
}

func newPyObj() *PyObj { return &PyObj{Vals: map[string]any{}} }

// Set 按 Python dict 语义赋值（已有键保原位，新键追加）。
func (o *PyObj) Set(k string, v any) {
	if _, ok := o.Vals[k]; !ok {
		o.Keys = append(o.Keys, k)
	}
	o.Vals[k] = v
}

// Get 取值。
func (o *PyObj) Get(k string) (any, bool) {
	v, ok := o.Vals[k]
	return v, ok
}

// MarshalJSON 按保序键序输出。nil 接收者输出 null（对齐
// Python None 值落进 dict 的口径，防带类型 nil 序列化 panic）。
func (o *PyObj) MarshalJSON() ([]byte, error) {
	if o == nil {
		return []byte("null"), nil
	}
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.Keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		vb, err := marshalJSONValue(o.Vals[k])
		if err != nil {
			return nil, err
		}
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func marshalJSONValue(v any) ([]byte, error) {
	switch t := v.(type) {
	case *PyObj:
		return t.MarshalJSON()
	case PyNum:
		return []byte(t.Raw), nil
	default:
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(v); err != nil {
			return nil, err
		}
		return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
	}
}

// PyNum 是 JSON 数字的字面保真形态（Python int/float 区分渲染用）。
type PyNum struct {
	Raw string
}

// MarshalJSON 输出原始字面量（嵌套在数组/对象里时也保真）。
func (n PyNum) MarshalJSON() ([]byte, error) { return []byte(n.Raw), nil }

// Int64 按 Python int() 的截断语义取整数部分（失败 ok=false）。
func (n PyNum) Int64() (int64, bool) {
	if i, err := strconv.ParseInt(n.Raw, 10, 64); err == nil {
		return i, true
	}
	f, err := strconv.ParseFloat(n.Raw, 64)
	if err != nil {
		return 0, false
	}
	return int64(f), true
}

// PyStr 对齐 Python str() 对 JSON 标量的渲染（save_config 的 select /
// str 分支用）：字符串原样、True/False/None、数字走 Python 渲染。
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
	case PyNum:
		return pyNumStr(t.Raw)
	case json.Number:
		return pyNumStr(t.String())
	case float64:
		return pyFloatStr(t)
	case int64:
		return strconv.FormatInt(t, 10)
	default:
		return ""
	}
}

// pyNumStr 把 JSON 数字字面量渲染成 Python str(number) 形态：
// 整数原样；浮点走 Python repr 的最短往返（Go FormatFloat 'g' 近似，
// 指数阈值与 Python repr 略有差异，仅影响极端指数值的 str() 结果）。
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

// ---- CPython 兼容的严格 JSON 解析（Body 端点 422 口径用） ----

// JSONError 复刻 CPython json.JSONDecodeError 的 (msg, pos)。
type JSONError struct {
	Msg string
	Pos int
}

type pyParser struct {
	s   string
	pos int
}

// ParsePyJSON 解析 JSON 文本，值形态：nil / bool / string / PyNum /
// []any / *PyObj（保序）。失败回 *JSONError（消息与位置按 CPython 口径）。
func ParsePyJSON(data []byte) (any, *JSONError) {
	p := &pyParser{s: string(data)}
	p.skipWS()
	v, err := p.parseValue()
	if err != nil {
		return nil, err
	}
	p.skipWS()
	if p.pos < len(p.s) {
		return nil, &JSONError{Msg: "Extra data", Pos: p.pos}
	}
	return v, nil
}

func (p *pyParser) skipWS() {
	for p.pos < len(p.s) {
		switch p.s[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *pyParser) parseValue() (any, *JSONError) {
	if p.pos >= len(p.s) {
		return nil, &JSONError{Msg: "Expecting value", Pos: p.pos}
	}
	switch c := p.s[p.pos]; {
	case c == '{':
		return p.parseObject()
	case c == '[':
		return p.parseArray()
	case c == '"':
		s, err := p.parseString()
		if err != nil {
			return nil, err
		}
		return s, nil
	case c == 't':
		if strings.HasPrefix(p.s[p.pos:], "true") {
			p.pos += 4
			return true, nil
		}
		return nil, &JSONError{Msg: "Expecting value", Pos: p.pos}
	case c == 'f':
		if strings.HasPrefix(p.s[p.pos:], "false") {
			p.pos += 5
			return false, nil
		}
		return nil, &JSONError{Msg: "Expecting value", Pos: p.pos}
	case c == 'n':
		if strings.HasPrefix(p.s[p.pos:], "null") {
			p.pos += 4
			return nil, nil
		}
		return nil, &JSONError{Msg: "Expecting value", Pos: p.pos}
	case c == '-' || (c >= '0' && c <= '9'):
		return p.parseNumber()
	default:
		return nil, &JSONError{Msg: "Expecting value", Pos: p.pos}
	}
}

func (p *pyParser) parseObject() (any, *JSONError) {
	obj := newPyObj()
	p.pos++ // {
	p.skipWS()
	if p.pos < len(p.s) && p.s[p.pos] == '}' {
		p.pos++
		return obj, nil
	}
	for {
		p.skipWS()
		if p.pos >= len(p.s) || p.s[p.pos] != '"' {
			return nil, &JSONError{Msg: "Expecting property name enclosed in double quotes", Pos: p.pos}
		}
		k, err := p.parseString()
		if err != nil {
			return nil, err
		}
		p.skipWS()
		if p.pos >= len(p.s) || p.s[p.pos] != ':' {
			return nil, &JSONError{Msg: "Expecting ':' delimiter", Pos: p.pos}
		}
		p.pos++
		p.skipWS()
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		obj.Set(k, v)
		p.skipWS()
		if p.pos >= len(p.s) {
			return nil, &JSONError{Msg: "Expecting ',' delimiter", Pos: p.pos}
		}
		if p.s[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.s[p.pos] == '}' {
			p.pos++
			return obj, nil
		}
		return nil, &JSONError{Msg: "Expecting ',' delimiter", Pos: p.pos}
	}
}

func (p *pyParser) parseArray() (any, *JSONError) {
	arr := []any{}
	p.pos++ // [
	p.skipWS()
	if p.pos < len(p.s) && p.s[p.pos] == ']' {
		p.pos++
		return arr, nil
	}
	for {
		p.skipWS()
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		arr = append(arr, v)
		p.skipWS()
		if p.pos >= len(p.s) {
			return nil, &JSONError{Msg: "Expecting ',' delimiter", Pos: p.pos}
		}
		if p.s[p.pos] == ',' {
			p.pos++
			continue
		}
		if p.s[p.pos] == ']' {
			p.pos++
			return arr, nil
		}
		return nil, &JSONError{Msg: "Expecting ',' delimiter", Pos: p.pos}
	}
}

func (p *pyParser) parseString() (string, *JSONError) {
	start := p.pos
	p.pos++ // "
	var sb strings.Builder
	for {
		if p.pos >= len(p.s) {
			return "", &JSONError{Msg: "Unterminated string starting at", Pos: start}
		}
		c := p.s[p.pos]
		if c == '"' {
			p.pos++
			return sb.String(), nil
		}
		if c == '\\' {
			p.pos++
			if p.pos >= len(p.s) {
				return "", &JSONError{Msg: "Unterminated string starting at", Pos: start}
			}
			switch e := p.s[p.pos]; e {
			case '"':
				sb.WriteByte('"')
			case '\\':
				sb.WriteByte('\\')
			case '/':
				sb.WriteByte('/')
			case 'b':
				sb.WriteByte('\b')
			case 'f':
				sb.WriteByte('\f')
			case 'n':
				sb.WriteByte('\n')
			case 'r':
				sb.WriteByte('\r')
			case 't':
				sb.WriteByte('\t')
			case 'u':
				if p.pos+4 >= len(p.s) {
					return "", &JSONError{Msg: "Invalid \\uXXXX escape", Pos: p.pos - 1}
				}
				hex := p.s[p.pos+1 : p.pos+5]
				n, err := strconv.ParseUint(hex, 16, 32)
				if err != nil {
					return "", &JSONError{Msg: "Invalid \\uXXXX escape", Pos: p.pos - 1}
				}
				r := rune(n)
				p.pos += 4
				// 代理对合并（CPython 口径）
				if n >= 0xD800 && n <= 0xDBFF && p.pos+6 < len(p.s) && p.s[p.pos+1] == '\\' && p.s[p.pos+2] == 'u' {
					hex2 := p.s[p.pos+3 : p.pos+7]
					if n2, err2 := strconv.ParseUint(hex2, 16, 32); err2 == nil && n2 >= 0xDC00 && n2 <= 0xDFFF {
						r = 0x10000 + (rune(n-0xD800) << 10) + rune(n2-0xDC00)
						p.pos += 6
					}
				}
				sb.WriteRune(r)
			default:
				return "", &JSONError{Msg: "Invalid \\escape", Pos: p.pos - 1}
			}
			p.pos++
			continue
		}
		if c < 0x20 {
			return "", &JSONError{Msg: "Invalid control character at", Pos: p.pos}
		}
		// 按 rune 拷贝（保持 UTF-8 原样）。
		_, size := utf8.DecodeRuneInString(p.s[p.pos:])
		sb.WriteString(p.s[p.pos : p.pos+size])
		p.pos += size
	}
}

func (p *pyParser) parseNumber() (any, *JSONError) {
	start := p.pos
	if p.s[p.pos] == '-' {
		p.pos++
	}
	for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
		p.pos++
	}
	if p.pos < len(p.s) && p.s[p.pos] == '.' {
		p.pos++
		for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
			p.pos++
		}
	}
	if p.pos < len(p.s) && (p.s[p.pos] == 'e' || p.s[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.s) && (p.s[p.pos] == '+' || p.s[p.pos] == '-') {
			p.pos++
		}
		for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
			p.pos++
		}
	}
	raw := p.s[start:p.pos]
	if raw == "" || raw == "-" {
		return nil, &JSONError{Msg: "Expecting value", Pos: start}
	}
	return PyNum{Raw: raw}, nil
}

// jsonValueForDetail 把 ParsePyJSON 的值转成 writeJSON 可渲染的形态
// （422 detail 的 input 回显用）。
func jsonValueForDetail(v any) any {
	switch t := v.(type) {
	case *PyObj:
		m := map[string]any{}
		for _, k := range t.Keys {
			m[k] = jsonValueForDetail(t.Vals[k])
		}
		return m
	case []any:
		for i := range t {
			t[i] = jsonValueForDetail(t[i])
		}
		return t
	case PyNum:
		if i, err := strconv.ParseInt(t.Raw, 10, 64); err == nil {
			return i
		}
		f, _ := strconv.ParseFloat(t.Raw, 64)
		return f
	default:
		return v
	}
}
