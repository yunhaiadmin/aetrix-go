package biz

// 第 6 步 S3：求片与外部服务（business-spec C 簇）的 biz 接线。
// 领域逻辑在 internal/seeksvc（求片插件与核心路由共用同一实现，
// parent 裁定 R-2）；本文件只做鉴权、pydantic 等价校验与响应写出。

import (
	"context"
	"net/http"
	"strings"
	"sync"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcore"
	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
	"github.com/yunhaiadmin/aetrix-go/internal/seeksvc"
)

// SetEnvConfig 由 cmd/biz 注入进程配置（seeksvc 构造 TMDB 客户端
// 与工人系统配置读取需要）。
func (s *Server) SetEnvConfig(cfg *config.Config) { s.envCfg = cfg }

// seekHandlers 懒构造 seeksvc 端点集（依赖装配与 builtin 共用口径）。
func (s *Server) seekHandlers() *seeksvc.Handlers {
	s.seekOnce.Do(func() {
		env := s.envCfg
		if env == nil {
			env = &config.Config{}
		}
		svc := seeksvc.New(seeksvc.Deps{
			Pool:   s.pool,
			Cfg:    s.cfg,
			Env:    env,
			Log:    s.log,
			Secret: string(s.secret),
			Publish: func(ctx context.Context, q seeksvc.Querier, eventType string, payload map[string]any) int {
				pq, ok := q.(plugins.Querier)
				if !ok {
					return 0
				}
				return s.host.PublishEvent(ctx, eventType, payload, pq)
			},
			NotifyStaff: func(ctx context.Context, title, content, messageType string, relatedID *int64) {
				_, _ = s.core.Notify.Staff(ctx, title, content, messageType, relatedID)
			},
			NotifyUserEvent: func(ctx context.Context, userID int64, eventType, title, content string, channels []string, relatedID, fromAdminID *int64) {
				// bizcore Notify.UserEvent 只落 in_app（TG 通道在 Go 侧
				// 由主动通知链承担，与 S2 口径一致）。
				s.core.Notify.UserEvent(ctx, eventType, userID, title, content, relatedID, fromAdminID)
				// 第二批：求片状态变化（media_seek.*）且 channels 含 telegram 时，
				// 发求片状态卡（caption 沿用通知原文；卡路未接手时只剩站内信，
				// 符合 bot 维护期无 TG DM 的口径）。best-effort，不阻塞通知主链路。
				// 覆盖设计稿 §8.1「求片状态变化不带图」原口径。
				if s.bot == nil || relatedID == nil || *relatedID <= 0 {
					return
				}
				if !strings.HasPrefix(eventType, "media_seek.") {
					return
				}
				for _, ch := range channels {
					if ch == "telegram" {
						_, _ = s.bot.SendSeekStatusCard(ctx, userID, *relatedID, title, content)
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
				return s.core.Audit.Write(ctx, bq, &adminID, action, tt, targetID, details, ipPtr)
			},
			TGSender: s.proact.Sender,
		})
		s.seekH = seeksvc.NewHandlers(svc)
	})
	return s.seekH
}

func seekUserRef(u *fullUser) *seeksvc.UserRef {
	return &seeksvc.UserRef{
		ID:           u.ID,
		Username:     u.Username,
		IsStaff:      u.IsStaff,
		IsActive:     u.IsActive,
		ParentUserID: u.ParentUserID,
	}
}

func seekAdminRef(u *webUser) *seeksvc.UserRef {
	return &seeksvc.UserRef{
		ID:       u.ID,
		Username: u.Username,
		IsStaff:  u.IsStaff,
		IsActive: u.IsActive,
	}
}

// writeSeek 写 seeksvc 结果：herr → {"detail": ...}，否则 JSON。
func writeSeek(w http.ResponseWriter, body any, herr *seeksvc.Error) {
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, 200, body)
}

func optIntSpec(name string) fieldSpec {
	return fieldSpec{name: name, kind: kindInt, optional: true, hasDef: true, def: nil, minLen: -1, maxLen: -1}
}

func strPtrOf(v any) *string {
	if v == nil {
		return nil
	}
	s, _ := v.(string)
	return &s
}

func intPtrOf(v any) *int64 {
	if v == nil {
		return nil
	}
	switch n := v.(type) {
	case int64:
		return &n
	case int:
		m := int64(n)
		return &m
	}
	return nil
}

// optQueryInt 解析可选 int 查询参数（出现且非法 → 422）。
func optQueryInt(w http.ResponseWriter, r *http.Request, name string) (*int64, bool) {
	vals, present := r.URL.Query()[name]
	if !present || len(vals) == 0 {
		return nil, true
	}
	n, ok := parseIntParam(w, vals[0], []any{"query", name})
	if !ok {
		return nil, false
	}
	return &n, true
}

func optQueryStr(r *http.Request, name string) *string {
	vals, present := r.URL.Query()[name]
	if !present || len(vals) == 0 {
		return nil
	}
	return &vals[0]
}

// queryBool 对齐 FastAPI bool 查询参数（缺省 def）。
func queryBool(w http.ResponseWriter, r *http.Request, name string, def bool) (bool, bool) {
	vals, present := r.URL.Query()[name]
	if !present || len(vals) == 0 {
		return def, true
	}
	if b, ok := laxBool(vals[0]); ok {
		return b, true
	}
	writeFieldErrors(w, []fieldError{{
		typ: "bool_parsing", loc: []any{"query", name},
		msg:   "Input should be a valid boolean, unable to interpret input",
		input: vals[0],
	}})
	return false, false
}

// ---------------- 用户端求片 ----------------

func (s *Server) seekUser(w http.ResponseWriter, r *http.Request) (*fullUser, bool) {
	user, herr := s.currentFullUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return nil, false
	}
	return user, true
}

func (s *Server) hSeekSearch(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	query, ok := requireQuery(w, r, "query")
	if !ok {
		return
	}
	body, herr := s.seekHandlers().UserSearch(r.Context(), seekUserRef(user), query, optQueryStr(r, "type"))
	writeSeek(w, body, herr)
}

func (s *Server) hSeekSeasons(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.seekUser(w, r); !ok {
		return
	}
	tmdbID, ok := requireQuery(w, r, "tmdb_id")
	if !ok {
		return
	}
	body, herr := s.seekHandlers().UserSeasons(r.Context(), tmdbID)
	writeSeek(w, body, herr)
}

func (s *Server) hSeekLookup(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	name := ""
	if v := optQueryStr(r, "name"); v != nil {
		name = *v
	}
	body, herr := s.seekHandlers().UserLookup(r.Context(), seekUserRef(user), name)
	writeSeek(w, body, herr)
}

func (s *Server) hSeekMissingInfo(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	tmdbID, ok := requireQuery(w, r, "tmdb_id")
	if !ok {
		return
	}
	body, herr := s.seekHandlers().UserMissing(r.Context(), seekUserRef(user), tmdbID)
	writeSeek(w, body, herr)
}

func (s *Server) hSeekCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("movie_name"),
		optStrField("year", -1),
		optStrField("type", -1),
		optStrField("note", -1),
		optStrField("tmdb_id", -1),
		optStrField("season", -1),
		optStrField("poster_url", -1),
		optIntSpec("realm_id"),
	})
	if !ok {
		return
	}
	name, _ := vals["movie_name"].(string)
	in := seeksvc.SeekCreateInput{
		Name:      name,
		Year:      strPtrOf(vals["year"]),
		Type:      strPtrOf(vals["type"]),
		Note:      strPtrOf(vals["note"]),
		TmdbID:    strPtrOf(vals["tmdb_id"]),
		Season:    strPtrOf(vals["season"]),
		PosterURL: strPtrOf(vals["poster_url"]),
		RealmID:   intPtrOf(vals["realm_id"]),
	}
	out, herr := s.seekHandlers().UserCreateSeek(r.Context(), seekUserRef(user), in)
	writeSeek(w, out, herr)
}

func (s *Server) hSeekMissingRequest(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("tmdb_id"),
		optIntSpec("realm_id"),
	})
	if !ok {
		return
	}
	tmdbID, _ := vals["tmdb_id"].(string)
	out, herr := s.seekHandlers().UserCreateMissing(r.Context(), seekUserRef(user), tmdbID, intPtrOf(vals["realm_id"]))
	writeSeek(w, out, herr)
}

func (s *Server) hSeekChase(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("tmdb_id"),
		reqStrField("note"),
		optStrField("type", -1),
		optStrField("poster_url", -1),
		optIntSpec("realm_id"),
	})
	if !ok {
		return
	}
	tmdbID, _ := vals["tmdb_id"].(string)
	note, _ := vals["note"].(string)
	out, herr := s.seekHandlers().UserCreateChase(r.Context(), seekUserRef(user), tmdbID, note,
		strPtrOf(vals["type"]), strPtrOf(vals["poster_url"]), intPtrOf(vals["realm_id"]))
	writeSeek(w, out, herr)
}

func (s *Server) hSeekDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	id, ok := parseIntParam(w, params["request_id"], []any{"path", "request_id"})
	if !ok {
		return
	}
	out, herr := s.seekHandlers().UserDelete(r.Context(), seekUserRef(user), id)
	writeSeek(w, out, herr)
}

func (s *Server) hSeekHot(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	out, herr := s.seekHandlers().UserHot(r.Context(), seekUserRef(user))
	writeSeek(w, out, herr)
}

func (s *Server) hSeekPlaza(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	out, herr := s.seekHandlers().UserPlaza(r.Context(), seekUserRef(user),
		optQueryStr(r, "status"), optQueryStr(r, "kind"), optQueryStr(r, "q"))
	writeSeek(w, out, herr)
}

func (s *Server) hSeekWork(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	out, herr := s.seekHandlers().UserWork(r.Context(), seekUserRef(user),
		optQueryStr(r, "tmdb_id"), optQueryStr(r, "name"), optQueryStr(r, "year"), optQueryStr(r, "type"))
	writeSeek(w, out, herr)
}

func (s *Server) hSeekSupplement(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	id, ok := parseIntParam(w, params["request_id"], []any{"path", "request_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{reqStrField("body")})
	if !ok {
		return
	}
	text, _ := vals["body"].(string)
	out, herr := s.seekHandlers().UserSupplement(r.Context(), seekUserRef(user), id, text)
	writeSeek(w, out, herr)
}

func (s *Server) hSeekVote(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	id, ok := parseIntParam(w, params["request_id"], []any{"path", "request_id"})
	if !ok {
		return
	}
	out, herr := s.seekHandlers().UserVote(r.Context(), seekUserRef(user), id)
	writeSeek(w, out, herr)
}

func (s *Server) hSeekMyList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	out, herr := s.seekHandlers().UserMyList(r.Context(), seekUserRef(user), optQueryStr(r, "status_filter"))
	writeSeek(w, out, herr)
}

// ---------------- 想看商店面 ----------------

// storeFaceOK 对齐 require_store_face_enabled（总闸 + 插件面）。
func (s *Server) storeFaceOK(ctx context.Context) bool {
	if !seeksvc.StoreEnabled() {
		return false
	}
	return s.registry.PluginFaceEnabled(ctx, s.pool, plugins.SeekCenterPluginID)
}

func (s *Server) hStoreCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	if !s.storeFaceOK(ctx) {
		writeDetail(w, 404, "想看商店未开启")
		return
	}
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	if !s.seekHandlers().StoreMemberOK(ctx, user.ID) {
		writeDetail(w, 403, "想看需要有效的会员订阅")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	if _, ok := validateFields(w, body, []fieldSpec{
		strField("tmdb_id", 1, 32),
		optStrField("title", 255),
	}); !ok {
		return
	}
	out, herr := s.seekHandlers().StoreCreate(ctx)
	writeSeek(w, out, herr)
}

func (s *Server) hStoreMyList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	if !s.storeFaceOK(ctx) {
		writeDetail(w, 404, "想看商店未开启")
		return
	}
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	if !s.seekHandlers().StoreMemberOK(ctx, user.ID) {
		writeDetail(w, 403, "想看需要有效的会员订阅")
		return
	}
	out, herr := s.seekHandlers().StoreMyList(ctx, seekUserRef(user))
	writeSeek(w, out, herr)
}

func (s *Server) hStoreBoard(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	if !s.storeFaceOK(ctx) {
		writeDetail(w, 404, "想看商店未开启")
		return
	}
	user, ok := s.seekUser(w, r)
	if !ok {
		return
	}
	out, herr := s.seekHandlers().StoreBoard(ctx, seekUserRef(user))
	writeSeek(w, out, herr)
}

var _ = strings.TrimSpace
var _ = sync.Once{}
