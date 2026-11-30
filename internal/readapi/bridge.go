package readapi

import (
	"context"
	"net/http"
	"time"
)

// 本文件是第 5 步（协议面）与第 2 步（只读面）共用同一份基础实现的
// 导出桥：令牌校验、SystemConfig 热读、clientBaseURL 口径都只有
// readapi 这一套实现，internal/proto 经下列方法复用，不另立第二套
// 鉴权/配置语义。桥只做转发，不改变 readapi 自身任何行为。

// Authenticate 复用 requireUser 的令牌校验口径（候选令牌顺序、
// sha256 摘要查表、未吊销/未过期、用户须存在且 is_active，全败回
// 401 "Invalid access token")。成功返回 (user, 0, "")，失败返回
// (nil, status, detail)。
func (s *Server) Authenticate(ctx context.Context, r *http.Request) (*User, int, string) {
	u, herr := s.requireUser(ctx, r)
	if herr != nil {
		return nil, herr.status, herr.detail
	}
	return u, 0, ""
}

// ClientBaseURL 复用 _public_base_url 口径（EMBY_PUBLIC_URL 优先、
// 可信代理才采信 X-Forwarded-*、去默认端口）。
func (s *Server) ClientBaseURL(r *http.Request) string {
	return s.clientBaseURL(r)
}

// ConfigString 复用 SystemConfig 热读缓存口径（60 秒 TTL、行存在用
// 行值哪怕空串、读失败回 def）。
func (s *Server) ConfigString(ctx context.Context, key, def string) string {
	return s.store.configString(ctx, key, def)
}

// ServerID 返回 EMBY_SERVER_ID（缺省 aetrix-emby-server），与
// Python 的 SERVER_ID 同源。
func (s *Server) ServerID() string {
	return s.serverID
}

// IsoZ 导出 isoZ（proto 的 S3 DTO 用同一时间格式：6 位小数秒
// 补 0 成 7 位、无时区补 Z）。
func IsoZ(t *time.Time) string { return isoZ(t) }

// NowWall 导出 nowWall（proto 的 S3 写盘时间戳用同一墙钟口径：
// 本地墙钟数字重组为 UTC 位置，与 Python datetime.now() 同口径）。
func NowWall() time.Time { return nowWall() }

// InvalidateConfig 删掉 SystemConfig 热读缓存里指定键。S3 写配
// 置（剧集组选择）后立即失效，避免同进程 60 秒 TTL 内读到旧值；
// 与 Python write_values 的 invalidate 同点位。
func (s *Server) InvalidateConfig(key string) {
	s.store.invalidateConfig(key)
}
