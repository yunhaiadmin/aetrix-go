package biz

import (
	"net/http"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/pyjson"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// writeJSON/writeDetail 委托 httpx 唯一实现（批 13a 合一）。
func writeJSON(w http.ResponseWriter, status int, v any) { httpx.WriteJSON(w, status, v) }

// writeDetail biz 面出口：401/422 套错误信封（批 11c，detail
// 原文案保留 + code/message/request_id）；其余状态走 httpx
// （5xx 信封、其它 4xx 逐字节不变）。proto/readapi 协议面不经
// 此函数，形状不受影响。
func writeDetail(w http.ResponseWriter, status int, msg string) {
	switch status {
	case http.StatusUnauthorized:
		writeCodedError(w, status, httpx.CodeUnauthorized, msg)
	case http.StatusUnprocessableEntity:
		writeCodedError(w, status, httpx.CodeValidationFailed, msg)
	default:
		httpx.WriteDetail(w, status, msg)
	}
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

// ---- 保序 JSON 的同义别名与薄封装 ----
//
// 保序对象（PyObj）、数字字面保真（PyNum）、CPython 兼容解析
// （ParsePyJSON）与 str() 渲染（PyStr）的实现已移入
// internal/biz/pyjson——叶子包，只依赖标准库。biz 内历史调用点近
// 两千处，这里保留类型别名与薄封装让包边界先立起来、调用方零改动；
// 新代码直接 import pyjson。
//
// 别名是 Go 的类型别名（=），不是新类型：*PyObj 与 *pyjson.Obj 是
// 同一个类型，方法、字段与序列化口径完全一致，不存在两套实现。

type (
	// PyObj 是保序 JSON 对象（pyjson.Obj 的同义别名）。
	PyObj = pyjson.Obj
	// PyNum 是 JSON 数字的字面保真形态（pyjson.Num 的同义别名）。
	PyNum = pyjson.Num
	// JSONError 是 CPython json.JSONDecodeError 形态（同义别名）。
	JSONError = pyjson.Error
)

func newPyObj() *PyObj { return pyjson.New() }

// ParsePyJSON 解析 JSON 文本，值形态：nil / bool / string / PyNum /
// []any / *PyObj（保序）；失败回 *JSONError（消息与位置按 CPython 口径）。
func ParsePyJSON(data []byte) (any, *JSONError) { return pyjson.Parse(data) }

// PyStr 对齐 Python str() 对 JSON 标量的渲染。
func PyStr(v any) string { return pyjson.Str(v) }

// jsonValueForDetail 把 ParsePyJSON 的值转成 writeJSON 可渲染的形态
// （422 detail 的 input 回显用）。
func jsonValueForDetail(v any) any { return pyjson.ValueForDetail(v) }

// pyFloatStr / pyNumStr 是 Python 浮点渲染（pyjson.FloatStr / NumStr）
// 的同义封装，供既有调用点沿用。
func pyFloatStr(f float64) string { return pyjson.FloatStr(f) }

func pyNumStr(raw string) string { return pyjson.NumStr(raw) }

// marshalJSONValue 是 pyjson.MarshalValue 的同义封装（按 PyObj/PyNum
// 口径序列化单值）。
func marshalJSONValue(v any) ([]byte, error) { return pyjson.MarshalValue(v) }
