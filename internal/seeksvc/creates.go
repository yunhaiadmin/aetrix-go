package seeksvc

// 三路创建：求片（_create_media_seek_result）、求补缺集
// （create_missing_episodes_request）、追新（create_chase_request）
// 的事务实现。端点的前置校验（名称/开关/参数形状）在 handlers.go，
// 消息文案拼装也在端点层（与 Python 的分工一致：core 返回结果，
// 端点拼 message）。

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/missingepisodes"
)

// CreateOutcome 是三路创建的统一结果面。
type CreateOutcome struct {
	RequestID int64
	Created   bool
	Voted     bool
	VoteCount int64
	TitleOnly bool
	Name      string
}

// dupVote 处理「他人已提交」转附议的公共段：返回 (voted, voteCount,
// handled)；handled=false 表示未走附议路径（非 pending 或附议关），
// voteCount 回 dup 行原值。事务可能已被 ensureVote 提交（committed
// 返回 true），调用方不得再回滚/提交。
func (s *Service) dupVote(ctx context.Context, tx pgx.Tx, user *UserRef, dup *RequestRow) (voted bool, voteCount int64, committed bool, err *Error) {
	if dup.Status != "pending" || !s.VoteEnabled(ctx, tx) {
		return false, dup.VoteCount, false, nil
	}
	oc, gerr := s.ensureVote(ctx, tx, user, dup.ID)
	if gerr != nil {
		return false, 0, false, Errf(500, "%s", gerr.Error())
	}
	if oc.ValErr != "" {
		return false, 0, false, Errf(400, "%s", oc.ValErr)
	}
	voteCount = dup.VoteCount
	if oc.Obj != nil {
		if v, ok := oc.Obj.Get("vote_count"); ok {
			if n, ok2 := intOf(v); ok2 {
				voteCount = n
			}
		}
	}
	// ensureVote 成功路径（含已投/超限的无写入路径）——Python 在
	// 已投/超限时不 commit（无写入直接 return），成功加票时 commit。
	// Go 侧 ensureVote 仅在加票成功时 Commit；其余路径事务仍开着，
	// 由调用方提交收尾（无写入，提交等价于 Python 的直接返回）。
	return oc.Voted, voteCount, oc.Added, nil
}

// checkLimits 日限 + 月限（顺序与文案对齐 Python）。
func (s *Service) checkLimits(ctx context.Context, tx pgx.Tx, user *UserRef) *Error {
	used, err := s.usedToday(ctx, tx, user.ID)
	if err != nil {
		return Errf(500, "%s", err.Error())
	}
	limit := s.DailyLimit(ctx, tx)
	if used >= limit {
		return Errf(429, "今日求片已达上限（%d 条），请明天再提交", limit)
	}
	mq, err := s.MonthlyQuota(ctx, tx, user)
	if err != nil {
		return Errf(500, "%s", err.Error())
	}
	remaining, _ := mq.Get("monthly_remaining")
	if n, _ := intOf(remaining); n <= 0 {
		mUsed, _ := mq.Get("monthly_used")
		mLimit, _ := mq.Get("monthly_limit")
		mu, _ := intOf(mUsed)
		ml, _ := intOf(mLimit)
		return Errf(429, "本月求片额度已用完（%d/%d），请下月再提交", mu, ml)
	}
	return nil
}

// SeekCreateInput 对齐 MediaSeekRequest 载荷（端点已做名称校验）。
type SeekCreateInput struct {
	Name      string
	Year      *string
	Type      *string
	Note      *string
	TmdbID    *string
	Season    *string
	PosterURL *string
	RealmID   *int64
}

// CreateSeek 对齐 _create_media_seek_result（事务在内部管理）。
func (s *Service) CreateSeek(ctx context.Context, user *UserRef, in SeekCreateInput) (*CreateOutcome, *Error) {
	if in.Note != nil && len([]rune(*in.Note)) > 2000 {
		return nil, Errf(400, "具体说明最多 2000 字")
	}
	season, serr := NormalizeSeason(in.Type, in.Season)
	if serr != nil {
		return nil, Errf(400, "%s", serr.Detail)
	}
	tmdbText := NormalizeTmdbID(in.TmdbID)
	pool := s.deps.Pool
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	if err := lockUserRow(ctx, tx, user.ID); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	suffix := ""
	if season != "" && season != "all" {
		suffix = fmt.Sprintf("（%s）", SeasonLabel(&season))
	}
	// tmdb 查重
	if tmdbText != "" {
		dup, err := scanRequest(tx.QueryRow(ctx,
			`SELECT `+requestCols+` FROM movie_requests
			 WHERE tmdb_id = $1 AND COALESCE(season, '') = $2
			   AND status IN ('pending', 'approved')
			   AND COALESCE(request_kind, 'seek') = 'seek'
			 ORDER BY created_at, id LIMIT 1`, tmdbText, season))
		if err != nil && err != pgx.ErrNoRows {
			return nil, Errf(500, "%s", err.Error())
		}
		if err == nil {
			if dup.UserID == user.ID {
				return nil, Errf(409, "《%s》%s已在处理中，请耐心等待（可在列表中看到进度）", in.Name, suffix)
			}
			voted, voteCount, added, derr := s.dupVote(ctx, tx, user, dup)
			if derr != nil {
				return nil, derr
			}
			if added {
				committed = true
			} else {
				_ = tx.Commit(ctx)
				committed = true
			}
			return &CreateOutcome{RequestID: dup.ID, Created: false, Voted: voted, VoteCount: voteCount, Name: in.Name}, nil
		}
	}
	// 同名查重（本人）
	dup2, err := scanRequest(tx.QueryRow(ctx,
		`SELECT `+requestCols+` FROM movie_requests
		 WHERE user_id = $1 AND lower(movie_name) = lower($2)
		   AND COALESCE(season, '') = $3
		   AND status IN ('pending', 'approved')
		   AND COALESCE(request_kind, 'seek') = 'seek'
		 ORDER BY created_at, id LIMIT 1`, user.ID, in.Name, season))
	if err != nil && err != pgx.ErrNoRows {
		return nil, Errf(500, "%s", err.Error())
	}
	if err == nil && dup2 != nil {
		return nil, Errf(409, "《%s》%s已在处理中，请耐心等待（可在列表中看到进度）", in.Name, suffix)
	}
	if herr := s.checkLimits(ctx, tx, user); herr != nil {
		return nil, herr
	}
	realmID, rerr := s.resolveSeekRealm(ctx, tx, user, in.RealmID)
	if rerr != nil {
		if he, ok := rerr.(*Error); ok {
			return nil, he
		}
		return nil, Errf(500, "%s", rerr.Error())
	}
	status := "pending"
	if s.autoApproveEnabled(ctx, tx) {
		status = "approved"
	}
	var seasonVal *string
	if season != "" {
		seasonVal = &season
	}
	var tmdbVal *string
	if tmdbText != "" {
		tmdbVal = &tmdbText
	}
	now := wallNow()
	var newID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO movie_requests
		 (user_id, movie_name, year, type, tmdb_id, season, note, status,
		  admin_note, emby_item_id, realm_id, vote_count, title_only,
		  request_kind, request_detail, poster_url, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULL,NULL,$9,0,$10,'seek',NULL,$11,$12,$12)
		 RETURNING id`,
		user.ID, in.Name, in.Year, in.Type, tmdbVal, seasonVal, in.Note,
		status, realmID, tmdbText == "", CleanPosterURL(in.PosterURL), now).Scan(&newID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	s.notifyNewRequest(ctx, user, in.Name, newID,
		"📥 新的求片请求", fmt.Sprintf("%s 请求《%s》", user.Username, in.Name))
	return &CreateOutcome{RequestID: newID, Created: true, TitleOnly: tmdbText == "", Name: in.Name}, nil
}

// findVisibleSeriesByTmdb 对齐 user.py 的 _find_visible_series_by_tmdb。
func (s *Service) findVisibleSeriesByTmdb(ctx context.Context, q Querier, user *UserRef, tmdbText string) (*ItemRow, error) {
	scope := s.scopeEffectiveIDs(ctx, q, user)
	clause, args := scopeClause(scope, 2)
	sql := `SELECT ` + itemCols + ` FROM emby_items
		WHERE item_type = 'series' AND tmdb_id = $1
		  AND deleted_at IS NULL AND merged_into_id IS NULL AND is_hidden = false` + clause + ` LIMIT 1`
	args = append([]any{tmdbText}, args...)
	it, err := scanItem(q.QueryRow(ctx, sql, args...))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return it, err
}

// findVisibleItemByTmdb 对齐 user.py 的 _find_visible_item_by_tmdb。
func (s *Service) findVisibleItemByTmdb(ctx context.Context, q Querier, user *UserRef, tmdbText string, mediaType *string) (*ItemRow, error) {
	scope := s.scopeEffectiveIDs(ctx, q, user)
	clause, args := scopeClause(scope, 2)
	sql := `SELECT ` + itemCols + ` FROM emby_items
		WHERE tmdb_id = $1 AND deleted_at IS NULL AND merged_into_id IS NULL
		  AND is_hidden = false` + clause
	args = append([]any{tmdbText}, args...)
	if mediaType != nil {
		if types := typeMatch(*mediaType); types != nil {
			sql += ` AND item_type = ANY($` + strconv.Itoa(len(args)+1) + `)`
			args = append(args, types)
		}
	}
	sql += ` ORDER BY date_added DESC LIMIT 1`
	it, err := scanItem(q.QueryRow(ctx, sql, args...))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return it, err
}

// CreateMissing 对齐 create_missing_episodes_request 的落单段。
func (s *Service) CreateMissing(ctx context.Context, user *UserRef, tmdbRaw string, realmIDIn *int64) (*CreateOutcome, *Error) {
	pool := s.deps.Pool
	tmdbText := NormalizeTmdbID(&tmdbRaw)
	series, err := s.findVisibleSeriesByTmdb(ctx, pool, user, tmdbText)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if series == nil {
		return nil, Errf(400, "这部剧还没在站里，先去求整片吧")
	}
	// open 记录
	var detailRaw *string
	var lastChecked *time.Time
	err = pool.QueryRow(ctx,
		`SELECT missing_detail, last_checked_at FROM emby_missing_episode_records
		 WHERE series_item_id = $1 AND status = 'open' LIMIT 1`, series.ID).Scan(&detailRaw, &lastChecked)
	if err == pgx.ErrNoRows {
		return nil, Errf(400, "这部剧现在不缺集，不用求补")
	}
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	detail := missingepisodes.NormalizeMissingDetail(decodeJSONAny(strOr(detailRaw, "")))
	name := series.Name
	if name == "" {
		name = "这部剧"
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	if err := lockUserRow(ctx, tx, user.ID); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	dup, err := s.activeMissingRequest(ctx, tx, series.TMDBID, series.ID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if dup != nil {
		if dup.UserID == user.ID {
			return nil, Errf(409, "《%s》缺的集已经在求了，请耐心等待", name)
		}
		voted, voteCount, added, derr := s.dupVote(ctx, tx, user, dup)
		if derr != nil {
			return nil, derr
		}
		if added {
			committed = true
		} else {
			_ = tx.Commit(ctx)
			committed = true
		}
		return &CreateOutcome{RequestID: dup.ID, Created: false, Voted: voted, VoteCount: voteCount, Name: name}, nil
	}
	if herr := s.checkLimits(ctx, tx, user); herr != nil {
		return nil, herr
	}
	realmID, rerr := s.resolveSeekRealm(ctx, tx, user, realmIDIn)
	if rerr != nil {
		if he, ok := rerr.(*Error); ok {
			return nil, he
		}
		return nil, Errf(500, "%s", rerr.Error())
	}
	var yearVal *string
	if series.ProductionYear != nil {
		y := strconv.FormatInt(*series.ProductionYear, 10)
		yearVal = &y
	}
	checked := wallNow()
	if lastChecked != nil {
		checked = *lastChecked
	}
	snapshot := missingepisodes.BuildRequestDetail(series.ID, detail, checked)
	now := wallNow()
	tmdbVal := series.TMDBID
	var newID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO movie_requests
		 (user_id, movie_name, year, type, tmdb_id, season, note, status,
		  admin_note, emby_item_id, realm_id, vote_count, title_only,
		  request_kind, request_detail, poster_url, created_at, updated_at)
		 VALUES ($1,$2,$3,'series',$4,NULL,NULL,'pending',NULL,NULL,$5,0,false,
		  'missing_episodes',$6,NULL,$7,$7)
		 RETURNING id`,
		user.ID, name, yearVal, tmdbVal, realmID, snapshot, now).Scan(&newID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	s.notifyNewRequest(ctx, user, name, newID,
		"📥 新的补缺集请求", fmt.Sprintf("%s 求补《%s》缺的集", user.Username, name))
	return &CreateOutcome{RequestID: newID, Created: true, Name: name}, nil
}

// activeMissingRequest 对齐 _active_missing_request。
func (s *Service) activeMissingRequest(ctx context.Context, q Querier, tmdbText string, seriesID int64) (*RequestRow, error) {
	rows, err := q.Query(ctx,
		`SELECT `+requestCols+` FROM movie_requests
		 WHERE request_kind = 'missing_episodes' AND tmdb_id = $1
		   AND status IN ('pending', 'approved')
		 ORDER BY created_at, id`, tmdbText)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		parsed := missingepisodes.ParseRequestDetail(strOr(r.RequestDetail, ""))
		snap, present := parsed["series_item_id"]
		if !present || snap == nil {
			return r, nil
		}
		if sid, ok := intOf(snap); ok && sid == seriesID {
			return r, nil
		}
	}
	return nil, rows.Err()
}

// CreateChase 对齐 create_chase_request 的落单段（端点已校验
// tmdb 非空与 note 文案，noteText 为 strip 后文本）。
func (s *Service) CreateChase(ctx context.Context, user *UserRef, tmdbRaw string, mediaType *string, noteText string, posterRaw *string, realmIDIn *int64) (*CreateOutcome, *Error) {
	pool := s.deps.Pool
	tmdbText := NormalizeTmdbID(&tmdbRaw)
	item, err := s.findVisibleItemByTmdb(ctx, pool, user, tmdbText, mediaType)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if item == nil {
		return nil, Errf(400, "这部作品还没在站里，先去求片吧")
	}
	name := item.Name
	if name == "" {
		name = "这部作品"
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	if err := lockUserRow(ctx, tx, user.ID); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	dup, err := scanRequest(tx.QueryRow(ctx,
		`SELECT `+requestCols+` FROM movie_requests
		 WHERE tmdb_id = $1 AND request_kind IN ('chase', 'missing_episodes')
		   AND status IN ('pending', 'approved')
		 ORDER BY created_at, id LIMIT 1`, tmdbText))
	if err != nil && err != pgx.ErrNoRows {
		return nil, Errf(500, "%s", err.Error())
	}
	if err == nil && dup != nil {
		if dup.UserID == user.ID {
			return nil, Errf(409, "《%s》已经有一条未完成的追新了，请查看处理进度", name)
		}
		voted, voteCount, added, derr := s.dupVote(ctx, tx, user, dup)
		if derr != nil {
			return nil, derr
		}
		if added {
			committed = true
		} else {
			_ = tx.Commit(ctx)
			committed = true
		}
		return &CreateOutcome{RequestID: dup.ID, Created: false, Voted: voted, VoteCount: voteCount, Name: name}, nil
	}
	if herr := s.checkLimits(ctx, tx, user); herr != nil {
		return nil, herr
	}
	realmID, rerr := s.resolveSeekRealm(ctx, tx, user, realmIDIn)
	if rerr != nil {
		if he, ok := rerr.(*Error); ok {
			return nil, he
		}
		return nil, Errf(500, "%s", rerr.Error())
	}
	var yearVal *string
	if item.ProductionYear != nil {
		y := strconv.FormatInt(*item.ProductionYear, 10)
		yearVal = &y
	}
	typeVal := mediaType
	if item.ItemType == "movie" || item.ItemType == "series" {
		t := item.ItemType
		typeVal = &t
	} else if typeVal == nil {
		t := "series"
		typeVal = &t
	}
	now := wallNow()
	var newID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO movie_requests
		 (user_id, movie_name, year, type, tmdb_id, season, note, status,
		  admin_note, emby_item_id, realm_id, vote_count, title_only,
		  request_kind, request_detail, poster_url, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,NULL,$6,'pending',NULL,NULL,$7,0,false,
		  'chase',NULL,$8,$9,$9)
		 RETURNING id`,
		user.ID, name, yearVal, typeVal, tmdbText, noteText, realmID,
		CleanPosterURL(posterRaw), now).Scan(&newID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	s.notifyNewRequest(ctx, user, name, newID,
		"📥 新的追新请求", fmt.Sprintf("%s 追新《%s》", user.Username, name))
	return &CreateOutcome{RequestID: newID, Created: true, Name: name}, nil
}

// decodeJSONAny 把 JSON 文本解成 any（UseNumber）；空/坏 → nil。
func decodeJSONAny(raw string) any {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	return v
}
