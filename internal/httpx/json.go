package httpx

import (
	"bytes"
	"encoding/json"
	"net/http"
)

// WriteJSON 是全仓唯一的 JSON 响应写出（工程攻坚批 13a：biz/
// proto 两份合一，取 proto 口径）。形状对齐 Starlette
// JSONResponse：紧凑分隔符、不转义 HTML、无尾随换行；编码失败
// 回 500 错误信封（biz 旧口径是忽略错误写残体——编码失败只会
// 来自不可序列化 payload，属服务端 bug，回信封更可定位）。
// readapi 的流式版（先写头、带尾换行）字节形状不同，未并入。
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		WriteError(w, http.StatusInternalServerError, CodeInternalError, "Internal Server Error")
		return
	}
	body := bytes.TrimRight(buf.Bytes(), "\n")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// WriteDetail 写 FastAPI HTTPException 形状 {"detail": msg}；
// 5xx 走批 11a 错误信封，非 5xx 逐字节不变。
func WriteDetail(w http.ResponseWriter, status int, msg string) {
	if code := DefaultCodeFor(status, msg); code != "" {
		WriteError(w, status, code, msg)
		return
	}
	WriteJSON(w, status, struct {
		Detail string `json:"detail"`
	}{Detail: msg})
}

// StripNulls 递归删 map 的 nil 键、list 保留元素递归（批 13a：
// readapi/proto 两份合一，取 proto 的多分支版，含 []map[string]any）。
func StripNulls(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			if e == nil {
				continue
			}
			out[k] = StripNulls(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = StripNulls(e)
		}
		return out
	case []map[string]any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = StripNulls(e)
		}
		return out
	default:
		return v
	}
}
