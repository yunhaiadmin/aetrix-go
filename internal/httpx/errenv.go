package httpx

import (
	"bytes"
	"encoding/json"
	"net/http"
)

// 错误信封（工程攻坚批 11a）：5xx 统一形状
// {"detail": <原文案>, "code": <稳定机器码>, "message": <原文案>,
//
//	"request_id": <追踪 id>}。
//
// 为什么 detail 与 message 同文案并存：前端 toUserMessage /
// toAdminError 透传 detail 人话、按状态码定语义（功能不丢的红线），
// detail 必须逐字保留；message/code 是给新调用方的稳定面——
// 以后前端迁到读 code/message 后，detail 才可退役。request_id
// 与 X-Request-Id 响应头、服务端日志同值，用户报障时拿它定位。
//
// 非 5xx：401 unauthorized 与 422 validation_failed 由 biz 面
// writeDetail 套信封（批 11c）；httpx.WriteDetail 本身仍只套
// 5xx——proto/readapi 协议面 4xx 形状有第三方客户端依赖，不动。
//
// 码表口径：小写蛇形、只增不改名（改名等于删码）；钱包面既有
// bad_rate / bad_idempotency_key 等 4xx 码不在本表内、原样保留，
// 后续批次再并入词表。同一 handler 内不同失败点必须不同码——
// 调用方用 WriteError 传具体码；DefaultCodeFor 只是存量含糊文案
// 的兜底分类，不是终点。
// HTTPError 是带状态码的 detail 错误（FastAPI HTTPException
// 形状），biz/readapi 两面唯一实现（批 13b 合一：原两份
// {status, detail} 逐字段等价）。渲染出口各面不同（biz 401/422
// 套信封、readapi 流式写出带尾换行），类型合一不改渲染口径。
// workers/altmeta 的同名类型是出站客户端错误（status 可为 0、
// 字段 msg），语义不同，不并入。
type HTTPError struct {
	Status int
	Detail string
}

func (e *HTTPError) Error() string { return e.Detail }

const (
	CodeInternalError    = "internal_error"    // 未分类的服务端失败（兜底）
	CodeQueryFailed      = "query_failed"      // 读查询失败
	CodeSaveFailed       = "save_failed"       // 写库/保存失败
	CodeOperationFailed  = "operation_failed"  // 操作执行失败（未细分）
	CodeServiceBusy      = "service_busy"      // 过载/繁忙，可重试
	CodeDBUnavailable    = "db_unavailable"    // 数据库不可用
	CodeTxCommitFailed   = "tx_commit_failed"  // 事务提交失败
	CodeUpstreamFailed   = "upstream_failed"   // 上游服务（TMDB/网盘/支付网关等）失败
	CodeUnauthorized     = "unauthorized"      // 401 未登录/凭证无效（biz 面）
	CodeValidationFailed = "validation_failed" // 422 参数校验失败（biz 面）
)

// DefaultCodeFor 给存量含糊 500 文案一个兜底分类码；非 5xx 返回
// ""（本批不套信封）。具体失败点应改走 WriteError 传专属码，
// 逐批替换后本函数的覆盖面只会缩小。
func DefaultCodeFor(status int, message string) string {
	if status < 500 {
		return ""
	}
	switch message {
	case "查询失败":
		return CodeQueryFailed
	case "保存失败":
		return CodeSaveFailed
	case "操作失败":
		return CodeOperationFailed
	case "服务繁忙":
		return CodeServiceBusy
	default:
		return CodeInternalError
	}
}

// WriteError 写 5xx 错误信封。request_id 优先取 RequestID 中间件
// 已写入响应头的 X-Request-Id（与日志同值）；中间件不在场时
// 现场生成并回填响应头，保证 500 永远带 id。
func WriteError(w http.ResponseWriter, status int, code, message string) {
	rid := w.Header().Get(RequestIDHeader)
	if rid == "" {
		rid = NewRequestID()
		w.Header().Set(RequestIDHeader, rid)
	}
	// 手拼保序：detail 第一（老解析器/对拍按前缀读不变），
	// 字符串经 json.Marshal 转义但不转义 HTML（与 writeJSON 同口径，
	// Marshal 默认转义 <>&，故用 Encoder 关 EscapeHTML）。
	var buf bytes.Buffer
	buf.WriteString(`{"detail":`)
	writeJSONString(&buf, message)
	buf.WriteString(`,"code":`)
	writeJSONString(&buf, code)
	buf.WriteString(`,"message":`)
	writeJSONString(&buf, message)
	buf.WriteString(`,"request_id":`)
	writeJSONString(&buf, rid)
	buf.WriteByte('}')
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func writeJSONString(buf *bytes.Buffer, s string) {
	var tmp bytes.Buffer
	enc := json.NewEncoder(&tmp)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	buf.Write(bytes.TrimSuffix(tmp.Bytes(), []byte("\n")))
}
