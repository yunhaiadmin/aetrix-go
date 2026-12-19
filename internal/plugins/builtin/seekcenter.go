package builtin

import (
	"context"
	"strings"
	"sync"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcore"
	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
	"github.com/yunhaiadmin/aetrix-go/internal/seeksvc"
)

// 本文件是求片插件（aetrix.seek-center）的 Go 形态（第 6 步 S3，
// parent 裁定 R-2：求片簇直接以插件形态落地）。dispatch 面镜像
// 核心路由的 media-seek 端点集，领域逻辑与 biz 规范路由共用
// internal/seeksvc 同一实现。Python 侧该插件尚未登记（批 3 前），
// 本面与 Python 的差异登记为 DV-54。

const seekCenterPluginID = "aetrix.seek-center"

type seekCenterModule struct {
	deps *Deps
	ctx  *plugins.Context

	once sync.Once
	h    *seeksvc.Handlers
}

func (m *seekCenterModule) Register(c *plugins.Context) error {
	m.ctx = c
	// 用户面（镜像 /api/user/media-seek）
	c.Route("GET", "media-seek/search", m.hSearch, "user")
	c.Route("GET", "media-seek/seasons", m.hSeasons, "user")
	c.Route("GET", "media-seek/lookup", m.hLookup, "user")
	c.Route("GET", "media-seek/missing", m.hMissingInfo, "user")
	c.Route("POST", "media-seek/missing-request", m.hMissingRequest, "user")
	c.Route("POST", "media-seek/chase", m.hChase, "user")
	c.Route("POST", "media-seek", m.hCreate, "user")
	c.Route("DELETE", "media-seek/{request_id}", m.hDelete, "user")
	c.Route("GET", "media-seek/hot", m.hHot, "user")
	c.Route("GET", "media-seek/plaza", m.hPlaza, "user")
	c.Route("GET", "media-seek/work", m.hWork, "user")
	c.Route("POST", "media-seek/{request_id}/supplement", m.hSupplement, "user")
	c.Route("POST", "media-seek/{request_id}/vote", m.hVote, "user")
	c.Route("GET", "media-seek", m.hMyList, "user")
	// 管理面（镜像 /api/admin/media-seek）
	c.Route("GET", "media-seek", m.hAdminList, "admin")
	c.Route("GET", "media-seek/user-quota/{user_id}", m.hAdminUserQuota, "admin")
	c.Route("POST", "media-seek/{request_id}/push", m.hAdminPush, "admin")
	c.Route("PUT", "media-seek/{request_id}", m.hAdminReview, "admin")
	c.Route("POST", "media-seek/batch-approve", m.hAdminBatchApprove, "admin")
	c.Route("POST", "media-seek/approve-all-pending", m.hAdminApproveAll, "admin")
	c.Route("POST", "media-seek/{request_id}/mark-in-library", m.hAdminMark, "admin")
	return nil
}

// handlers 懒构造 seeksvc 端点集（Publish/Core 经插件上下文）。
func (m *seekCenterModule) handlers() *seeksvc.Handlers {
	m.once.Do(func() {
		core := m.ctx.Core
		svc := seeksvc.New(seeksvc.Deps{
			Pool: m.deps.Pool,
			Cfg:  m.deps.Cfg,
			Env:  &config.Config{},
			Publish: func(ctx context.Context, q seeksvc.Querier, eventType string, payload map[string]any) int {
				pq, ok := q.(plugins.Querier)
				if !ok {
					return 0
				}
				return m.ctx.Publish(ctx, eventType, payload, pq)
			},
			// 站内信 in_app 通道已退役（2026-12-19）：用户求片状态变化只经
			// 实际在用的 Telegram 渠道（channels 含 telegram 时发状态卡）。
			NotifyUserEvent: func(ctx context.Context, userID int64, eventType, title, content string, channels []string, relatedID, fromAdminID *int64) {
				if m.deps.Bot == nil || relatedID == nil || *relatedID <= 0 || !strings.HasPrefix(eventType, "media_seek.") {
					return
				}
				for _, ch := range channels {
					if ch == "telegram" {
						_, _ = m.deps.Bot.SendSeekStatusCard(ctx, userID, *relatedID, title, content)
						return
					}
				}
			},
			Audit: func(ctx context.Context, q seeksvc.Querier, adminID int64, action, targetType string, targetID *int64, details map[string]any, ip string) error {
				bq, ok := q.(bizcore.Querier)
				if !ok {
					return nil
				}
				var tt *string
				if targetType != "" {
					tt = &targetType
				}
				var ipPtr *string
				if ip != "" {
					ipPtr = &ip
				}
				return core.Audit.Write(ctx, bq, &adminID, action, tt, targetID, details, ipPtr)
			},
			TGSender: m.deps.Proactive.Sender,
		})
		m.h = seeksvc.NewHandlers(svc)
	})
	return m.h
}

// seekGuard 把 seeksvc.Error 转成 (status, {"detail"})。
func seekGuard(body any, herr *seeksvc.Error) (int, any, error) {
	if herr != nil {
		return herr.Status, map[string]any{"detail": herr.Detail}, nil
	}
	return 200, body, nil
}

func (m *seekCenterModule) userRef(ctx context.Context, req *plugins.Request) (*seeksvc.UserRef, error) {
	uid := userIDOf(req)
	if uid <= 0 {
		return nil, &ticketError{Status: 401, Detail: "未登录"}
	}
	// 经 handlers 的服务加载用户行（复用同一 Service 实例）
	h := m.handlers()
	u, err := h.S.LoadUser(ctx, m.deps.Pool, uid)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, &ticketError{Status: 401, Detail: "未登录"}
	}
	return u, nil
}

func (m *seekCenterModule) adminRef(ctx context.Context, req *plugins.Request) (*seeksvc.UserRef, error) {
	u, err := m.userRef(ctx, req)
	if err != nil {
		return nil, err
	}
	if !u.IsStaff {
		return nil, &ticketError{Status: 403, Detail: "当前账号没有管理权限"}
	}
	return u, nil
}

func queryPtr(req *plugins.Request, name string) *string {
	if v, ok := req.Query[name]; ok {
		return &v
	}
	return nil
}

func paramInt(req *plugins.Request, name string) (int64, error) {
	n, ok := plugins.PyInt(req.Params[name])
	if !ok {
		return 0, &ticketError{Status: 404, Detail: "记录不存在"}
	}
	return n, nil
}

func bodyStrPtr(body map[string]any, key string) *string {
	v, present := body[key]
	if !present || v == nil {
		return nil
	}
	if s, ok := v.(string); ok {
		return &s
	}
	return nil
}

func bodyIntPtr(body map[string]any, key string) *int64 {
	v, present := body[key]
	if !present || v == nil {
		return nil
	}
	if n, ok := plugins.PyInt(v); ok {
		return &n
	}
	return nil
}

// ---------------- 用户面 ----------------

func (m *seekCenterModule) hSearch(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		u, err := m.userRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		query := req.Query["query"]
		body, herr := m.handlers().UserSearch(ctx, u, query, queryPtr(req, "type"))
		return seekGuard(body, herr)
	})
}

func (m *seekCenterModule) hSeasons(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		if _, err := m.userRef(ctx, req); err != nil {
			return 0, nil, err
		}
		body, herr := m.handlers().UserSeasons(ctx, req.Query["tmdb_id"])
		return seekGuard(body, herr)
	})
}

func (m *seekCenterModule) hLookup(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		u, err := m.userRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		body, herr := m.handlers().UserLookup(ctx, u, req.Query["name"])
		return seekGuard(body, herr)
	})
}

func (m *seekCenterModule) hMissingInfo(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		u, err := m.userRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		body, herr := m.handlers().UserMissing(ctx, u, req.Query["tmdb_id"])
		return seekGuard(body, herr)
	})
}

func (m *seekCenterModule) hCreate(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		u, err := m.userRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		body := bodyMap(req)
		name, kind := bodyStr(body, "movie_name")
		if kind == kindBad {
			return 0, nil, &ticketError{Status: 400, Detail: "片名格式不对"}
		}
		in := seeksvc.SeekCreateInput{
			Name:      name,
			Year:      bodyStrPtr(body, "year"),
			Type:      bodyStrPtr(body, "type"),
			Note:      bodyStrPtr(body, "note"),
			TmdbID:    bodyStrPtr(body, "tmdb_id"),
			Season:    bodyStrPtr(body, "season"),
			PosterURL: bodyStrPtr(body, "poster_url"),
			RealmID:   bodyIntPtr(body, "realm_id"),
		}
		out, herr := m.handlers().UserCreateSeek(ctx, u, in)
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hMissingRequest(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		u, err := m.userRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		body := bodyMap(req)
		tmdbID, _ := bodyStr(body, "tmdb_id")
		out, herr := m.handlers().UserCreateMissing(ctx, u, tmdbID, bodyIntPtr(body, "realm_id"))
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hChase(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		u, err := m.userRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		body := bodyMap(req)
		tmdbID, _ := bodyStr(body, "tmdb_id")
		note, _ := bodyStr(body, "note")
		out, herr := m.handlers().UserCreateChase(ctx, u, tmdbID, note,
			bodyStrPtr(body, "type"), bodyStrPtr(body, "poster_url"), bodyIntPtr(body, "realm_id"))
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hDelete(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		u, err := m.userRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		id, err := paramInt(req, "request_id")
		if err != nil {
			return 0, nil, err
		}
		out, herr := m.handlers().UserDelete(ctx, u, id)
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hHot(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		u, err := m.userRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		out, herr := m.handlers().UserHot(ctx, u)
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hPlaza(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		u, err := m.userRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		out, herr := m.handlers().UserPlaza(ctx, u,
			queryPtr(req, "status"), queryPtr(req, "kind"), queryPtr(req, "q"))
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hWork(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		u, err := m.userRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		out, herr := m.handlers().UserWork(ctx, u,
			queryPtr(req, "tmdb_id"), queryPtr(req, "name"), queryPtr(req, "year"), queryPtr(req, "type"))
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hSupplement(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		u, err := m.userRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		id, err := paramInt(req, "request_id")
		if err != nil {
			return 0, nil, err
		}
		body := bodyMap(req)
		text, _ := bodyStr(body, "body")
		out, herr := m.handlers().UserSupplement(ctx, u, id, text)
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hVote(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		u, err := m.userRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		id, err := paramInt(req, "request_id")
		if err != nil {
			return 0, nil, err
		}
		out, herr := m.handlers().UserVote(ctx, u, id)
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hMyList(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		u, err := m.userRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		out, herr := m.handlers().UserMyList(ctx, u, queryPtr(req, "status_filter"))
		return seekGuard(out, herr)
	})
}

// ---------------- 管理面 ----------------

func (m *seekCenterModule) hAdminList(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		if _, err := m.adminRef(ctx, req); err != nil {
			return 0, nil, err
		}
		var realm *int64
		if v := queryPtr(req, "realm_id"); v != nil {
			if n, ok := plugins.PyInt(*v); ok {
				realm = &n
			}
		}
		var limit, offset int64
		if v := queryPtr(req, "limit"); v != nil {
			if n, ok := plugins.PyInt(*v); ok {
				limit = n
			}
		}
		if v := queryPtr(req, "offset"); v != nil {
			if n, ok := plugins.PyInt(*v); ok {
				offset = n
			}
		}
		out, herr := m.handlers().AdminList(ctx, realm,
			queryPtr(req, "order"), queryPtr(req, "status_filter"), limit, offset)
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hAdminUserQuota(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		if _, err := m.adminRef(ctx, req); err != nil {
			return 0, nil, err
		}
		uid, err := paramInt(req, "user_id")
		if err != nil {
			return 0, nil, err
		}
		out, herr := m.handlers().AdminUserQuota(ctx, uid)
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hAdminPush(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		admin, err := m.adminRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		id, err := paramInt(req, "request_id")
		if err != nil {
			return 0, nil, err
		}
		body := bodyMap(req)
		target := "auto"
		if v := bodyStrPtr(body, "target"); v != nil && strings.TrimSpace(*v) != "" {
			target = *v
		}
		link := ""
		if v := bodyStrPtr(body, "link"); v != nil {
			link = *v
		}
		out, herr := m.handlers().AdminPush(ctx, admin, id, target, link)
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hAdminReview(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		admin, err := m.adminRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		id, err := paramInt(req, "request_id")
		if err != nil {
			return 0, nil, err
		}
		body := bodyMap(req)
		status, _ := bodyStr(body, "status")
		out, herr := m.handlers().AdminReview(ctx, admin, id, status, bodyStrPtr(body, "admin_note"))
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hAdminBatchApprove(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		admin, err := m.adminRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		body := bodyMap(req)
		var ids []any
		if raw, ok := body["ids"].([]any); ok {
			ids = raw
		}
		out, herr := m.handlers().AdminBatchApprove(ctx, admin, ids)
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hAdminApproveAll(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		admin, err := m.adminRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		body := bodyMap(req)
		out, herr := m.handlers().AdminApproveAll(ctx, admin, bodyIntPtr(body, "realm_id"))
		return seekGuard(out, herr)
	})
}

func (m *seekCenterModule) hAdminMark(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		admin, err := m.adminRef(ctx, req)
		if err != nil {
			return 0, nil, err
		}
		id, err := paramInt(req, "request_id")
		if err != nil {
			return 0, nil, err
		}
		body := bodyMap(req)
		force := false
		if v, ok := body["force"].(bool); ok {
			force = v
		}
		out, herr := m.handlers().AdminMark(ctx, admin, id, force)
		return seekGuard(out, herr)
	})
}
