package biz

import (
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

// 本文件是 pydantic v2 / FastAPI 的请求校验口径复刻（S2 起）：
// S2 的请求模型多，逐个端点手写校验必漂移，收敛成一个小型校验
// 器。只覆盖 S2 模型用到的形态：str（min/max_length 按码点计）、
// int（lax 强制转换）、bool（lax）、dict、Optional（可空）。
// 错误形状 {type, loc, msg, input, ctx?} 与 validationError 一致；
// 多字段错误按模型声明序收集后一次返回（pydantic 口径）。

type fieldKind int

const (
	kindStr fieldKind = iota
	kindInt
	kindBool
	kindDict
	kindAny
)

type fieldSpec struct {
	name     string
	kind     fieldKind
	optional bool // 允许显式 null（Optional[X]）
	hasDef   bool
	def      any
	minLen   int // str 专用，-1 = 不限
	maxLen   int
}

func strField(name string, minLen, maxLen int) fieldSpec {
	return fieldSpec{name: name, kind: kindStr, minLen: minLen, maxLen: maxLen}
}

func optStrField(name string, maxLen int) fieldSpec {
	return fieldSpec{name: name, kind: kindStr, optional: true, hasDef: true, def: nil, minLen: -1, maxLen: maxLen}
}

func reqStrField(name string) fieldSpec {
	return fieldSpec{name: name, kind: kindStr, minLen: -1, maxLen: -1}
}

func intField(name string, def int64, hasDef bool) fieldSpec {
	return fieldSpec{name: name, kind: kindInt, hasDef: hasDef, def: def, minLen: -1, maxLen: -1}
}

func defStrField(name, def string, minLen, maxLen int) fieldSpec {
	return fieldSpec{name: name, kind: kindStr, hasDef: true, def: def, minLen: minLen, maxLen: maxLen}
}

func optBoolField(name string) fieldSpec {
	return fieldSpec{name: name, kind: kindBool, optional: true, hasDef: true, def: nil, minLen: -1, maxLen: -1}
}

func reqBoolField(name string) fieldSpec {
	return fieldSpec{name: name, kind: kindBool, minLen: -1, maxLen: -1}
}

func boolField(name string, def bool) fieldSpec {
	return fieldSpec{name: name, kind: kindBool, hasDef: true, def: def, minLen: -1, maxLen: -1}
}

func dictField(name string, optional bool) fieldSpec {
	return fieldSpec{name: name, kind: kindDict, optional: optional, hasDef: optional, minLen: -1, maxLen: -1}
}

// parseModelBody 读请求体并按 PyObj 形态返回（空体 missing、坏
// JSON json_invalid、非 dict dict_type，与 parseDictBody 同口径）。
func parseModelBody(w http.ResponseWriter, r *http.Request) (*PyObj, bool) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if len(raw) == 0 {
		validationError(w, "missing", []any{"body"}, "Field required", nil, "")
		return nil, false
	}
	v, jerr := ParsePyJSON(raw)
	if jerr != nil {
		validationError(w, "json_invalid", []any{"body", jerr.Pos},
			"JSON decode error", newPyObj(), jerr.Msg)
		return nil, false
	}
	obj, ok := v.(*PyObj)
	if !ok {
		validationError(w, "dict_type", []any{"body"},
			"Input should be a valid dictionary", v, "")
		return nil, false
	}
	return obj, true
}

type fieldError struct {
	typ   string
	loc   []any
	msg   string
	input any
	ctx   map[string]any
}

func writeFieldErrors(w http.ResponseWriter, errs []fieldError) {
	items := make([]any, 0, len(errs))
	for _, e := range errs {
		inner := newPyObj()
		inner.Set("type", e.typ)
		inner.Set("loc", e.loc)
		inner.Set("msg", e.msg)
		inner.Set("input", e.input)
		if e.ctx != nil {
			c := newPyObj()
			for k, v := range e.ctx {
				c.Set(k, v)
			}
			inner.Set("ctx", c)
		}
		items = append(items, inner)
	}
	outer := newPyObj()
	outer.Set("detail", items)
	writeJSON(w, 422, outer)
}

// validateFields 按 specs 顺序校验 obj，返回归一化值表（str→
// string、int→int64、bool→bool、dict→*PyObj、缺省/可空→def/nil）。
// 任一字段出错 → 写 422（全部错误）并返回 ok=false。
func validateFields(w http.ResponseWriter, obj *PyObj, specs []fieldSpec) (map[string]any, bool) {
	out, errs := validateFieldsCollect(obj, specs)
	if len(errs) > 0 {
		writeFieldErrors(w, errs)
		return nil, false
	}
	return out, true
}

// validateFieldsCollect 同 validateFields 但不写响应，返回错误集
// （供需要把 query 与 body 错误聚合一次返回的端点用）。
func validateFieldsCollect(obj *PyObj, specs []fieldSpec) (map[string]any, []fieldError) {
	out := make(map[string]any, len(specs))
	var errs []fieldError
	for _, spec := range specs {
		raw, present := obj.Vals[spec.name]
		loc := []any{"body", spec.name}
		if !present {
			if spec.hasDef {
				out[spec.name] = spec.def
				continue
			}
			if spec.optional {
				// Optional 字段缺省 = None（pydantic 口径）。
				out[spec.name] = nil
				continue
			}
			errs = append(errs, fieldError{
				typ: "missing", loc: loc, msg: "Field required", input: obj,
			})
			continue
		}
		if raw == nil {
			if spec.optional {
				out[spec.name] = nil
				continue
			}
			// 非可空字段收到 null：按类型报各自的 type 错误。
			switch spec.kind {
			case kindStr:
				errs = append(errs, fieldError{typ: "string_type", loc: loc, msg: "Input should be a valid string", input: nil})
			case kindInt:
				errs = append(errs, fieldError{typ: "int_type", loc: loc, msg: "Input should be a valid integer", input: nil})
			case kindBool:
				errs = append(errs, fieldError{typ: "bool_type", loc: loc, msg: "Input should be a valid boolean", input: nil})
			case kindDict:
				errs = append(errs, fieldError{typ: "dict_type", loc: loc, msg: "Input should be a valid dictionary", input: nil})
			default:
				out[spec.name] = nil
			}
			continue
		}
		switch spec.kind {
		case kindStr:
			s, ok := raw.(string)
			if !ok {
				errs = append(errs, fieldError{typ: "string_type", loc: loc, msg: "Input should be a valid string", input: raw})
				continue
			}
			n := utf8.RuneCountInString(s)
			if spec.minLen >= 0 && n < spec.minLen {
				errs = append(errs, fieldError{
					typ: "string_too_short", loc: loc,
					msg:   "String should have at least " + itoa(spec.minLen) + " characters",
					input: raw, ctx: map[string]any{"min_length": spec.minLen},
				})
				continue
			}
			if spec.maxLen >= 0 && n > spec.maxLen {
				errs = append(errs, fieldError{
					typ: "string_too_long", loc: loc,
					msg:   "String should have at most " + itoa(spec.maxLen) + " characters",
					input: raw, ctx: map[string]any{"max_length": spec.maxLen},
				})
				continue
			}
			out[spec.name] = s
		case kindInt:
			if isFractionalNumber(raw) {
				errs = append(errs, fieldError{
					typ: "int_from_float", loc: loc,
					msg:   "Input should be a valid integer, got a number with a fractional part",
					input: raw,
				})
			} else if n, ok := laxInt(raw); ok {
				out[spec.name] = n
			} else if _, isStr := raw.(string); isStr {
				// pydantic：字符串解析失败是 int_parsing（与其它
				// 类型的 int_type 分开），S3 fill-config 对拍实证。
				errs = append(errs, fieldError{
					typ: "int_parsing", loc: loc,
					msg:   "Input should be a valid integer, unable to parse string as an integer",
					input: raw,
				})
			} else {
				errs = append(errs, fieldError{typ: "int_type", loc: loc, msg: "Input should be a valid integer", input: raw})
			}
		case kindBool:
			if b, ok := laxBool(raw); ok {
				out[spec.name] = b
			} else {
				errs = append(errs, fieldError{typ: "bool_type", loc: loc, msg: "Input should be a valid boolean", input: raw})
			}
		case kindDict:
			if _, ok := raw.(*PyObj); ok {
				out[spec.name] = raw
			} else {
				errs = append(errs, fieldError{typ: "dict_type", loc: loc, msg: "Input should be a valid dictionary", input: raw})
			}
		default:
			out[spec.name] = raw
		}
	}
	if len(errs) > 0 {
		return nil, errs
	}
	return out, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// laxInt 对齐 pydantic int 的 lax 转换：bool→1/0、整数型数值、
// 整数串（int() 口径）；带小数部分的数值单独报 int_from_float。
func laxInt(v any) (int64, bool) {
	switch t := v.(type) {
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	case PyNum:
		return t.Int64()
	case string:
		return pyIntStrict(t)
	}
	return 0, false
}

func isFractionalNumber(v any) bool {
	if n, ok := v.(PyNum); ok {
		f, err := strconv.ParseFloat(n.Raw, 64)
		if err != nil {
			return false
		}
		return f != math.Trunc(f)
	}
	return false
}

// laxBool 对齐 pydantic bool 的 lax 转换。
func laxBool(v any) (bool, bool) {
	switch t := v.(type) {
	case bool:
		return t, true
	case PyNum:
		if n, ok := t.Int64(); ok {
			if n == 0 {
				return false, true
			}
			if n == 1 {
				return true, true
			}
		}
		return false, false
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "true", "1", "yes", "on", "t", "y":
			return true, true
		case "false", "0", "no", "off", "f", "n":
			return false, true
		}
	}
	return false, false
}

// parseIntParam 对齐 FastAPI 路径/查询 int 参数解析失败的 422
// （int_parsing）。ok=false 时响应已写。
func parseIntParam(w http.ResponseWriter, raw string, loc []any) (int64, bool) {
	if n, ok := pyIntStrict(raw); ok {
		return n, true
	}
	writeFieldErrors(w, []fieldError{{
		typ: "int_parsing", loc: loc,
		msg:   "Input should be a valid integer, unable to parse string as an integer",
		input: raw,
	}})
	return 0, false
}

// requireQuery 取必填查询参数（缺失 → 422 missing，loc 为
// ["query", name]、input 为 null）。
func requireQuery(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	vals, present := r.URL.Query()[name]
	if !present || len(vals) == 0 {
		writeFieldErrors(w, []fieldError{{
			typ: "missing", loc: []any{"query", name}, msg: "Field required", input: nil,
		}})
		return "", false
	}
	return vals[0], true
}
