// Package httpserver 是 Go 骨架的 HTTP 入口。第 0 步只提供健康端点，
// 响应形状与现行 Python /api/health 的未授权最小存活体逐字对齐：
// {"status": ..., "service": "em", "timestamp": <本地 ISO 时间>}。
//
// 注意：Python 侧的 status 由 health_report 依据真实指标判定
// （healthy/degraded/unhealthy）；骨架阶段还没有采集器，恒回 healthy，
// 真实判定随后续步骤落地，禁止把这里的恒值当成已对齐的行为。
package httpserver

import (
	"encoding/json"
	"net/http"
	"time"
)

// ServiceName 与现行口径一致（部署自检按 "service":"em" 一并判读）。
const ServiceName = "em"

// HealthResponse 是健康端点的响应体。
type HealthResponse struct {
	Status    string `json:"status"`
	Service   string `json:"service"`
	Timestamp string `json:"timestamp"`
}

// NewHealthResponse 生成当前时刻的健康响应（时间格式对齐 Python
// datetime.now().isoformat()：本地时间、无时区后缀、微秒精度）。
func NewHealthResponse() HealthResponse {
	return HealthResponse{
		Status:    "healthy",
		Service:   ServiceName,
		Timestamp: time.Now().Format("2006-01-02T15:04:05.999999"),
	}
}

// NewMux 返回骨架服务的路由表。
func NewMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(NewHealthResponse())
	})
	return mux
}
