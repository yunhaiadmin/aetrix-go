package seeksvc

// 端点面：biz 规范路由与 builtin dispatch 共用同一套处理器。
// 方法只做端点级校验与响应拼装，领域逻辑在各领域文件里。
// 返回 (status, body, herr)：herr 非空时 body 为 nil、status 以
// herr.Status 为准（写出 {"detail": ...}）。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/extsvc"
)

// Handlers 是 seeksvc 的端点集合。
type Handlers struct{ S *Service }

func NewHandlers(s *Service) *Handlers { return &Handlers{S: s} }

func wrapErr(err error) *Error {
	if err == nil {
		return nil
	}
	// 领域层已定状态码的业务错误原样透传（如参数校验 400），
	// 不许一律压成 500 把可纠正的请求报成服务器故障。
	var herr *Error
	if errors.As(err, &herr) {
		return herr
	}
	return Errf(500, "%s", err.Error())
}

// ---------------- 用户端求片 ----------------

// UserSearch GET /media-seek/search?query=&type=
func (h *Handlers) UserSearch(ctx context.Context, user *UserRef, query string, typeParam *string) (*Obj, *Error) {
	out, err := h.S.SearchCandidates(ctx, query, typeParam)
	return out, wrapErr(err)
}

// UserSeasons GET /media-seek/seasons?tmdb_id=
func (h *Handlers) UserSeasons(ctx context.Context, tmdbID string) (*Obj, *Error) {
	seasons, err := h.S.SeasonsFor(ctx, tmdbID)
	if err != nil {
		return nil, wrapErr(err)
	}
	return NewObj().Set("seasons", seasons), nil
}

// UserLookup GET /media-seek/lookup?name=
func (h *Handlers) UserLookup(ctx context.Context, user *UserRef, name string) (*Obj, *Error) {
	out, err := h.S.LookupItems(ctx, user, name)
	return out, wrapErr(err)
}

// UserMissing GET /media-seek/missing?tmdb_id=
// 响应带 seek_enabled：详情页求补钮据此在关闭时禁用＋提示，
// 不让用户点完才吃 403（2026-12-11 双十二暂时关闭求片）。
func (h *Handlers) UserMissing(ctx context.Context, user *UserRef, tmdbID string) (*Obj, *Error) {
	out, err := h.S.MissingInfo(ctx, user, tmdbID)
	if err == nil && out != nil {
		out.Set("seek_enabled", h.S.SeekEnabled(ctx, h.S.deps.Pool))
	}
	return out, wrapErr(err)
}

// createResponse 三路创建的响应拼装。
func createResponse(out *CreateOutcome, createdMsg string, dupVotedFmt, dupPlainMsg string, withTitleOnly bool) *Obj {
	resp := NewObj().Set("success", true).Set("request_id", out.RequestID)
	if out.Created {
		resp.Set("message", createdMsg).
			Set("created", true).
			Set("voted", false).
			Set("vote_count", int64(0))
	} else {
		resp.Set("created", false).
			Set("voted", out.Voted).
			Set("vote_count", out.VoteCount)
		if out.Voted {
			resp.Set("message", fmt.Sprintf(dupVotedFmt, out.Name, out.VoteCount+1))
		} else {
			resp.Set("message", fmt.Sprintf(dupPlainMsg, out.Name))
		}
	}
	if withTitleOnly {
		if out.Created {
			resp.Set("title_only", out.TitleOnly)
		} else {
			resp.Set("title_only", false)
		}
	}
	return resp
}

// UserCreateSeek POST /media-seek
func (h *Handlers) UserCreateSeek(ctx context.Context, user *UserRef, in SeekCreateInput) (*Obj, *Error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, Errf(400, "请填写片名")
	}
	if len([]rune(name)) > 255 {
		return nil, Errf(400, "片名过长")
	}
	in.Name = name
	if !h.S.SeekEnabled(ctx, h.S.deps.Pool) {
		return nil, Errf(403, "求片功能已关闭")
	}
	out, herr := h.S.CreateSeek(ctx, user, in)
	if herr != nil {
		return nil, herr
	}
	return createResponse(out, "求片请求已提交",
		"《%s》已有 %d 人许愿，已帮你 +1 附议", "《%s》已有人许愿，正在处理中", true), nil
}

// UserCreateMissing POST /media-seek/missing-request
func (h *Handlers) UserCreateMissing(ctx context.Context, user *UserRef, tmdbID string, realmID *int64) (*Obj, *Error) {
	if !h.S.SeekEnabled(ctx, h.S.deps.Pool) {
		return nil, Errf(403, "求片功能已关闭")
	}
	out, herr := h.S.CreateMissing(ctx, user, tmdbID, realmID)
	if herr != nil {
		return nil, herr
	}
	return createResponse(out, "求补已提交，补齐后会通知你",
		"《%s》已有 %d 人求补，已帮你 +1 附议", "《%s》缺的集已经有人在求了", false), nil
}

// UserCreateChase POST /media-seek/chase
func (h *Handlers) UserCreateChase(ctx context.Context, user *UserRef, tmdbID string, noteRaw string, typeParam, posterURL *string, realmID *int64) (*Obj, *Error) {
	if !h.S.SeekEnabled(ctx, h.S.deps.Pool) {
		return nil, Errf(403, "求片功能已关闭")
	}
	if NormalizeTmdbID(&tmdbID) == "" {
		return nil, Errf(400, "缺少作品信息，请重新搜索选择")
	}
	note := strings.TrimSpace(noteRaw)
	if note == "" {
		return nil, Errf(400, "先写清楚想追的内容，再提交")
	}
	if len([]rune(note)) > 2000 {
		return nil, Errf(400, "具体说明最多 2000 字")
	}
	out, herr := h.S.CreateChase(ctx, user, tmdbID, typeParam, note, posterURL, realmID)
	if herr != nil {
		return nil, herr
	}
	return createResponse(out, "追新已提交",
		"《%s》已有 %d 人在追，已帮你 +1 附议", "《%s》已经有人在追了", false), nil
}

// UserDelete DELETE /media-seek/{id}
func (h *Handlers) UserDelete(ctx context.Context, user *UserRef, requestID int64) (*Obj, *Error) {
	pool := h.S.deps.Pool
	now := wallNow()
	tag, err := pool.Exec(ctx,
		`UPDATE movie_requests SET status = 'withdrawn', updated_at = $1
		 WHERE id = $2 AND user_id = $3 AND status = 'pending'`,
		now, requestID, user.ID)
	if err != nil {
		return nil, wrapErr(err)
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		err := pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM movie_requests WHERE id = $1 AND user_id = $2)`,
			requestID, user.ID).Scan(&exists)
		if err != nil {
			return nil, wrapErr(err)
		}
		if exists {
			return nil, Errf(400, "该请求已被处理，无法撤回")
		}
		return nil, Errf(404, "求片记录不存在")
	}
	return NewObj().Set("success", true).Set("message", "已撤回"), nil
}

// UserHot GET /media-seek/hot
func (h *Handlers) UserHot(ctx context.Context, user *UserRef) (*Obj, *Error) {
	if !h.S.VoteEnabled(ctx, h.S.deps.Pool) {
		return NewObj().Set("requests", []any{}), nil
	}
	list, err := h.S.HotList(ctx, user)
	if err != nil {
		return nil, wrapErr(err)
	}
	return NewObj().Set("requests", list), nil
}

// UserPlaza GET /media-seek/plaza
func (h *Handlers) UserPlaza(ctx context.Context, user *UserRef, status, kind, q *string) (*Obj, *Error) {
	if !h.S.SeekEnabled(ctx, h.S.deps.Pool) {
		return NewObj().Set("groups", []any{}), nil
	}
	groups, err := h.S.PlazaGroups(ctx, user, status, kind, q)
	if err != nil {
		return nil, wrapErr(err)
	}
	return NewObj().Set("groups", groups), nil
}

// UserWork GET /media-seek/work
func (h *Handlers) UserWork(ctx context.Context, user *UserRef, tmdbID, name, year, mediaType *string) (*Obj, *Error) {
	out, err := h.S.WorkDetail(ctx, user, tmdbID, name, year, mediaType)
	return out, wrapErr(err)
}

// UserSupplement POST /media-seek/{id}/supplement
func (h *Handlers) UserSupplement(ctx context.Context, user *UserRef, requestID int64, bodyRaw string) (*Obj, *Error) {
	body := strings.TrimSpace(bodyRaw)
	if body == "" {
		return nil, Errf(400, "补充说明不能为空")
	}
	if len([]rune(body)) > 2000 {
		return nil, Errf(400, "补充说明最多 2000 字")
	}
	pool := h.S.deps.Pool
	req, err := h.S.getRequest(ctx, pool, requestID)
	if err != nil {
		return nil, wrapErr(err)
	}
	if req == nil || req.UserID != user.ID {
		return nil, Errf(404, "请求记录不存在")
	}
	if !activeStatuses[req.Status] {
		return nil, Errf(400, "这条请求已经处理完了，不能再补充")
	}
	now := wallNow()
	var supID int64
	var createdAt *time.Time
	err = pool.QueryRow(ctx,
		`INSERT INTO movie_request_supplements (request_id, user_id, body, created_at)
		 VALUES ($1, $2, $3, $4) RETURNING id, created_at`,
		requestID, user.ID, body, now).Scan(&supID, &createdAt)
	if err != nil {
		return nil, wrapErr(err)
	}
	sup := NewObj().
		Set("id", supID).
		Set("body", body).
		Set("mine", true).
		Set("created_at", pyISOOrEmpty(createdAt))
	return NewObj().Set("success", true).Set("supplement", sup), nil
}

// UserVote POST /media-seek/{id}/vote
func (h *Handlers) UserVote(ctx context.Context, user *UserRef, requestID int64) (*Obj, *Error) {
	tx, err := h.S.deps.Pool.Begin(ctx)
	if err != nil {
		return nil, wrapErr(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	oc, err := h.S.ToggleVote(ctx, tx, user, requestID)
	if err != nil {
		return nil, wrapErr(err)
	}
	if oc.ValErr != "" {
		_ = tx.Rollback(ctx)
		if strings.Contains(oc.ValErr, "已关闭") {
			return nil, Errf(403, "%s", oc.ValErr)
		}
		return nil, Errf(400, "%s", oc.ValErr)
	}
	// ensureVote 的加票成功路径已在内部提交事务；其余路径由此收尾。
	if !oc.Added {
		if err := tx.Commit(ctx); err != nil {
			return nil, wrapErr(err)
		}
	}
	committed = true
	out := NewObj().Set("success", true)
	if oc.Obj != nil {
		for _, k := range oc.Obj.Keys {
			v, _ := oc.Obj.Get(k)
			out.Set(k, v)
		}
	}
	return out, nil
}

// UserMyList GET /media-seek（我的列表 + 额度）
// 响应带 seek_enabled：求片页据此在关闭时挂提示＋禁用提交入口，
// 开关恢复后提示自动消失（纯配置驱动，2026-12-11 双十二暂时关闭）。
func (h *Handlers) UserMyList(ctx context.Context, user *UserRef, status *string) (*Obj, *Error) {
	out, err := h.S.MyList(ctx, user, status)
	if err == nil && out != nil {
		out.Set("seek_enabled", h.S.SeekEnabled(ctx, h.S.deps.Pool))
	}
	return out, wrapErr(err)
}

// ---------------- 想看商店面 ----------------

// StoreMemberOK 对齐 require_store_member（有效订阅、无 realm 过滤）。
func (h *Handlers) StoreMemberOK(ctx context.Context, userID int64) bool {
	ok, err := h.S.hasActiveSubscription(ctx, h.S.deps.Pool, userID, nil)
	return err == nil && ok
}

// StoreCreate POST /api/user/store/requests（会员闸后恒 410）。
func (h *Handlers) StoreCreate(ctx context.Context) (*Obj, *Error) {
	return nil, Errf(410, "求片登记已合并到许愿池，请到许愿池里投心愿")
}

// StoreMyList GET /api/user/store/requests
func (h *Handlers) StoreMyList(ctx context.Context, user *UserRef) (*Obj, *Error) {
	out, err := h.S.StoreMyList(ctx, user)
	return out, wrapErr(err)
}

// StoreBoard GET /api/user/store/requests/board
func (h *Handlers) StoreBoard(ctx context.Context, user *UserRef) (*Obj, *Error) {
	out, err := h.S.StoreBoard(ctx, user)
	return out, wrapErr(err)
}

// StoreAdminList GET /api/admin/store/requests
func (h *Handlers) StoreAdminList(ctx context.Context) (*Obj, *Error) {
	out, err := h.S.StoreAdminList(ctx)
	return out, wrapErr(err)
}

// ---------------- 管理端求片 ----------------

// AdminList GET /api/admin/media-seek
func (h *Handlers) AdminList(ctx context.Context, realmParam *int64, orderParam, statusParam *string, limit, offset int64) ([]any, *Error) {
	out, err := h.S.AdminList(ctx, realmParam, orderParam, statusParam, limit, offset)
	return out, wrapErr(err)
}

// AdminUserQuota GET /api/admin/media-seek/user-quota/{user_id}
func (h *Handlers) AdminUserQuota(ctx context.Context, userID int64) (*Obj, *Error) {
	return h.S.AdminUserQuota(ctx, userID)
}

// AdminPush POST /api/admin/media-seek/{id}/push
func (h *Handlers) AdminPush(ctx context.Context, admin *UserRef, requestID int64, target, linkRaw string) (*Obj, *Error) {
	link := linkRaw
	if picked, ok := extsvc.QBPickLink(linkRaw); ok && picked != "" {
		link = picked
	} else {
		link = strings.TrimSpace(linkRaw)
	}
	return h.S.PushSeek(ctx, admin, requestID, target, link)
}

// AdminReview PUT /api/admin/media-seek/{id}
func (h *Handlers) AdminReview(ctx context.Context, admin *UserRef, requestID int64, statusRaw string, noteRaw *string) (*Obj, *Error) {
	statusValue := strings.TrimSpace(statusRaw)
	note := ""
	if noteRaw != nil {
		note = strings.TrimSpace(*noteRaw)
	}
	info, herr := h.S.ReviewSeek(ctx, admin, requestID, statusValue, note)
	if herr != nil {
		return nil, herr
	}
	h.S.NotifySeekReviewed(ctx, admin.ID, info, statusValue, note)
	return NewObj().Set("success", true).Set("message", "求片状态更新成功"), nil
}

// AdminBatchApprove POST /api/admin/media-seek/batch-approve
func (h *Handlers) AdminBatchApprove(ctx context.Context, admin *UserRef, rawIDs []any) (*Obj, *Error) {
	out, herr := h.S.BatchApprove(ctx, admin, rawIDs)
	if herr != nil {
		return nil, herr
	}
	for _, item := range out.Approved {
		h.S.NotifySeekReviewed(ctx, admin.ID, item.Info, "approved", "")
	}
	message := fmt.Sprintf("已批准 %d 条", len(out.ApprovedIDs))
	if len(out.Failed) > 0 {
		message += fmt.Sprintf("，%d 条没批上（见明细）", len(out.Failed))
	}
	failedAny := make([]any, len(out.Failed))
	for i, f := range out.Failed {
		failedAny[i] = f
	}
	idsAny := make([]any, len(out.ApprovedIDs))
	for i, id := range out.ApprovedIDs {
		idsAny[i] = id
	}
	return NewObj().
		Set("success", true).
		Set("approved_ids", idsAny).
		Set("failed", failedAny).
		Set("message", message), nil
}

// AdminApproveAll POST /api/admin/media-seek/approve-all-pending
func (h *Handlers) AdminApproveAll(ctx context.Context, admin *UserRef, realmRaw *int64) (*Obj, *Error) {
	out, herr := h.S.ApproveAllPending(ctx, admin, realmRaw)
	if herr != nil {
		return nil, herr
	}
	for _, item := range out.Approved {
		h.S.NotifySeekReviewed(ctx, admin.ID, item.Info, "approved", "")
	}
	message := fmt.Sprintf("已批准全部待审 %d 条", len(out.ApprovedIDs))
	if len(out.Failed) > 0 {
		message += fmt.Sprintf("，%d 条没批上（见明细）", len(out.Failed))
	}
	failedAny := make([]any, len(out.Failed))
	for i, f := range out.Failed {
		failedAny[i] = f
	}
	idsAny := make([]any, len(out.ApprovedIDs))
	for i, id := range out.ApprovedIDs {
		idsAny[i] = id
	}
	return NewObj().
		Set("success", true).
		Set("approved_ids", idsAny).
		Set("failed", failedAny).
		Set("message", message), nil
}

// AdminMark POST /api/admin/media-seek/{id}/mark-in-library
func (h *Handlers) AdminMark(ctx context.Context, admin *UserRef, requestID int64, force bool) (*Obj, *Error) {
	out, herr := h.S.MarkInLibrary(ctx, admin, requestID, force)
	if herr != nil {
		return nil, herr
	}
	h.S.NotifySeekCompleted(ctx, admin.ID, out)
	message := "已强制标记入库（媒体库里没匹配到条目）"
	if out.Matched {
		message = "已标记入库"
	}
	return NewObj().
		Set("success", true).
		Set("matched", out.Matched).
		Set("emby_item_id", out.ItemID).
		Set("message", message), nil
}

// ---------------- 外部服务管理 ----------------

func (h *Handlers) ServersList(ctx context.Context, realmParam *int64) (*Obj, *Error) {
	return h.S.ServersList(ctx, realmParam)
}

func (h *Handlers) ServersSummary(ctx context.Context) (*Obj, *Error) {
	return h.S.ServersSummaryAll(ctx)
}

func (h *Handlers) ServersOverview(ctx context.Context, live bool, realmParam *int64) (*Obj, *Error) {
	return h.S.ServersOverview(ctx, live, realmParam)
}

func (h *Handlers) ServerCreate(ctx context.Context, admin *UserRef, in *ServerInput) (*Obj, *Error) {
	return h.S.CreateServer(ctx, admin, in)
}

func (h *Handlers) ServerUpdate(ctx context.Context, admin *UserRef, serverID int64, in *ServerInput) (*Obj, *Error) {
	return h.S.UpdateServer(ctx, admin, serverID, in)
}

func (h *Handlers) ServerTestPayload(ctx context.Context, kind, url string, config map[string]any, serverID *int64) (*Obj, *Error) {
	return h.S.TestServerPayload(ctx, kind, url, config, serverID)
}

func (h *Handlers) ServerTestStored(ctx context.Context, serverID int64) (*Obj, *Error) {
	return h.S.TestServerStored(ctx, serverID)
}

func (h *Handlers) ServerActivate(ctx context.Context, admin *UserRef, serverID int64) (*Obj, *Error) {
	return h.S.ActivateServerFlow(ctx, admin, serverID)
}

func (h *Handlers) ServerToggle(ctx context.Context, admin *UserRef, serverID int64) (*Obj, *Error) {
	return h.S.ToggleServer(ctx, admin, serverID)
}

func (h *Handlers) ServerDelete(ctx context.Context, admin *UserRef, serverID int64) (*Obj, *Error) {
	return h.S.DeleteServerFlow(ctx, admin, serverID)
}

func (h *Handlers) ServerRcloneGet(ctx context.Context, serverID int64) (*Obj, *Error) {
	return h.S.RcloneConfGet(ctx, serverID)
}

func (h *Handlers) ServerRcloneSave(ctx context.Context, admin *UserRef, serverID int64, conf string) (*Obj, *Error) {
	return h.S.RcloneConfSave(ctx, admin, serverID, conf)
}

func (h *Handlers) ServersMountsHealth(ctx context.Context, admin *UserRef) (*Obj, *Error) {
	return h.S.MountsHealthRefresh(ctx, admin)
}

func (h *Handlers) ServerOps(ctx context.Context, serverID int64, includeUnassigned bool, runsLimit int64) (*Obj, *Error) {
	return h.S.OpsGet(ctx, serverID, includeUnassigned, runsLimit)
}

func (h *Handlers) ServerOpsScan(ctx context.Context, admin *UserRef, serverID int64, includeUnassigned bool) (*Obj, *Error) {
	return h.S.OpsScan(ctx, admin, serverID, includeUnassigned)
}

// ---------------- 缺集管理面 ----------------

func (h *Handlers) MissingList(ctx context.Context, query string, libraryID *int64, sortParam *string, limitRaw, offsetRaw *int64) (*Obj, *Error) {
	out, err := h.S.MissingList(ctx, query, libraryID, sortParam, limitRaw, offsetRaw)
	return out, wrapErr(err)
}

func (h *Handlers) MissingSummary(ctx context.Context) (*Obj, *Error) {
	out, err := h.S.MissingSummary(ctx)
	return out, wrapErr(err)
}

func (h *Handlers) FillConfigGet(ctx context.Context) (*Obj, *Error) {
	out, err := h.S.FillConfigView(ctx)
	return out, wrapErr(err)
}

// FillConfigPut PUT /api/admin/missing-episodes/fill-config。
// values 已按 MpFillConfigRequest 的字段声明序组装（只含出现的键）。
func (h *Handlers) FillConfigPut(ctx context.Context, admin *UserRef, values *Obj, clientIP string) (*Obj, *Error) {
	// token 出现且 strip 后为空 → 从 values 剔除（不落库、不清旧值）
	if values != nil {
		if v, ok := values.Get("mp_download_token"); ok {
			if strOf(v) == "" || strings.TrimSpace(strOf(v)) == "" {
				values = removeObjKey(values, "mp_download_token")
			}
		}
	}
	if values != nil && len(values.Keys) > 0 {
		if _, herr := h.S.SaveFillConfig(ctx, admin, values, clientIP); herr != nil {
			return nil, herr
		}
	}
	out, err := h.S.FillConfigView(ctx)
	return out, wrapErr(err)
}

// removeObjKey 返回去掉某键的新 Obj（保序）。
func removeObjKey(o *Obj, key string) *Obj {
	out := NewObj()
	for _, k := range o.Keys {
		if k == key {
			continue
		}
		v, _ := o.Get(k)
		out.Set(k, v)
	}
	return out
}
