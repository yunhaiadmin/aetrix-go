package pyvalidate

import (
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/pyjson"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件是 pydantic v2 / FastAPI 的请求校验口径复刻（S2 起）：
// S2 的请求模型多，逐个端点手写校验必漂移，收敛成一个小型校验
// 器。只覆盖 S2 模型用到的形态：str（min/max_length 按码点计）、
// int（lax 强制转换）、bool（lax）、dict、Optional（可空）。
// 错误形状 {type, loc, msg, input, ctx?} 与 ValidationError 一致；
// 多字段错误按模型声明序收集后一次返回（pydantic 口径）。

type FieldKind int

const (
	KindStr FieldKind = iota
	KindInt
	KindBool
	KindDict
	KindAny
)

type FieldSpec struct {
	Name     string
	Kind     FieldKind
	Optional bool // 允许显式 null（Optional[X]）
	HasDef   bool
	Def      any
	MinLen   int // str 专用，-1 = 不限
	MaxLen   int
}

func StrField(name string, minLen, maxLen int) FieldSpec {
	return FieldSpec{Name: name, Kind: KindStr, MinLen: minLen, MaxLen: maxLen}
}

func OptStrField(name string, maxLen int) FieldSpec {
	return FieldSpec{Name: name, Kind: KindStr, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: maxLen}
}

func ReqStrField(name string) FieldSpec {
	return FieldSpec{Name: name, Kind: KindStr, MinLen: -1, MaxLen: -1}
}

func IntField(name string, def int64, hasDef bool) FieldSpec {
	return FieldSpec{Name: name, Kind: KindInt, HasDef: hasDef, Def: def, MinLen: -1, MaxLen: -1}
}

func DefStrField(name, def string, minLen, maxLen int) FieldSpec {
	return FieldSpec{Name: name, Kind: KindStr, HasDef: true, Def: def, MinLen: minLen, MaxLen: maxLen}
}

func OptBoolField(name string) FieldSpec {
	return FieldSpec{Name: name, Kind: KindBool, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1}
}

func ReqBoolField(name string) FieldSpec {
	return FieldSpec{Name: name, Kind: KindBool, MinLen: -1, MaxLen: -1}
}

func BoolField(name string, def bool) FieldSpec {
	return FieldSpec{Name: name, Kind: KindBool, HasDef: true, Def: def, MinLen: -1, MaxLen: -1}
}

func DictField(name string, optional bool) FieldSpec {
	return FieldSpec{Name: name, Kind: KindDict, Optional: optional, HasDef: optional, MinLen: -1, MaxLen: -1}
}

// ParseModelBody 读请求体并按 PyObj 形态返回（空体 missing、坏
// JSON json_invalid、非 dict dict_type，与 parseDictBody 同口径）。
func ParseModelBody(w http.ResponseWriter, r *http.Request) (*pyjson.Obj, bool) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if len(raw) == 0 {
		ValidationError(w, "missing", []any{"body"}, "Field required", nil, "")
		return nil, false
	}
	v, jerr := pyjson.Parse(raw)
	if jerr != nil {
		ValidationError(w, "json_invalid", []any{"body", jerr.Pos},
			"JSON decode error", pyjson.New(), jerr.Msg)
		return nil, false
	}
	obj, ok := v.(*pyjson.Obj)
	if !ok {
		ValidationError(w, "dict_type", []any{"body"},
			"Input should be a valid dictionary", v, "")
		return nil, false
	}
	return obj, true
}

type FieldError struct {
	Typ   string
	Loc   []any
	Msg   string
	Input any
	Ctx   map[string]any
}

func WriteFieldErrors(w http.ResponseWriter, errs []FieldError) {
	items := make([]any, 0, len(errs))
	for _, e := range errs {
		inner := pyjson.New()
		inner.Set("type", e.Typ)
		inner.Set("loc", e.Loc)
		inner.Set("msg", e.Msg)
		inner.Set("input", e.Input)
		if e.Ctx != nil {
			c := pyjson.New()
			for k, v := range e.Ctx {
				c.Set(k, v)
			}
			inner.Set("ctx", c)
		}
		items = append(items, inner)
	}
	outer := pyjson.New()
	outer.Set("detail", items)
	httpx.WriteJSON(w, 422, outer)
}

// ValidationError 是单字段的 WriteFieldErrors（批 13b 合一，
// 字节形状不变：ctx 单键 {"error": ...}）。
func ValidationError(w http.ResponseWriter, typ string, loc []any, msg string, input any, ctxErr string) {
	fe := FieldError{Typ: typ, Loc: loc, Msg: msg, Input: input}
	if ctxErr != "" {
		fe.Ctx = map[string]any{"error": ctxErr}
	}
	WriteFieldErrors(w, []FieldError{fe})
}

// ValidateFields 按 specs 顺序校验 obj，返回归一化值表（str→
// string、int→int64、bool→bool、dict→*pyjson.Obj、缺省/可空→def/nil）。
// 任一字段出错 → 写 422（全部错误）并返回 ok=false。
func ValidateFields(w http.ResponseWriter, obj *pyjson.Obj, specs []FieldSpec) (map[string]any, bool) {
	out, errs := ValidateFieldsCollect(obj, specs)
	if len(errs) > 0 {
		WriteFieldErrors(w, errs)
		return nil, false
	}
	return out, true
}

// ValidateFieldsCollect 同 ValidateFields 但不写响应，返回错误集
// （供需要把 query 与 body 错误聚合一次返回的端点用）。
func ValidateFieldsCollect(obj *pyjson.Obj, specs []FieldSpec) (map[string]any, []FieldError) {
	out := make(map[string]any, len(specs))
	var errs []FieldError
	for _, spec := range specs {
		raw, present := obj.Vals[spec.Name]
		loc := []any{"body", spec.Name}
		if !present {
			if spec.HasDef {
				out[spec.Name] = spec.Def
				continue
			}
			if spec.Optional {
				// Optional 字段缺省 = None（pydantic 口径）。
				out[spec.Name] = nil
				continue
			}
			errs = append(errs, FieldError{
				Typ: "missing", Loc: loc, Msg: "Field required", Input: obj,
			})
			continue
		}
		if raw == nil {
			if spec.Optional {
				out[spec.Name] = nil
				continue
			}
			// 非可空字段收到 null：按类型报各自的 type 错误。
			switch spec.Kind {
			case KindStr:
				errs = append(errs, FieldError{Typ: "string_type", Loc: loc, Msg: "Input should be a valid string", Input: nil})
			case KindInt:
				errs = append(errs, FieldError{Typ: "int_type", Loc: loc, Msg: "Input should be a valid integer", Input: nil})
			case KindBool:
				errs = append(errs, FieldError{Typ: "bool_type", Loc: loc, Msg: "Input should be a valid boolean", Input: nil})
			case KindDict:
				errs = append(errs, FieldError{Typ: "dict_type", Loc: loc, Msg: "Input should be a valid dictionary", Input: nil})
			default:
				out[spec.Name] = nil
			}
			continue
		}
		switch spec.Kind {
		case KindStr:
			s, ok := raw.(string)
			if !ok {
				errs = append(errs, FieldError{Typ: "string_type", Loc: loc, Msg: "Input should be a valid string", Input: raw})
				continue
			}
			n := utf8.RuneCountInString(s)
			if spec.MinLen >= 0 && n < spec.MinLen {
				errs = append(errs, FieldError{
					Typ: "string_too_short", Loc: loc,
					Msg:   "String should have at least " + Itoa(spec.MinLen) + " characters",
					Input: raw, Ctx: map[string]any{"min_length": spec.MinLen},
				})
				continue
			}
			if spec.MaxLen >= 0 && n > spec.MaxLen {
				errs = append(errs, FieldError{
					Typ: "string_too_long", Loc: loc,
					Msg:   "String should have at most " + Itoa(spec.MaxLen) + " characters",
					Input: raw, Ctx: map[string]any{"max_length": spec.MaxLen},
				})
				continue
			}
			out[spec.Name] = s
		case KindInt:
			if IsFractionalNumber(raw) {
				errs = append(errs, FieldError{
					Typ: "int_from_float", Loc: loc,
					Msg:   "Input should be a valid integer, got a number with a fractional part",
					Input: raw,
				})
			} else if n, ok := LaxInt(raw); ok {
				out[spec.Name] = n
			} else if _, isStr := raw.(string); isStr {
				// pydantic：字符串解析失败是 int_parsing（与其它
				// 类型的 int_type 分开），S3 fill-config 对拍实证。
				errs = append(errs, FieldError{
					Typ: "int_parsing", Loc: loc,
					Msg:   "Input should be a valid integer, unable to parse string as an integer",
					Input: raw,
				})
			} else {
				errs = append(errs, FieldError{Typ: "int_type", Loc: loc, Msg: "Input should be a valid integer", Input: raw})
			}
		case KindBool:
			if b, ok := LaxBool(raw); ok {
				out[spec.Name] = b
			} else {
				errs = append(errs, FieldError{Typ: "bool_type", Loc: loc, Msg: "Input should be a valid boolean", Input: raw})
			}
		case KindDict:
			if _, ok := raw.(*pyjson.Obj); ok {
				out[spec.Name] = raw
			} else {
				errs = append(errs, FieldError{Typ: "dict_type", Loc: loc, Msg: "Input should be a valid dictionary", Input: raw})
			}
		default:
			out[spec.Name] = raw
		}
	}
	if len(errs) > 0 {
		return nil, errs
	}
	return out, nil
}

// Itoa 是十进制整数渲染（校验错误文案用）。
func Itoa(n int) string {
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

// LaxInt 对齐 pydantic int 的 lax 转换：bool→1/0、整数型数值、
// 整数串（int() 口径）；带小数部分的数值单独报 int_from_float。
func LaxInt(v any) (int64, bool) {
	switch t := v.(type) {
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	case pyjson.Num:
		return t.Int64()
	case string:
		return webauth.PyIntFromString(t)
	}
	return 0, false
}

func IsFractionalNumber(v any) bool {
	if n, ok := v.(pyjson.Num); ok {
		f, err := strconv.ParseFloat(n.Raw, 64)
		if err != nil {
			return false
		}
		return f != math.Trunc(f)
	}
	return false
}

// LaxBool 对齐 pydantic bool 的 lax 转换。
func LaxBool(v any) (bool, bool) {
	switch t := v.(type) {
	case bool:
		return t, true
	case pyjson.Num:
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

// ParseIntParam 对齐 FastAPI 路径/查询 int 参数解析失败的 422
// （int_parsing）。ok=false 时响应已写。
func ParseIntParam(w http.ResponseWriter, raw string, loc []any) (int64, bool) {
	if n, ok := webauth.PyIntFromString(raw); ok {
		return n, true
	}
	WriteFieldErrors(w, []FieldError{{
		Typ: "int_parsing", Loc: loc,
		Msg:   "Input should be a valid integer, unable to parse string as an integer",
		Input: raw,
	}})
	return 0, false
}

// RequireQuery 取必填查询参数（缺失 → 422 missing，loc 为
// ["query", name]、input 为 null）。
func RequireQuery(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	vals, present := r.URL.Query()[name]
	if !present || len(vals) == 0 {
		WriteFieldErrors(w, []FieldError{{
			Typ: "missing", Loc: []any{"query", name}, Msg: "Field required", Input: nil,
		}})
		return "", false
	}
	return vals[0], true
}
