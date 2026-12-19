package biz

import (
	"net/http"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/pyvalidate"
)

// pydantic v2 / FastAPI 请求校验器（internal/biz/pyvalidate）的 biz 兼容层。
// 校验规则、422 响应形状与全部解析逻辑都在子包；这里只保留同义类型
// 别名、函数薄封装与 biz 侧的 fieldError 传输类型（历史调用点近千处，
// 让包边界先立起来、调用方零改动，与 pyjson / geoip 同形态）。新代码
// 直接 import pyvalidate。

type (
	fieldSpec = pyvalidate.FieldSpec
	fieldKind = pyvalidate.FieldKind
)

const (
	kindStr  = pyvalidate.KindStr
	kindInt  = pyvalidate.KindInt
	kindBool = pyvalidate.KindBool
	kindDict = pyvalidate.KindDict
	kindAny  = pyvalidate.KindAny

	KindStr  = pyvalidate.KindStr
	KindInt  = pyvalidate.KindInt
	KindBool = pyvalidate.KindBool
	KindDict = pyvalidate.KindDict
	KindAny  = pyvalidate.KindAny
)

var (
	strField           = pyvalidate.StrField
	optStrField        = pyvalidate.OptStrField
	reqStrField        = pyvalidate.ReqStrField
	intField           = pyvalidate.IntField
	defStrField        = pyvalidate.DefStrField
	optBoolField       = pyvalidate.OptBoolField
	reqBoolField       = pyvalidate.ReqBoolField
	boolField          = pyvalidate.BoolField
	dictField          = pyvalidate.DictField
	parseModelBody     = pyvalidate.ParseModelBody
	validateFields     = pyvalidate.ValidateFields
	parseIntParam      = pyvalidate.ParseIntParam
	requireQuery       = pyvalidate.RequireQuery
	validationError    = pyvalidate.ValidationError
	laxInt             = pyvalidate.LaxInt
	isFractionalNumber = pyvalidate.IsFractionalNumber
	laxBool            = pyvalidate.LaxBool
)

// fieldError 是 biz 侧沿用的小写字段错误形态（历史字面量直接构造）。
// 写出时转成 pyvalidate.FieldError 走子包唯一实现。
type fieldError struct {
	typ   string
	loc   []any
	msg   string
	input any
	ctx   map[string]any
}

func toPyvalidateErrors(errs []fieldError) []pyvalidate.FieldError {
	out := make([]pyvalidate.FieldError, 0, len(errs))
	for _, e := range errs {
		out = append(out, pyvalidate.FieldError{Typ: e.typ, Loc: e.loc, Msg: e.msg, Input: e.input, Ctx: e.ctx})
	}
	return out
}

func fromPyvalidateErrors(errs []pyvalidate.FieldError) []fieldError {
	out := make([]fieldError, 0, len(errs))
	for _, e := range errs {
		out = append(out, fieldError{typ: e.Typ, loc: e.Loc, msg: e.Msg, input: e.Input, ctx: e.Ctx})
	}
	return out
}

// itoa 是 pyvalidate.Itoa 的薄封装（biz 历史调用点沿用）。
func itoa(n int) string { return pyvalidate.Itoa(n) }

// writeFieldErrors 写 FastAPI 422 字段错误（唯一实现见 pyvalidate）。
func writeFieldErrors(w http.ResponseWriter, errs []fieldError) {
	pyvalidate.WriteFieldErrors(w, toPyvalidateErrors(errs))
}

// validateFieldsCollect 同 validateFields 但不写响应，返回 biz 形态错误集。
func validateFieldsCollect(obj *PyObj, specs []fieldSpec) (map[string]any, []fieldError) {
	out, errs := pyvalidate.ValidateFieldsCollect(obj, specs)
	return out, fromPyvalidateErrors(errs)
}
