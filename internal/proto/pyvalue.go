// Package proto（本文件）：第 5 步 S3 的 Python 语义助手。
//
// S3 写面必须逐字复刻 Python 的动态类型口径：bool() 真值、
// int()/str() 强制、CPython json 的解码错误（消息与字符偏移）、
// FastAPI 的 422 形状与校验顺序。静态类型语言里这些都要手写，
// 集中在本文件，handler 只调助手、不各自发明口径。
package proto

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ---- Python 真值 / 强制 ----

// pyBool 对齐 Python bool()：None/False/0/0.0/""/[]/{} 为假，
// 其余为真（非空字符串、非零数、非空容器、NaN/Inf 均为真）。
func pyBool(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case json.Number:
		// big.Float 精确判零（"0.0"/"0e999" 为假；NaN 不走此支，
		// float64 的 NaN 在 Python 里为真，见下）。
		if bf, ok := new(big.Float).SetString(t.String()); ok {
			return bf.Sign() != 0
		}
		return true
	case float64:
		// NaN != 0 为真（Python bool(nan) 为 True）；±0 为假。
		return t != 0
	case float32:
		return t != 0
	case int:
		return t != 0
	case int64:
		return t != 0
	case int32:
		return t != 0
	case string:
		return t != ""
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	default:
		return true
	}
}

// pyStrOrEmpty 对齐 str(v or "")：假值 → ""；其余按 Python
// str() 拼。浮点只用于 segment_type 的成员检查（合法类型全是
// 字符串），格式细节不影响判定；NaN/Inf 按 Python 拼法。
func pyStrOrEmpty(v any) string {
	if !pyBool(v) {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		return t.String()
	case int:
		return strconv.FormatInt(int64(t), 10)
	case int64:
		return strconv.FormatInt(t, 10)
	case int32:
		return strconv.FormatInt(int64(t), 10)
	case float32:
		return pyStrOrEmpty(float64(t))
	case float64:
		if math.IsNaN(t) {
			return "nan"
		}
		if math.IsInf(t, 1) {
			return "inf"
		}
		if math.IsInf(t, -1) {
			return "-inf"
		}
		return strconv.FormatFloat(t, 'g', -1, 64)
	case []any:
		return pyReprList(t)
	case map[string]any:
		return pyReprMap(t)
	default:
		return ""
	}
}

func pyReprList(v []any) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, e := range v {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(pyReprScalar(e))
	}
	b.WriteByte(']')
	return b.String()
}

func pyReprMap(v map[string]any) string {
	// 只用于不可能命中合法类型的成员检查，键序不影响判定。
	var b strings.Builder
	b.WriteByte('{')
	i := 0
	for k, e := range v {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(strconv.Quote(k))
		b.WriteString(": ")
		b.WriteString(pyReprScalar(e))
		i++
	}
	b.WriteByte('}')
	return b.String()
}

func pyReprScalar(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case bool:
		if t {
			return "True"
		}
		return "False"
	case string:
		return strconv.Quote(t)
	case json.Number:
		return t.String()
	case float64:
		return pyStrOrEmpty(t)
	case []any:
		return pyReprList(t)
	case map[string]any:
		return pyReprMap(t)
	default:
		return ""
	}
}

// ---- Python float repr 与 psycopg2 文本适配 ----

// pyFloatRepr 对齐 CPython repr(float)：最短往返数字串；
// -4 <= 十进制指数 < 16 时用定点（整数形补 ".0"），
// 否则用科学计数（指数带符号、至少两位）。
// 与 strconv.FormatFloat 'g' 的区别只在指数阈值（Go 用 21，
// Python 用 16），故不用 'g'，直接从最短 'e' 形拼。
func pyFloatRepr(f float64) string {
	if math.IsNaN(f) {
		return "nan"
	}
	if math.IsInf(f, 1) {
		return "inf"
	}
	if math.IsInf(f, -1) {
		return "-inf"
	}
	if f == 0 {
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	neg := f < 0
	if neg {
		f = -f
	}
	// 最短 'e' 形："d.ddddde±xx"。
	s := strconv.FormatFloat(f, 'e', -1, 64)
	ei := strings.IndexByte(s, 'e')
	mant, expStr := s[:ei], s[ei+1:]
	exp, _ := strconv.Atoi(expStr)
	digits := strings.Replace(mant, ".", "", 1)
	var out string
	if exp >= -4 && exp < 16 {
		// 定点。
		if exp >= 0 {
			if len(digits) > exp+1 {
				out = digits[:exp+1] + "." + digits[exp+1:]
			} else {
				out = digits + strings.Repeat("0", exp+1-len(digits)) + ".0"
			}
		} else {
			out = "0." + strings.Repeat("0", -exp-1) + digits
		}
	} else {
		// 科学计数：d[.ddd]e±xx（指数至少两位）。
		if len(digits) == 1 {
			out = digits
		} else {
			out = digits[:1] + "." + digits[1:]
		}
		out += "e"
		if exp >= 0 {
			out += "+"
		} else {
			out += "-"
		}
		ae := exp
		if ae < 0 {
			ae = -ae
		}
		if ae < 10 {
			out += "0"
		}
		out += strconv.Itoa(ae)
	}
	if neg {
		out = "-" + out
	}
	return out
}

// pyPGTextValue 对齐 psycopg2 把 Python 值适配进 varchar 列的
// 字面量（S4 的 PlayMethod 走这条：session.play_method =
// body.get("PlayMethod") or 旧值，SQLAlchemy 不做类型校验，
// 非字符串真值由驱动适配进文本列）。
//
// 返回 (文本, 是否适配失败)：
//   - falsy → ("", false)，调用方保留旧值；
//   - str → 原样；bool → "true"/"false"；
//   - 整数形 JSON 数字 → 十进制原样；小数形 → Python float repr；
//   - dict/list → ("", true)，psycopg2 报 can't adapt → 调用方 500。
func pyPGTextValue(v any) (string, bool) {
	if !pyBool(v) {
		return "", false
	}
	switch t := v.(type) {
	case string:
		return t, false
	case bool:
		if t {
			return "true", false
		}
		return "false", false
	case json.Number:
		s := t.String()
		if strings.ContainsAny(s, ".eE") {
			f, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return "", true
			}
			return pyFloatRepr(f), false
		}
		return s, false
	case float64:
		return pyFloatRepr(t), false
	default:
		return "", true
	}
}

// errPyIntOverflow 是 int() 强制成功但值超 int64：Python 的
// int 是无界的，超限值只有走到 PG bigint 写盘时才 500；比较
// 层（片段 ticks 的 end<=start）仍按大整数比、可能先出 400，
// 见 validateSegment 的 pyIntBig 路径。
var errPyIntOverflow = errors.New("python int() value out of int64 range")

// pyIntCoerce 对齐 Python int(v)（严格版：失败返回错误；
// 与 S2 的 pyInt/pyIntStrict 区分：后两者是 TMDB 数值归一用的
// 宽容/布尔版，不分「非法」与「溢出」两种失败）：
//   - nil → 错误；bool → 1/0；数 → 向零截断；
//   - 字符串 → 去首尾空白、可选正负号、数字间单下划线；
//   - 对象/数组 → 错误；NaN → 错误；±Inf → 溢出（Python 侧
//     OverflowError 不被 _validate_segment 捕获、走 500）；
//   - 超 int64 → errPyIntOverflow。
func pyIntCoerce(v any) (int64, error) {
	switch t := v.(type) {
	case nil:
		return 0, errors.New("int() argument must be a string or a number, not 'NoneType'")
	case bool:
		if t {
			return 1, nil
		}
		return 0, nil
	case json.Number:
		return pyIntFromNumber(t.String())
	case int:
		return int64(t), nil
	case int64:
		return t, nil
	case int32:
		return int64(t), nil
	case float32:
		return pyIntCoerce(float64(t))
	case float64:
		if math.IsNaN(t) {
			return 0, errors.New("cannot convert float NaN to integer")
		}
		if math.IsInf(t, 0) {
			return 0, errPyIntOverflow
		}
		// int64(t) 只在 -2^63 <= t < 2^63 时合法（float64 的
		// MaxInt64 即 2^63，t 恰为它时转换会回绕）。
		if t >= float64(math.MaxInt64) || t < float64(math.MinInt64) {
			return 0, errPyIntOverflow
		}
		return int64(t), nil
	case string:
		return pyIntFromString(t)
	default:
		return 0, errors.New("int() argument must be a string or a number")
	}
}

// pyIntFromNumber 解析 JSON 数字字面量（整数形直接取、小数形
// 向零截断；超 int64 → 溢出）。
func pyIntFromNumber(s string) (int64, error) {
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		// 合式数字只会因超 float64 而错：Python 侧 int(1e400)
		// 是 OverflowError、不被捕获 → 500 口径。
		return 0, errPyIntOverflow
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, errPyIntOverflow
	}
	if f >= float64(math.MaxInt64) || f < float64(math.MinInt64) {
		return 0, errPyIntOverflow
	}
	return int64(f), nil
}

// pyIntFromString 对齐 Python int(s)：去首尾空白、可选正负号、
// 数字间单下划线；其余一律错误。
func pyIntFromString(s string) (int64, error) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, errors.New("invalid literal for int()")
	}
	neg := false
	if t[0] == '+' || t[0] == '-' {
		neg = t[0] == '-'
		t = t[1:]
	}
	if t == "" {
		return 0, errors.New("invalid literal for int()")
	}
	// 下划线只许夹在数字之间、单条。
	parts := strings.Split(t, "_")
	if len(parts) > 1 {
		for _, p := range parts {
			if p == "" {
				return 0, errors.New("invalid literal for int()")
			}
		}
		t = strings.Join(parts, "")
	}
	for _, c := range t {
		if c < '0' || c > '9' {
			return 0, errors.New("invalid literal for int()")
		}
	}
	n, ok := new(big.Int).SetString(t, 10)
	if !ok {
		return 0, errors.New("invalid literal for int()")
	}
	if !n.IsInt64() {
		return 0, errPyIntOverflow
	}
	v := n.Int64()
	if neg {
		v = -v
	}
	return v, nil
}

// pyIntBig 对齐 Python int(v) 的大整数域：与 pyIntCoerce 同解析
// 规则，但返回值不限 int64（Python int 无界）。供 validateSegment
// 用：超大整数先按 Python 语义比大小（end<=start → 400），只有
// 比较通过、真正要写盘时才因超 int64 而 500。
// 返回 (值, 是否溢出到 500, 是否非法到 400)：
//   - nil/对象/数组/非法字符串/NaN → (nil, false, err)；
//   - ±Inf → (nil, true, nil)（Python OverflowError 不捕获 → 500）。
func pyIntBig(v any) (*big.Int, bool, error) {
	switch t := v.(type) {
	case nil:
		return nil, false, errors.New("int() argument must be a string or a number, not 'NoneType'")
	case bool:
		if t {
			return big.NewInt(1), false, nil
		}
		return big.NewInt(0), false, nil
	case json.Number:
		return pyIntBigFromNumber(t.String())
	case int:
		return big.NewInt(int64(t)), false, nil
	case int64:
		return big.NewInt(t), false, nil
	case int32:
		return big.NewInt(int64(t)), false, nil
	case float32:
		return pyIntBig(float64(t))
	case float64:
		if math.IsNaN(t) {
			return nil, false, errors.New("cannot convert float NaN to integer")
		}
		if math.IsInf(t, 0) {
			return nil, true, nil
		}
		bi, _ := new(big.Float).SetFloat64(t).Int(nil)
		return bi, false, nil
	case string:
		return pyIntBigFromString(t)
	default:
		return nil, false, errors.New("int() argument must be a string or a number")
	}
}

// pyIntBigFromNumber 解析 JSON 数字字面量：整数形用 big.Int 精确
// 解析（不走 float64，避免 20 位整数丢精度）；小数/指数形走
// float64（与 Python json 的 float 解析同精度）再向零截断；
// 1e400 这类超 float64 的 → 溢出（Python 侧 int(float inf)
// 是 OverflowError → 500）。
func pyIntBigFromNumber(s string) (*big.Int, bool, error) {
	if i, ok := new(big.Int).SetString(s, 10); ok {
		return i, false, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil, true, nil
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, true, nil
	}
	bi, _ := new(big.Float).SetFloat64(f).Int(nil)
	return bi, false, nil
}

// pyIntBigFromString 对齐 Python int(s)：去首尾空白、可选正负号、
// 数字间单下划线；其余一律错误；超 4300 位数字按 CPython 的
// int<->str 转换上限报非法（Python 3.11+）。
func pyIntBigFromString(s string) (*big.Int, bool, error) {
	t := strings.TrimSpace(s)
	if t == "" {
		return nil, false, errors.New("invalid literal for int()")
	}
	neg := false
	if t[0] == '+' || t[0] == '-' {
		neg = t[0] == '-'
		t = t[1:]
	}
	if t == "" {
		return nil, false, errors.New("invalid literal for int()")
	}
	parts := strings.Split(t, "_")
	if len(parts) > 1 {
		for _, p := range parts {
			if p == "" {
				return nil, false, errors.New("invalid literal for int()")
			}
		}
		t = strings.Join(parts, "")
	}
	for _, c := range t {
		if c < '0' || c > '9' {
			return nil, false, errors.New("invalid literal for int()")
		}
	}
	if len(t) > 4300 {
		return nil, false, errors.New("invalid literal for int()")
	}
	n, ok := new(big.Int).SetString(t, 10)
	if !ok {
		return nil, false, errors.New("invalid literal for int()")
	}
	if neg {
		n.Neg(n)
	}
	return n, false, nil
}

// ---- CPython JSON 解码（错误消息与字符偏移） ----

// pyJSONDecode 按 CPython json.loads 解码 body：
//   - 有效 → (value, "", -1)，数字一律 json.Number；NaN /
//     Infinity / -Infinity 按 CPython 默认接受为 float64；
//   - 无效 → (nil, msg, pos)，msg 是 JSONDecodeError.msg
//     （不带位置后缀），pos 是 0-based 字符偏移。
//
// 空体不在此处理（FastAPI 空体 → body 字段为 Undefined，
// 不走 json 解析）。
func pyJSONDecode(data []byte) (any, string, int) {
	d := &pyJSONDecoder{data: data}
	d.skipWS()
	v, msg, pos := d.value()
	if msg != "" {
		return nil, msg, pos
	}
	d.skipWS()
	if d.i < len(d.data) {
		return nil, "Extra data", d.i
	}
	return v, "", -1
}

type pyJSONDecoder struct {
	data []byte
	i    int
}

func (d *pyJSONDecoder) skipWS() {
	for d.i < len(d.data) {
		switch d.data[d.i] {
		case ' ', '\t', '\n', '\r':
			d.i++
		default:
			return
		}
	}
}

func (d *pyJSONDecoder) value() (any, string, int) {
	if d.i >= len(d.data) {
		return nil, "Expecting value", d.i
	}
	switch c := d.data[d.i]; {
	case c == '{':
		return d.object()
	case c == '[':
		return d.array()
	case c == '"':
		s, msg, pos := d.str()
		if msg != "" {
			return nil, msg, pos
		}
		return s, "", -1
	case c == 't':
		return d.literal("true", true)
	case c == 'f':
		return d.literal("false", false)
	case c == 'n':
		return d.literal("null", nil)
	case c == 'N':
		return d.literal("NaN", math.NaN())
	case c == 'I':
		return d.literal("Infinity", math.Inf(1))
	case c == '-':
		if d.i+1 < len(d.data) && d.data[d.i+1] == 'I' {
			d.i++
			return d.literal("Infinity", math.Inf(-1))
		}
		return d.number()
	case c == '-' || (c >= '0' && c <= '9'):
		return d.number()
	default:
		return nil, "Expecting value", d.i
	}
}

func (d *pyJSONDecoder) literal(word string, v any) (any, string, int) {
	start := d.i
	if len(d.data)-d.i < len(word) || string(d.data[d.i:d.i+len(word)]) != word {
		return nil, "Expecting value", start
	}
	d.i += len(word)
	return v, "", -1
}

// number 按 CPython NUMBER_RE：-?(0|[1-9]\d*)(\.\d+)?([eE][+-]?\d+)?。
// 不匹配 → "Expecting value"（如单独的 "-"）。
func (d *pyJSONDecoder) number() (any, string, int) {
	start := d.i
	if d.data[d.i] == '-' {
		d.i++
	}
	if d.i >= len(d.data) {
		return nil, "Expecting value", start
	}
	if d.data[d.i] == '0' {
		d.i++
	} else if d.data[d.i] >= '1' && d.data[d.i] <= '9' {
		for d.i < len(d.data) && d.data[d.i] >= '0' && d.data[d.i] <= '9' {
			d.i++
		}
	} else {
		return nil, "Expecting value", start
	}
	if d.i < len(d.data) && d.data[d.i] == '.' {
		if d.i+1 >= len(d.data) || d.data[d.i+1] < '0' || d.data[d.i+1] > '9' {
			return json.Number(string(d.data[start:d.i])), "", -1
		}
		d.i++
		for d.i < len(d.data) && d.data[d.i] >= '0' && d.data[d.i] <= '9' {
			d.i++
		}
	}
	if d.i < len(d.data) && (d.data[d.i] == 'e' || d.data[d.i] == 'E') {
		j := d.i + 1
		if j < len(d.data) && (d.data[j] == '+' || d.data[j] == '-') {
			j++
		}
		if j < len(d.data) && d.data[j] >= '0' && d.data[j] <= '9' {
			d.i = j
			for d.i < len(d.data) && d.data[d.i] >= '0' && d.data[d.i] <= '9' {
				d.i++
			}
		}
		// 指数无数字：数字在 e 前结束，e 留给上层报 Extra data /
		// Expecting ',' delimiter（与 CPython 的 NUMBER_RE 匹配
		// 行为一致）。
	}
	return json.Number(string(d.data[start:d.i])), "", -1
}

func (d *pyJSONDecoder) object() (any, string, int) {
	d.i++ // {
	out := map[string]any{}
	d.skipWS()
	if d.i < len(d.data) && d.data[d.i] == '}' {
		d.i++
		return out, "", -1
	}
	for {
		d.skipWS()
		if d.i >= len(d.data) || d.data[d.i] != '"' {
			return nil, "Expecting property name enclosed in double quotes", d.i
		}
		k, msg, pos := d.str()
		if msg != "" {
			return nil, msg, pos
		}
		d.skipWS()
		if d.i >= len(d.data) || d.data[d.i] != ':' {
			return nil, "Expecting ':' delimiter", d.i
		}
		d.i++
		d.skipWS()
		v, msg, pos := d.value()
		if msg != "" {
			return nil, msg, pos
		}
		out[k] = v
		d.skipWS()
		if d.i < len(d.data) && d.data[d.i] == ',' {
			d.i++
			continue
		}
		if d.i < len(d.data) && d.data[d.i] == '}' {
			d.i++
			return out, "", -1
		}
		return nil, "Expecting ',' delimiter", d.i
	}
}

func (d *pyJSONDecoder) array() (any, string, int) {
	d.i++ // [
	out := []any{}
	d.skipWS()
	if d.i < len(d.data) && d.data[d.i] == ']' {
		d.i++
		return out, "", -1
	}
	for {
		d.skipWS()
		v, msg, pos := d.value()
		if msg != "" {
			return nil, msg, pos
		}
		out = append(out, v)
		d.skipWS()
		if d.i < len(d.data) && d.data[d.i] == ',' {
			d.i++
			continue
		}
		if d.i < len(d.data) && d.data[d.i] == ']' {
			d.i++
			return out, "", -1
		}
		return nil, "Expecting ',' delimiter", d.i
	}
}

// str 解析 JSON 字符串：返回解码后的 Go 字符串。错误位置按
// CPython：未闭合 → 开引号处；非法转义 → 反斜杠处；控制字符
// → 该字符处；\uXXXX 非法 → 反斜杠处。
func (d *pyJSONDecoder) str() (string, string, int) {
	start := d.i
	d.i++ // "
	var b strings.Builder
	for {
		if d.i >= len(d.data) {
			return "", "Unterminated string starting at", start
		}
		c := d.data[d.i]
		switch {
		case c == '"':
			d.i++
			return b.String(), "", -1
		case c == '\\':
			bs := d.i
			d.i++
			if d.i >= len(d.data) {
				return "", "Unterminated string starting at", start
			}
			e := d.data[d.i]
			d.i++
			switch e {
			case '"', '\\', '/':
				b.WriteByte(e)
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case 'u':
				// CPython 的 Invalid \uXXXX escape 报在 'u' 处
				// （bs+1），与 Invalid \escape（报在反斜杠处）不同。
				r, msg := d.unicodeEscape(bs)
				if msg != "" {
					return "", msg, bs + 1
				}
				b.WriteRune(r)
			default:
				return "", "Invalid \\escape", bs
			}
		case c < 0x20:
			return "", "Invalid control character at", d.i
		default:
			// 多字节 UTF-8 按原样过；非法 UTF-8 时 CPython 报
			// Invalid \uXXXX escape / 期望值类错误——体是外来
			// 输入，此处按字节直通，非法序列不单独建分支。
			_, size := utf8.DecodeRune(d.data[d.i:])
			if size <= 0 {
				size = 1
			}
			b.Write(d.data[d.i : d.i+size])
			d.i += size
		}
	}
}

// unicodeEscape 解析 \uXXXX（含代理对）。调用时 d.i 已在首位
// 十六进制数字之后。
func (d *pyJSONDecoder) unicodeEscape(bs int) (rune, string) {
	if d.i+4 > len(d.data) {
		return 0, "Invalid \\uXXXX escape"
	}
	hex := string(d.data[d.i : d.i+4])
	n, err := strconv.ParseUint(hex, 16, 32)
	if err != nil {
		return 0, "Invalid \\uXXXX escape"
	}
	d.i += 4
	r := rune(n)
	if r >= 0xD800 && r <= 0xDBFF {
		// 高代理：后跟 \uDC00–\uDFFF 拼成一个码点，否则按
		// CPython 保留原代理值（孤代理进字符串）。
		if d.i+6 <= len(d.data) && d.data[d.i] == '\\' && d.data[d.i+1] == 'u' {
			hex2 := string(d.data[d.i+2 : d.i+6])
			n2, err := strconv.ParseUint(hex2, 16, 32)
			if err == nil && n2 >= 0xDC00 && n2 <= 0xDFFF {
				d.i += 6
				return rune(0x10000 + (r-0xD800)<<10 + (rune(n2) - 0xDC00)), ""
			}
		}
	}
	return r, ""
}

// ---- FastAPI 422 形状 ----

// validationError 是 FastAPI RequestValidationError 的一个条目
// （字段序：type/loc/msg/input/ctx，与 pydantic v2 一致）。
type validationError struct {
	Type  string         `json:"type"`
	Loc   []any          `json:"loc"`
	Msg   string         `json:"msg"`
	Input any            `json:"input"`
	Ctx   map[string]any `json:"ctx,omitempty"`
}

type validationBody struct {
	Detail []validationError `json:"detail"`
}

// writeValidation422 写 422 {"detail": [...]}。
func writeValidation422(w http.ResponseWriter, errs []validationError) {
	for i := range errs {
		errs[i].Input = sanitizeForJSON(errs[i].Input)
	}
	writeJSON(w, http.StatusUnprocessableEntity, validationBody{Detail: errs})
}

// sanitizeForJSON 把值里非有限 float64（NaN/±Inf）换成裸字面量，
// 使 encoding/json 能封送（Python 的 json.dumps 原样出 NaN /
// Infinity / -Infinity 字面量）。
func sanitizeForJSON(v any) any {
	switch t := v.(type) {
	case float64:
		if math.IsNaN(t) {
			return json.RawMessage("NaN")
		}
		if math.IsInf(t, 1) {
			return json.RawMessage("Infinity")
		}
		if math.IsInf(t, -1) {
			return json.RawMessage("-Infinity")
		}
		return t
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = sanitizeForJSON(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = sanitizeForJSON(e)
		}
		return out
	default:
		return v
	}
}

func jsonInvalidError(pos int, msg string) validationError {
	return validationError{
		Type:  "json_invalid",
		Loc:   []any{"body", pos},
		Msg:   "JSON decode error",
		Input: map[string]any{},
		Ctx:   map[string]any{"error": msg},
	}
}

func missingBodyError() validationError {
	return validationError{
		Type:  "missing",
		Loc:   []any{"body"},
		Msg:   "Field required",
		Input: nil,
	}
}

func dictTypeError(input any) validationError {
	return validationError{
		Type:  "dict_type",
		Loc:   []any{"body"},
		Msg:   "Input should be a valid dictionary",
		Input: input,
	}
}

func stringTypeError(loc []any, input any) validationError {
	return validationError{
		Type:  "string_type",
		Loc:   loc,
		Msg:   "Input should be a valid string",
		Input: input,
	}
}

func intParsingError(raw string) validationError {
	return validationError{
		Type:  "int_parsing",
		Loc:   []any{"path", "segment_id"},
		Msg:   "Input should be a valid integer, unable to parse string as an integer",
		Input: raw,
	}
}

// parsePathSegmentID 对齐 FastAPI 的 int 路径参数：去首尾空白、
// 可选正负号、数字间单下划线；非法 → 422 int_parsing；超 int64
// → overflow=true（Python int 无界，查库不到行即 404，不报错）。
func parsePathSegmentID(raw string) (int64, bool, *validationError) {
	v, err := pyIntFromString(raw)
	if err != nil {
		if errors.Is(err, errPyIntOverflow) {
			return 0, true, nil
		}
		e := intParsingError(raw)
		return 0, false, &e
	}
	return v, false, nil
}

// ---- Body(...) 预解析（先于鉴权） ----

// bodyKind 是 Body 预解析的结果形态。
type bodyKind int

const (
	bodyUndefined bodyKind = iota // 空体：字段为 Undefined
	bodyRaw                       // 非 JSON 内容类型：值为原始字节串
	bodyJSON                      // 已按 JSON 解出值
)

// bodyParam 是路由层预解析的 Body 值（供 handler 做形状校验）。
type bodyParam struct {
	kind  bodyKind
	raw   string
	value any
}

type ctxBodyKey struct{}

// bodyFromContext 取 routeHandler 预解析的 Body（无则为 Undefined）。
func bodyFromContext(r *http.Request) bodyParam {
	if bp, ok := r.Context().Value(ctxBodyKey{}).(bodyParam); ok {
		return bp
	}
	return bodyParam{kind: bodyUndefined}
}

// parseBodyParam 对齐 FastAPI 0.162 的 Body 读取顺序
// （solve_dependencies 之前、独立于鉴权；strict_content_type
// 默认 True）：
// 之前、独立于鉴权）：
//   - 空体 → Undefined；
//   - 无 Content-Type → 原始字节串（不按 JSON 解析）；
//   - Content-Type 为 application/json 或 application/*+json
//     （大小写不敏感、忽略参数）→ 按 JSON 解析；
//   - 其余 → 值为原始字节串。
//
// JSON 语法错 → 422 json_invalid（先于鉴权返回，见 L12）。
func parseBodyParam(r *http.Request) (bodyParam, *validationError) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return bodyParam{}, nil
	}
	if len(raw) == 0 {
		return bodyParam{kind: bodyUndefined}, nil
	}
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		return bodyParam{kind: bodyRaw, raw: string(raw)}, nil
	}
	v, msg, pos := pyJSONDecode(raw)
	if msg != "" {
		e := jsonInvalidError(pos, msg)
		return bodyParam{}, &e
	}
	return bodyParam{kind: bodyJSON, value: v}, nil
}

// isJSONContentType 对齐 FastAPI 0.162 的判定（strict_content_type
// 默认 True）：无头 → 不按 JSON 解析；maintype application 且
// subtype 为 json 或以 +json 结尾 → JSON。
// maintype application 且 subtype 为 json 或以 +json 结尾 → JSON。
func isJSONContentType(ct string) bool {
	ct = strings.TrimSpace(ct)
	if ct == "" {
		return false
	}
	media := strings.TrimSpace(strings.SplitN(ct, ";", 2)[0])
	parts := strings.SplitN(strings.ToLower(media), "/", 2)
	if len(parts) != 2 {
		return false
	}
	if parts[0] != "application" {
		return false
	}
	return parts[1] == "json" || strings.HasSuffix(parts[1], "+json")
}

// bodyAsDict 对齐 Body(...) 的 dict 字段形状校验（鉴权之后、
// 与路径参数错误同批收集）：Undefined → missing；非 dict →
// dict_type；dict → 原样。
func (bp bodyParam) bodyAsDict() (map[string]any, *validationError) {
	switch bp.kind {
	case bodyUndefined:
		e := missingBodyError()
		return nil, &e
	case bodyRaw:
		e := dictTypeError(bp.raw)
		return nil, &e
	default:
		if m, ok := bp.value.(map[string]any); ok {
			return m, nil
		}
		e := dictTypeError(bp.value)
		return nil, &e
	}
}

// bodyEmbedString 对齐 Body("", embed=True) 的 str 字段：
// Undefined/原始字节 → 默认 ""；非对象 JSON → missing(group_id)；
// 对象缺 group_id → 默认 ""；group_id 非字符串 → string_type。
func (bp bodyParam) bodyEmbedString(name string) (string, *validationError) {
	switch bp.kind {
	case bodyUndefined, bodyRaw:
		return "", nil
	default:
		m, ok := bp.value.(map[string]any)
		if !ok {
			e := validationError{
				Type:  "missing",
				Loc:   []any{"body", name},
				Msg:   "Field required",
				Input: nil,
			}
			return "", &e
		}
		v, ok := m[name]
		if !ok {
			return "", nil
		}
		s, ok := v.(string)
		if !ok {
			e := stringTypeError([]any{"body", name}, v)
			return "", &e
		}
		return s, nil
	}
}

// readRatingBody 对齐 rate_item 的 request.json()：
//   - 空体/语法错 → failNow（500 在可见性之前，request.json()
//     在 _require_visible_item 之前读）；
//   - 数字/布尔/null → isScalar（request.json() 解出值后才进
//     可见性，500 在可见性之后）；
//   - 其余 → 原样返回解出值。
//
// 返回 (value, failNow, isScalar)。
func readRatingBody(r *http.Request) (any, bool, bool) {
	raw, err := io.ReadAll(r.Body)
	if err != nil || len(raw) == 0 {
		return nil, true, false
	}
	v, msg, _ := pyJSONDecode(raw)
	if msg != "" {
		return nil, true, false
	}
	switch v.(type) {
	case nil, bool, json.Number:
		return nil, false, true
	}
	return v, false, false
}
