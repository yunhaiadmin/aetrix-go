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

// Authenticate 是 get_emby_user 的全保真校验（第 5 步 S6 收敛的
// 唯一实现，见 auth_full.go）：HTTPBearer 腿 → resolve_token 回落
// （_token_from_request 第一个候选定生死）、token_is_usable、
// 用户须存在且 is_active，并带 Python 原有的写副作用
// （last_used_at 节流写 + touch_device）与 5 秒正结论缓存
// （DV-33）。成功返回 (user, 0, "")，失败返回 (nil, status,
// detail)，全败 401 "Invalid access token"。
func (s *Server) Authenticate(ctx context.Context, r *http.Request) (*User, int, string) {
	u, herr := s.authenticateFull(ctx, r)
	if herr != nil {
		return nil, herr.status, herr.detail
	}
	return u, 0, ""
}

// AuthenticateMixed 是 get_admin_or_emby_user（JWT 接触点①）：
// JWT 优先（HS256 + 新鲜度 + 吊销 fail-closed）、Emby 令牌回落，
// 全败 401 "未提供认证凭证"。供门户/EA 混合面在第 6 步收口时
// 消费，协议面本身不接受 JWT（get_emby_user 口径不变）。
func (s *Server) AuthenticateMixed(ctx context.Context, r *http.Request) (*User, int, string) {
	u, herr := s.authenticateMixed(ctx, r)
	if herr != nil {
		return nil, herr.status, herr.detail
	}
	return u, 0, ""
}

// RotateWebPortalToken 是 rotate_web_portal_token（规格 B6）：
// 门户网页专用令牌的复用/轮换，返回明文。currentKey 是调用方
// 带回的旧 key（可为空）。
func (s *Server) RotateWebPortalToken(ctx context.Context, userID int64, currentKey string) (string, error) {
	return s.rotateWebPortalToken(ctx, userID, currentKey)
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

// EvictAuthTokenDigest 淘汰令牌校验正结论缓存里指定摘要。
// proto 的 Sessions/Logout 在本进程内把令牌行置吊销后调用，
// 使同进程后续请求立即按库中吊销态判 401（对齐 Python 每请求
// 查库的即时口径；跨进程/外部直改库的吊销仍受 DV-33 的 5 秒
// 上界约束，不在此列）。
func (s *Server) EvictAuthTokenDigest(digest string) {
	s.authCache.evict(digest)
}
