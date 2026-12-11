package seeksvc

// media_seek.py 的核心移植：配置/额度/附议/三路创建（求片、求补、
// 追新）与到货联动。端点层在 handlers.go。

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/clockutil"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/missingepisodes"
)

// ---------------- 常量与归一 ----------------

var activeStatuses = map[string]bool{"pending": true, "approved": true}

const (
	statusWithdrawn  = "withdrawn"
	kindChase        = "chase"
	kindMissing      = "missing_episodes"
	defaultDaily     = 5
	defaultDailyVote = 20
)

// chaseKinds 对齐 media_seek.CHASE_KINDS。
var chaseKinds = map[string]bool{"chase": true, "missing_episodes": true}

// kindClass 对齐 media_seek.kind_class。
func kindClass(kind *string) string {
	if kind != nil && chaseKinds[*kind] {
		return "chase"
	}
	return "seek"
}

// workStateMap 对齐 media_seek.WORK_STATE_MAP。
var workStateMap = map[string]string{
	"pending": "pending", "approved": "doing",
	"completed": "done", "rejected": "rejected",
}

// plazaStatusMap 对齐 media_seek.PLAZA_STATUS_MAP。
var plazaStatusMap = map[string][]string{
	"pending":  {"pending"},
	"doing":    {"approved"},
	"done":     {"completed"},
	"rejected": {"rejected"},
}

var seasonSplitRe = regexp.MustCompile(`[,，、/\s]+`)

// NormalizeSeason 对齐 media_seek.normalize_season（错误为
// ValueError 形态，Detail 即原文，Status 未用）。
func NormalizeSeason(mediaType *string, raw *string) (string, *Error) {
	isSeries := mediaType != nil && (*mediaType == "series" || *mediaType == "anime")
	if !isSeries {
		return "", nil
	}
	text := ""
	if raw != nil {
		text = *raw
	}
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" || text == "all" || text == "*" || text == "全部" ||
		text == "全季" || text == "all season" || text == "all seasons" {
		return "all", nil
	}
	parts := seasonSplitRe.Split(text, -1)
	seen := map[int64]bool{}
	var nums []int64
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !isASCIIDigits(part) {
			return "", &Error{Status: 0, Detail: "季要填数字，例如 1 或 1,2；不指定就留空表示全部季"}
		}
		n, _ := strconv.ParseInt(part, 10, 64)
		if n > 99 {
			return "", &Error{Status: 0, Detail: "季号要在 0 ~ 99 之间（0 = 特别篇）"}
		}
		if !seen[n] {
			seen[n] = true
			nums = append(nums, n)
		}
	}
	if len(nums) > 30 {
		return "", &Error{Status: 0, Detail: "一次最多申请 30 个季"}
	}
	if len(nums) == 0 {
		return "all", nil
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	strs := make([]string, len(nums))
	for i, n := range nums {
		strs[i] = strconv.FormatInt(n, 10)
	}
	return strings.Join(strs, ","), nil
}

// NormalizeTmdbID 对齐 media_seek.normalize_tmdb_id。
func NormalizeTmdbID(raw *string) string {
	text := ""
	if raw != nil {
		text = *raw
	}
	text = strings.TrimSpace(text)
	if isASCIIDigits(text) && len(text) <= 12 {
		return text
	}
	return ""
}

// CleanPosterURL 对齐 media_seek.clean_poster_url。
func CleanPosterURL(raw *string) *string {
	text := ""
	if raw != nil {
		text = *raw
	}
	text = strings.TrimSpace(text)
	if text == "" || len([]rune(text)) > 500 {
		return nil
	}
	if strings.HasPrefix(text, "http://") || strings.HasPrefix(text, "https://") {
		return &text
	}
	return nil
}

// SeasonLabel 对齐 media_seek.season_label。
func SeasonLabel(season *string) string {
	text := ""
	if season != nil {
		text = *season
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if text == "all" {
		return "全季"
	}
	if text == "0" {
		return "特别篇"
	}
	var labels []string
	for _, part := range strings.Split(text, ",") {
		part = strings.TrimSpace(part)
		if part == "0" {
			labels = append(labels, "特别篇")
		} else if part != "" {
			labels = append(labels, part)
		}
	}
	if len(labels) == 0 {
		return ""
	}
	return "第 " + strings.Join(labels, "、") + " 季"
}

// ---------------- 行模型 ----------------

// RequestRow 是 movie_requests 的行面。
type RequestRow struct {
	ID            int64
	UserID        int64
	MovieName     string
	Year          *string
	Type          *string
	TMDBID        *string
	Season        *string
	Note          *string
	Status        string
	AdminNote     *string
	EmbyItemID    *string
	RealmID       *int64
	PushTarget    *string
	PushStatus    *string
	PushMessage   *string
	PushedAt      *time.Time
	CreatedAt     *time.Time
	UpdatedAt     *time.Time
	VoteCount     int64
	TitleOnly     bool
	RequestKind   *string
	RequestDetail *string
	PosterURL     *string
}

const requestCols = `id, user_id, movie_name, year, type, tmdb_id, season,
	note, status, admin_note, emby_item_id, realm_id, push_target,
	push_status, push_message, pushed_at, created_at, updated_at,
	vote_count, title_only, request_kind, request_detail, poster_url`

func scanRequest(row interface{ Scan(dest ...any) error }) (*RequestRow, error) {
	r := &RequestRow{}
	var name, status *string
	var votes *int64
	var titleOnly *bool
	err := row.Scan(&r.ID, &r.UserID, &name, &r.Year, &r.Type, &r.TMDBID,
		&r.Season, &r.Note, &status, &r.AdminNote, &r.EmbyItemID, &r.RealmID,
		&r.PushTarget, &r.PushStatus, &r.PushMessage, &r.PushedAt,
		&r.CreatedAt, &r.UpdatedAt, &votes, &titleOnly, &r.RequestKind,
		&r.RequestDetail, &r.PosterURL)
	if err != nil {
		return nil, err
	}
	r.MovieName = strOr(name, "")
	r.Status = strOr(status, "")
	if votes != nil {
		r.VoteCount = *votes
	}
	r.TitleOnly = titleOnly != nil && *titleOnly
	return r, nil
}

func (r *RequestRow) tmdbStr() string {
	if r.TMDBID == nil {
		return ""
	}
	return strings.TrimSpace(*r.TMDBID)
}

func (r *RequestRow) kindStr() string {
	if r.RequestKind == nil || *r.RequestKind == "" {
		return "seek"
	}
	return *r.RequestKind
}

// missingText 对齐 _request_missing_text（workers 的 MissingText 在
// Go 工人侧未移植文案函数，此处按 missing_episodes.missing_text
// 逐字实现，detail 规范化复用 workers/missingepisodes）。
func (r *RequestRow) missingText() string {
	if r.kindStr() != kindMissing {
		return ""
	}
	parsed := missingepisodes.ParseRequestDetail(strOr(r.RequestDetail, ""))
	detail := missingepisodes.NormalizeMissingDetail(parsed["missing"])
	return MissingText(detail)
}

// MissingText 对齐 missing_episodes.missing_text。
func MissingText(detail map[int][]int) string {
	if len(detail) == 0 {
		return ""
	}
	seasons := make([]int, 0, len(detail))
	for sn := range detail {
		seasons = append(seasons, sn)
	}
	sort.Ints(seasons)
	var parts []string
	total := 0
	for _, sn := range seasons {
		eps := detail[sn]
		total += len(eps)
		if len(parts) < 3 {
			if len(eps) <= 6 {
				epStrs := make([]string, len(eps))
				for i, e := range eps {
					epStrs[i] = strconv.Itoa(e)
				}
				parts = append(parts, "第 "+strconv.Itoa(sn)+" 季缺第 "+strings.Join(epStrs, "、")+" 集")
			} else {
				parts = append(parts, "第 "+strconv.Itoa(sn)+" 季缺 "+strconv.Itoa(len(eps))+" 集")
			}
		}
	}
	text := strings.Join(parts, "，")
	if len(seasons) > 3 {
		text += "，等共 " + strconv.Itoa(total) + " 集"
	}
	return text
}

// ---------------- 配置口径（media_seek 直查） ----------------

// getBool 对齐 media_seek._get_bool：env 开关优先（switch_env_value
// 解析），否则直查行，同口径解析，缺行/脏值回默认。
func (s *Service) getBool(ctx context.Context, q Querier, key string, def bool) bool {
	if raw, ok := switchEnvValue(key); ok {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		default:
			return def
		}
	}
	value, found, err := cfgRowNullable(ctx, q, key)
	if err != nil || !found || value == nil {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(*value)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

// SeekEnabled 对齐 media_seek.seek_enabled（默认开）。
func (s *Service) SeekEnabled(ctx context.Context, q Querier) bool {
	return s.getBool(ctx, q, "media_seek_enabled", true)
}

// VoteEnabled 对齐 media_seek.vote_enabled（默认开）。
func (s *Service) VoteEnabled(ctx context.Context, q Querier) bool {
	return s.getBool(ctx, q, "media_seek_vote_enabled", true)
}

// notifyVotersEnabled 对齐 media_seek.notify_voters_enabled（默认开）。
func (s *Service) notifyVotersEnabled(ctx context.Context, q Querier) bool {
	return s.getBool(ctx, q, "media_seek_notify_voters", true)
}

// autoApproveEnabled 对齐 media_seek.auto_approve_enabled（默认关）。
func (s *Service) autoApproveEnabled(ctx context.Context, q Querier) bool {
	return s.getBool(ctx, q, "media_seek_auto_approve_enabled", false)
}

// directLimit 对齐 daily_limit / daily_vote_limit / _monthly_limit_value
// 的直查口径：行值须纯数字，否则回默认；结果 max(1, n)。
func (s *Service) directLimit(ctx context.Context, q Querier, key string, def int64) int64 {
	value, found, err := cfgRowNullable(ctx, q, key)
	if err != nil || !found || value == nil {
		return def
	}
	raw := strings.TrimSpace(*value)
	if !isASCIIDigits(raw) {
		return def
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return def
	}
	if n < 1 {
		return 1
	}
	return n
}

// DailyLimit 对齐 media_seek.daily_limit。
func (s *Service) DailyLimit(ctx context.Context, q Querier) int64 {
	return s.directLimit(ctx, q, "media_seek_daily_limit", defaultDaily)
}

// DailyVoteLimit 对齐 media_seek.daily_vote_limit。
func (s *Service) DailyVoteLimit(ctx context.Context, q Querier) int64 {
	return s.directLimit(ctx, q, "media_seek_daily_vote_limit", defaultDailyVote)
}

// fulfillInterval 对齐 admin.py 的 media_seek_fulfill_interval_minutes
// 直查口径（默认 5、钳 [1, 1440]）。
func (s *Service) fulfillInterval(ctx context.Context, q Querier) int64 {
	value, found, err := cfgRowNullable(ctx, q, "media_seek_fulfill_interval_minutes")
	if err != nil || !found || value == nil {
		return 5
	}
	raw := strings.TrimSpace(*value)
	if !isASCIIDigits(raw) {
		return 5
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 5
	}
	if n < 1 {
		return 1
	}
	if n > 1440 {
		return 1440
	}
	return n
}

// ---------------- 额度 ----------------

func (s *Service) usedToday(ctx context.Context, q Querier, userID int64) (int64, error) {
	var n int64
	err := q.QueryRow(ctx,
		`SELECT count(*) FROM movie_requests WHERE user_id = $1 AND created_at >= $2`,
		userID, clockutil.TodayStartUTCNaive()).Scan(&n)
	return n, err
}

func (s *Service) usedThisMonth(ctx context.Context, q Querier, userID int64) (int64, error) {
	var n int64
	err := q.QueryRow(ctx,
		`SELECT count(*) FROM movie_requests WHERE user_id = $1 AND created_at >= $2`,
		userID, monthStartUTCNaive()).Scan(&n)
	return n, err
}

// Quota 对齐 media_seek.quota。
func (s *Service) Quota(ctx context.Context, q Querier, user *UserRef) (*Obj, error) {
	used, err := s.usedToday(ctx, q, user.ID)
	if err != nil {
		return nil, err
	}
	limit := s.DailyLimit(ctx, q)
	remaining := limit - used
	if remaining < 0 {
		remaining = 0
	}
	return NewObj().
		Set("used_today", used).
		Set("daily_limit", limit).
		Set("remaining", remaining), nil
}

// MonthlyQuota 对齐 media_seek.monthly_quota。
func (s *Service) MonthlyQuota(ctx context.Context, q Querier, user *UserRef) (*Obj, error) {
	effID := s.effectiveUserID(ctx, q, user)
	limitPtr, err := s.userEntitlement(ctx, q, effID, "media_seek_monthly_limit")
	if err != nil {
		return nil, err
	}
	var limit int64
	if limitPtr != nil {
		limit = *limitPtr
	} else {
		limit = s.directLimit(ctx, q, "media_seek_paid_monthly_limit", 10)
	}
	var used int64
	for _, fid := range s.familyUserIDs(ctx, q, effID) {
		n, err := s.usedThisMonth(ctx, q, fid)
		if err != nil {
			return nil, err
		}
		used += n
	}
	exempt := false
	if ok, err := s.isWhitelistAccount(ctx, q, user.ID); err == nil {
		exempt = ok
	} else {
		s.deps.Log.Warn("求片额度：白名单判定失败，按不免额处理",
			"user", user.ID, "error", err)
	}
	var remaining int64
	if exempt {
		remaining = limit
	} else {
		remaining = limit - used
		if remaining < 0 {
			remaining = 0
		}
	}
	return NewObj().
		Set("kind", "paid").
		Set("monthly_limit", limit).
		Set("monthly_used", used).
		Set("monthly_remaining", remaining).
		Set("monthly_exempt", exempt), nil
}

// ---------------- 附议 ----------------

// weightedVotesFor 对齐 media_seek.weighted_votes_for。
func (s *Service) weightedVotesFor(ctx context.Context, q Querier, ids []int64) (map[int64]int64, error) {
	out := map[int64]int64{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx,
		`SELECT request_id, COALESCE(SUM(COALESCE(weight_snapshot, 1)), 0)
		 FROM movie_request_votes WHERE request_id = ANY($1)
		 GROUP BY request_id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var rid, total int64
		if err := rows.Scan(&rid, &total); err != nil {
			return nil, err
		}
		out[rid] = total
	}
	return out, rows.Err()
}

// votedIDs 对齐 media_seek.voted_ids。
func (s *Service) votedIDs(ctx context.Context, q Querier, userID int64, ids []int64) (map[int64]bool, error) {
	out := map[int64]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx,
		`SELECT request_id FROM movie_request_votes
		 WHERE user_id = $1 AND request_id = ANY($2)`, userID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var rid int64
		if err := rows.Scan(&rid); err != nil {
			return nil, err
		}
		out[rid] = true
	}
	return out, rows.Err()
}

// voterIDs 对齐 media_seek.voter_ids（id 序）。
func (s *Service) voterIDs(ctx context.Context, q Querier, requestID int64, excludeUserID *int64) ([]int64, error) {
	sql := `SELECT user_id FROM movie_request_votes WHERE request_id = $1`
	args := []any{requestID}
	if excludeUserID != nil {
		sql += ` AND user_id <> $2`
		args = append(args, *excludeUserID)
	}
	sql += ` ORDER BY id`
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		out = append(out, uid)
	}
	return out, rows.Err()
}

// dailyVotesUsed 对齐 media_seek.daily_votes_used。
func (s *Service) dailyVotesUsed(ctx context.Context, q Querier, userID int64) (int64, error) {
	var n int64
	err := q.QueryRow(ctx,
		`SELECT count(*) FROM movie_request_votes WHERE user_id = $1 AND created_at >= $2`,
		userID, clockutil.TodayStartUTCNaive()).Scan(&n)
	return n, err
}

// voteResult 是 ensure/toggle 的返回面（对齐 Python dict）。
type voteOutcome struct {
	Obj     *Obj
	ValErr  string // 非空 = Python ValueError(msg)
	Voted   bool
	Added   bool
	Limited bool
}

// ensureVote 对齐 media_seek.ensure_vote：在调用方事务内执行并
// **提交该事务**（Python 内部 commit 语义）；ValErr 时不提交、由
// 调用方回滚。
func (s *Service) ensureVote(ctx context.Context, tx pgx.Tx, user *UserRef, requestID int64) (*voteOutcome, error) {
	if !s.VoteEnabled(ctx, tx) {
		return &voteOutcome{ValErr: "附议功能已关闭"}, nil
	}
	if err := lockUserRow(ctx, tx, user.ID); err != nil {
		return nil, err
	}
	req, err := scanRequest(tx.QueryRow(ctx,
		`SELECT `+requestCols+` FROM movie_requests WHERE id = $1 FOR UPDATE`, requestID))
	if err == pgx.ErrNoRows {
		return &voteOutcome{ValErr: "求片不存在"}, nil
	}
	if err != nil {
		return nil, err
	}
	if req.Status != "pending" {
		return &voteOutcome{ValErr: "该求片已处理，不能附议"}, nil
	}
	if req.UserID == user.ID {
		return &voteOutcome{ValErr: "不能给自己的求片附议"}, nil
	}
	voted, err := s.votedIDs(ctx, tx, user.ID, []int64{requestID})
	if err != nil {
		return nil, err
	}
	if voted[requestID] {
		return &voteOutcome{Obj: NewObj().Set("voted", true).Set("added", false), Voted: true}, nil
	}
	usedVotes, err := s.dailyVotesUsed(ctx, tx, user.ID)
	if err != nil {
		return nil, err
	}
	if usedVotes >= s.DailyVoteLimit(ctx, tx) {
		return &voteOutcome{Obj: NewObj().Set("voted", false).Set("limited", true), Limited: true}, nil
	}
	now := wallNow()
	if _, err := tx.Exec(ctx,
		`INSERT INTO movie_request_votes (request_id, user_id, weight_snapshot, created_at)
		 VALUES ($1, $2, 1, $3)`, requestID, user.ID, now); err != nil {
		return nil, err
	}
	newCount := req.VoteCount + 1
	if _, err := tx.Exec(ctx,
		`UPDATE movie_requests SET vote_count = $1 WHERE id = $2`, newCount, requestID); err != nil {
		return nil, err
	}
	weighted, err := s.weightedVotesFor(ctx, tx, []int64{requestID})
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &voteOutcome{
		Obj: NewObj().
			Set("voted", true).Set("added", true).Set("limited", false).
			Set("vote_count", newCount).Set("weighted_vote_count", weighted[requestID]),
		Voted: true, Added: true,
	}, nil
}

// ToggleVote 对齐 media_seek.toggle_vote（同 ensure 的事务口径）。
func (s *Service) ToggleVote(ctx context.Context, tx pgx.Tx, user *UserRef, requestID int64) (*voteOutcome, error) {
	if !s.VoteEnabled(ctx, tx) {
		return &voteOutcome{ValErr: "附议功能已关闭"}, nil
	}
	if err := lockUserRow(ctx, tx, user.ID); err != nil {
		return nil, err
	}
	req, err := scanRequest(tx.QueryRow(ctx,
		`SELECT `+requestCols+` FROM movie_requests WHERE id = $1 FOR UPDATE`, requestID))
	if err == pgx.ErrNoRows {
		return &voteOutcome{ValErr: "求片不存在"}, nil
	}
	if err != nil {
		return nil, err
	}
	if req.Status != "pending" {
		return &voteOutcome{ValErr: "该求片已处理，不能附议"}, nil
	}
	if req.UserID == user.ID {
		return &voteOutcome{ValErr: "不能给自己的求片附议"}, nil
	}
	var existingID *int64
	err = tx.QueryRow(ctx,
		`SELECT id FROM movie_request_votes WHERE request_id = $1 AND user_id = $2`,
		requestID, user.ID).Scan(&existingID)
	if err != nil && err != pgx.ErrNoRows {
		return nil, err
	}
	var newCount int64
	votedNow := false
	if existingID != nil {
		if _, err := tx.Exec(ctx,
			`DELETE FROM movie_request_votes WHERE id = $1`, *existingID); err != nil {
			return nil, err
		}
		newCount = req.VoteCount - 1
		if newCount < 0 {
			newCount = 0
		}
	} else {
		usedVotes, err := s.dailyVotesUsed(ctx, tx, user.ID)
		if err != nil {
			return nil, err
		}
		if usedVotes >= s.DailyVoteLimit(ctx, tx) {
			return &voteOutcome{ValErr: "今日附议已达上限"}, nil
		}
		now := wallNow()
		if _, err := tx.Exec(ctx,
			`INSERT INTO movie_request_votes (request_id, user_id, weight_snapshot, created_at)
			 VALUES ($1, $2, 1, $3)`, requestID, user.ID, now); err != nil {
			return nil, err
		}
		newCount = req.VoteCount + 1
		votedNow = true
	}
	if _, err := tx.Exec(ctx,
		`UPDATE movie_requests SET vote_count = $1 WHERE id = $2`, newCount, requestID); err != nil {
		return nil, err
	}
	weighted, err := s.weightedVotesFor(ctx, tx, []int64{requestID})
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &voteOutcome{
		Obj: NewObj().
			Set("voted", votedNow).Set("vote_count", newCount).
			Set("weighted_vote_count", weighted[requestID]),
		Voted: votedNow, Added: true, // 事务已在上方提交（Added＝已提交标记）
	}, nil
}

// ---------------- 到货联动 ----------------

// SyncSeekLibraryRow 对齐 store 面的 sync_seek_library_row（源在
// media_seek.py 同名函数）：有变更返回 true，提交由调用方负责。
func (s *Service) SyncSeekLibraryRow(ctx context.Context, q Querier, row *RequestRow) (bool, error) {
	if !activeStatuses[row.Status] {
		return false, nil
	}
	kind := "seek"
	if row.RequestKind != nil && *row.RequestKind != "" {
		kind = *row.RequestKind
	}
	if kindClass(&kind) != "seek" {
		return false, nil
	}
	tmdbText := row.tmdbStr()
	if tmdbText == "" {
		return false, nil
	}
	found, _, err := s.findLibraryItem(ctx, q, tmdbText)
	if err != nil || !found {
		return false, err
	}
	if _, err := q.Exec(ctx,
		`UPDATE movie_requests SET status = 'completed' WHERE id = $1`, row.ID); err != nil {
		return false, err
	}
	row.Status = "completed"
	if s.deps.Publish != nil {
		s.deps.Publish(ctx, q, "seek.fulfilled", map[string]any{"request_id": row.ID})
	}
	return true, nil
}

// ---------------- 通知 ----------------

// notifyNewRequest 对齐端点落单后的双路通知（站内信 + TG 管理员）。
func (s *Service) notifyNewRequest(ctx context.Context, user *UserRef, name string, requestID int64, staffTitle, staffContent string) {
	if s.deps.NotifyStaff != nil {
		rid := requestID
		s.deps.NotifyStaff(ctx, staffTitle, staffContent, "media_seek", &rid)
	}
	s.notifyStaffTG(ctx, user, name, requestID)
}

// newRequestNotifyEnabled 对齐 tg_bot.features.new_request_notify_enabled
// （缺行/空值/读失败都按开）。
func (s *Service) newRequestNotifyEnabled(ctx context.Context, q Querier) bool {
	value, found, err := cfgRowNullable(ctx, q, "tg_notify_new_request_enabled")
	if err != nil || !found || value == nil {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(*value)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// notifyStaffTG 对齐 tg_bot.features._notify_staff_about_request。
func (s *Service) notifyStaffTG(ctx context.Context, user *UserRef, name string, requestID int64) {
	if s.deps.TGSender == nil {
		return
	}
	pool := s.deps.Pool
	if !s.newRequestNotifyEnabled(ctx, pool) {
		return
	}
	rows, err := pool.Query(ctx,
		`SELECT telegram_id FROM web_users
		 WHERE is_staff = true AND is_active = true AND telegram_id IS NOT NULL`)
	if err != nil {
		s.deps.Log.Warn("TG 求片管理员通知：查管理员失败", "error", err)
		return
	}
	defer rows.Close()
	var chatIDs []int64
	for rows.Next() {
		var tid int64
		if err := rows.Scan(&tid); err == nil {
			chatIDs = append(chatIDs, tid)
		}
	}
	rows.Close()
	text := "▎<b>新的求片请求</b>\n" +
		"· 👤 <b>用户</b> | " + pyEsc(user.Username) + "\n" +
		"· 🎬 <b>片名</b> | <b>" + pyEsc(name) + "</b>\n" +
		"· 🔢 <b>请求编号</b> | <code>#" + strconv.FormatInt(requestID, 10) + "</code>"
	for _, chatID := range chatIDs {
		if _, reason := s.deps.TGSender.SendMessage(ctx, chatID, text, nil, nil); reason != "" {
			s.deps.Log.Warn("TG 求片管理员通知失败", "chat", chatID, "request", requestID, "reason", reason)
		}
	}
}

// pyEsc 对齐 Python html.escape（quote=True）。
func pyEsc(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;", "<", "&lt;", ">", "&gt;",
		"\"", "&quot;", "'", "&#x27;",
	)
	return r.Replace(s)
}

// resolveSeekRealm 对齐 api/user.py 的 _resolve_seek_realm。
func (s *Service) resolveSeekRealm(ctx context.Context, q Querier, user *UserRef, requested *int64) (*int64, error) {
	if requested != nil {
		realm, err := s.getRealm(ctx, q, requested)
		if err != nil {
			return nil, err
		}
		if realm == nil {
			return nil, Errf(400, "服不存在: #%d", *requested)
		}
		id := *requested
		return &id, nil
	}
	rows, err := q.Query(ctx,
		`SELECT DISTINCT realm_id FROM user_subscriptions
		 WHERE user_id = $1 AND status = 'active' AND end_date > $2 AND realm_id IS NOT NULL`,
		user.ID, wallNow())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []*int64
	for rows.Next() {
		var rid *int64
		if err := rows.Scan(&rid); err != nil {
			return nil, err
		}
		found = append(found, rid)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(found) == 1 {
		return found[0], nil
	}
	return nil, nil
}
