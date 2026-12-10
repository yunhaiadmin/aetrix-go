package tgbot

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// 本文件全量移植 cedar backend/tg_bot/proactive.py：Telegram 主动
// 私聊提醒（求片到货 / 转存终态）。两件事分开开关、缺行默认开；
// 合并窗口内按用户合并发送；失败有限次退避、永久失败标 blocked；
// 用户偏好关了的整批标 muted。核心侧 sync/maybe_sync（扫描侧到货
// 联动）已随 S3 落在本文件（SyncArrivedRequests /
// MaybeSyncStoreArrivals），触发点在 scanqueue 扫描成功收尾。

// PluginID 本功能对应的内置插件 id。
const PluginID = "aetrix.proactive-notify"

const (
	KeyStore    = "tg_notify_store_arrival_enabled"
	KeyTransfer = "tg_notify_transfer_done_enabled"
	KeyWindow   = "tg_notify_merge_window_sec"

	DefaultWindowSec = 60
	MaxWindowSec     = 3600
	MaxSendAttempts  = 3
	MaxLines         = 20
	TextLimit        = 3800
	InflightStaleSec = 120
)

var backoffSec = []int{30, 120, 480}

const (
	KindArrival = "store_arrival"
	KindOK      = "transfer_ok"
	KindFail    = "transfer_fail"
)

var userTriggers = map[string]bool{
	"store_want": true, "prefetch": true, "playback": true,
}

// FailText 内部错误码 → 人话（未知码用通用说法）。
var FailText = map[string]string{
	"no_binding":                    "网盘绑定失效了，请到网页重新绑定后再试",
	"auth_error":                    "网盘授权失效了，请到网页重新绑定后再试",
	"dead":                          "片源已经失效，暂时转不过去",
	"unsupported":                   "这种片源暂时不支持转到你的网盘",
	"no_drive":                      "找不到源文件，暂时转不过去",
	"no_source_fid":                 "找不到源文件，暂时转不过去",
	"orphan":                        "文件转过去了，但暂时还不能播",
	"item_gone":                     "这部片已经下架了",
	"retriable":                     "转存没有完成，可以稍后再试",
	"insufficient_space":            "网盘空间不够，清理一些再试",
	"copy_unresolved":               "转存结果对不上，没有登记成功",
	"cross_provider_relay_disabled": "跨网盘转存暂时关闭了",
	"file_only_copy_unavailable":    "当前网盘授权没法转存这个文件，请重新绑定后再试",
	"worker_error":                  "转存中途出了问题，可以稍后再试",
	"provider_removed":              "这个网盘已经不再支持转存",
	"ops_cancelled":                 "这次转存被取消了",
}

// GenericFail 未知错误码的通用说法。
const GenericFail = "转存没有完成，可以稍后再试"

// HumanFailReason 错误码说成人话。
func HumanFailReason(errorKind string) string {
	if t, ok := FailText[strings.TrimSpace(errorKind)]; ok {
		return t
	}
	return GenericFail
}

// Notice 是 tg_proactive_notices 一行。
type Notice struct {
	ID            int64
	Kind          string
	SubjectID     int64
	UserID        int64
	Title         string
	Detail        string
	Status        string
	Attempts      int
	NextAttemptAt *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// MovieRequestRow note 入队用到的求片行子集。
type MovieRequestRow struct {
	ID        int64
	UserID    *int64
	Status    string
	MovieName string
}

// TransferJobRow note 入队用到的转存行子集。
type TransferJobRow struct {
	ID         int64
	Status     string
	OwnerScope string
	Trigger    string
	OwnerRef   string
	ItemID     *int64
	ErrorKind  string
}

// Proactive 主动播报本体。启停判定经注入的注册表口径函数（异常
// 放行在注入侧与本包双保险）。
type Proactive struct {
	Pool   *pgxpool.Pool
	Cfg    *bizcfg.Reader
	Sender *Sender
	Log    *slog.Logger

	// PluginActive 对齐 _plugin_active（registry.is_enabled 查本插件）。
	PluginActive func(ctx context.Context, q Querier) bool
	// SeekFaceActive 对齐 _seek_face_active（求片消费面口径）。
	SeekFaceActive func(ctx context.Context, q Querier) bool
	// Wake 对齐 wake_flusher 的调度器 request_run(PLUGIN_ID, "flush")。
	Wake func()
}

func (p *Proactive) log() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

func nowWall() time.Time {
	n := time.Now()
	return time.Date(n.Year(), n.Month(), n.Day(), n.Hour(), n.Minute(),
		n.Second(), n.Nanosecond(), time.UTC)
}

// FlusherEnabled TG_PROACTIVE_FLUSHER 环境开关（缺省开）。
func FlusherEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("TG_PROACTIVE_FLUSHER"))) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

func isTrue(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// configOn 缺行按 default；显式写了值按值走；查询异常回 default。
// 直查库（对齐 Python 在会话上直查 SystemConfig，不走缓存）。
func (p *Proactive) configOn(ctx context.Context, q Querier, key string, def bool) bool {
	var value *string
	err := q.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&value)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			p.log().Warn("主动提醒开关读取失败", "key", key, "error", err)
		}
		return def
	}
	if value == nil {
		return false
	}
	return isTrue(*value)
}

// StoreArrivalEnabled 到货开关（缺行=开）。
func (p *Proactive) StoreArrivalEnabled(ctx context.Context, q Querier) bool {
	return p.configOn(ctx, q, KeyStore, true)
}

// TransferDoneEnabled 转存终态开关（缺行=开）。
func (p *Proactive) TransferDoneEnabled(ctx context.Context, q Querier) bool {
	return p.configOn(ctx, q, KeyTransfer, true)
}

// MergeWindowSec 合并窗口秒数（缺省 60，钳 [0, 3600]）。
func (p *Proactive) MergeWindowSec(ctx context.Context, q Querier) int {
	var value *string
	err := q.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, KeyWindow).Scan(&value)
	raw := ""
	if err == nil && value != nil {
		raw = strings.TrimSpace(*value)
	}
	v := DefaultWindowSec
	if err == nil && raw != "" {
		n, convErr := strconv.Atoi(raw)
		if convErr != nil {
			return DefaultWindowSec
		}
		v = n
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return DefaultWindowSec
	}
	if v < 0 {
		return 0
	}
	if v > MaxWindowSec {
		return MaxWindowSec
	}
	return v
}

func (p *Proactive) pluginActive(ctx context.Context, q Querier) bool {
	if p.PluginActive == nil {
		return true
	}
	defer func() { _ = recover() }()
	return p.PluginActive(ctx, q)
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// claim 插入一行 pending（保存点语义：撞唯一约束只回滚这一插）。
// 已有行回 false，不抛给调用方。
func (p *Proactive) claim(ctx context.Context, tx pgx.Tx, kind string, subjectID, userID int64, title, detail string) bool {
	if title == "" {
		title = "这部片"
	}
	title = truncRunes(title, 255)
	detail = truncRunes(detail, 200)
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false
	}
	now := nowWall()
	_, err = sp.Exec(ctx,
		`INSERT INTO tg_proactive_notices (kind, subject_id, user_id, title, detail, status, attempts, next_attempt_at, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,'pending',0,NULL,$6,$6)`,
		kind, subjectID, userID, title, detail, now)
	if err != nil {
		_ = sp.Rollback(ctx)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return false
		}
		p.log().Warn("主动提醒入队失败", "kind", kind, "subject", subjectID, "error", err)
		return false
	}
	if err := sp.Commit(ctx); err != nil {
		return false
	}
	return true
}

// boundUserIDs 只留下绑了 Telegram 的用户。
func (p *Proactive) boundUserIDs(ctx context.Context, q Querier, userIDs []int64) ([]int64, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx,
		`SELECT id FROM web_users WHERE id = ANY($1) AND telegram_id IS NOT NULL AND telegram_id != 0`,
		userIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// NoteStoreRequestCompleted 求片行已 completed 时，给求片人和附议
// 人各入队一次。voterIDs 为 nil = 从 votes 全量派生；非 nil（含空）
// = 只用该名单。调用方负责提交（tx 语义与 Python 会话一致）。
func (p *Proactive) NoteStoreRequestCompleted(ctx context.Context, tx pgx.Tx, req *MovieRequestRow, voterIDs *[]int64) (int, error) {
	if !p.pluginActive(ctx, tx) {
		return 0, nil
	}
	if !p.StoreArrivalEnabled(ctx, tx) {
		return 0, nil
	}
	if req.Status != "completed" {
		return 0, nil
	}
	idSet := map[int64]bool{}
	var ids []int64
	add := func(id int64) {
		if !idSet[id] {
			idSet[id] = true
			ids = append(ids, id)
		}
	}
	// 第二批：请求人不再入队 proactive 到货文字——他的到货通知改由
	// 求片状态卡承担（NotifySeekCompleted → biz 接线 →
	// SendSeekStatusCard，卡渲染／发送失败时回落文字版）；附议人仍走
	// 原有文字提醒。否则请求人会同时收到文字＋卡两条 TG 消息。
	// 覆盖设计稿 §8.1「求片状态变化不带图」原口径。
	var voters []int64
	if voterIDs != nil {
		voters = *voterIDs
	} else {
		rows, err := tx.Query(ctx,
			`SELECT user_id FROM movie_request_votes WHERE request_id = $1`, req.ID)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		for rows.Next() {
			var uid *int64
			if err := rows.Scan(&uid); err != nil {
				return 0, err
			}
			if uid != nil {
				voters = append(voters, *uid)
			}
		}
		if err := rows.Err(); err != nil {
			return 0, err
		}
	}
	for _, uid := range voters {
		add(uid)
	}
	title := strings.TrimSpace(req.MovieName)
	if title == "" {
		title = "这部片"
	}
	bound, err := p.boundUserIDs(ctx, tx, ids)
	if err != nil {
		return 0, err
	}
	claimed := 0
	for _, uid := range bound {
		if p.claim(ctx, tx, KindArrival, req.ID, uid, title, "") {
			claimed++
		}
	}
	return claimed, nil
}

// seekFaceActive 对齐 _seek_face_active（异常放行，与 pluginActive
// 同口径的双保险）。
func (p *Proactive) seekFaceActive(ctx context.Context, q Querier) bool {
	if p.SeekFaceActive == nil {
		return true
	}
	defer func() { _ = recover() }()
	return p.SeekFaceActive(ctx, q)
}

// SyncArrivedRequests 对齐 tg_bot.proactive.sync_arrived_requests
// （扫描侧到货联动，S1 移植时预告「随 S3/S4 落地」）：处理中的
// 求片（补缺集行除外，它的完成只认缺集核算）若 tmdb 已对上库内
// 可见条目，当场标 completed 并给求片人/附议人入队到货私聊。
// 整轮一个事务；任一行异常整轮回滚并回 0（Python 侧 _work 捕获
// 异常只记账的口径）。返回翻转行数。
func (p *Proactive) SyncArrivedRequests(ctx context.Context) int {
	if !p.pluginActive(ctx, p.Pool) {
		return 0
	}
	if !p.seekFaceActive(ctx, p.Pool) {
		return 0
	}
	if !p.StoreArrivalEnabled(ctx, p.Pool) {
		return 0
	}
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		p.log().Warn("求片到货联动开事务失败", "err", err)
		return 0
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx,
		`SELECT id, user_id, movie_name, tmdb_id FROM movie_requests
		 WHERE status IN ('pending', 'approved')
		   AND tmdb_id IS NOT NULL AND tmdb_id <> ''
		   AND coalesce(request_kind, 'seek') <> 'missing_episodes'`)
	if err != nil {
		p.log().Warn("求片到货联动查询失败", "err", err)
		return 0
	}
	type arrivedRow struct {
		id     int64
		userID *int64
		name   string
		tmdb   string
	}
	var list []arrivedRow
	for rows.Next() {
		var r arrivedRow
		var name, tmdb *string
		if err := rows.Scan(&r.id, &r.userID, &name, &tmdb); err != nil {
			rows.Close()
			p.log().Warn("求片到货联动读行失败", "err", err)
			return 0
		}
		if name != nil {
			r.name = *name
		}
		if tmdb != nil {
			r.tmdb = *tmdb
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		p.log().Warn("求片到货联动读行失败", "err", err)
		return 0
	}
	changed := 0
	for _, r := range list {
		// emby_items.tmdb_id 是 text 列：Python 侧 find_library_item
		// 也是拿字符串比对，这里绑 strip 后的字符串原形（非数字的
		// tmdb 串在 Python 侧同样对不上任何条目，自然跳过）。
		tmdbStr := strings.TrimSpace(r.tmdb)
		var found bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM emby_items
			 WHERE tmdb_id = $1 AND deleted_at IS NULL AND is_hidden = false)`,
			tmdbStr).Scan(&found); err != nil {
			p.log().Warn("求片到货联动在库判定失败", "err", err, "request_id", r.id)
			return 0
		}
		if !found {
			continue
		}
		if _, err := tx.Exec(ctx,
			`UPDATE movie_requests SET status = 'completed' WHERE id = $1`, r.id); err != nil {
			p.log().Warn("求片到货联动翻转失败", "err", err, "request_id", r.id)
			return 0
		}
		reqRow := &MovieRequestRow{ID: r.id, UserID: r.userID,
			Status: "completed", MovieName: r.name}
		if _, err := p.NoteStoreRequestCompleted(ctx, tx, reqRow, nil); err != nil {
			p.log().Warn("求片到货联动入队失败", "err", err, "request_id", r.id)
			return 0
		}
		changed++
	}
	if changed > 0 {
		if err := tx.Commit(ctx); err != nil {
			p.log().Warn("求片到货联动提交失败", "err", err)
			return 0
		}
	}
	return changed
}

// MaybeSyncStoreArrivals 对齐 maybe_sync_store_arrivals：扫描成功
// 后的入口。开关关着不起 goroutine；异常不外抛、不拖扫描收尾。
func (p *Proactive) MaybeSyncStoreArrivals() {
	if !p.StoreArrivalEnabled(context.Background(), p.Pool) {
		return
	}
	go func() {
		defer func() { _ = recover() }()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_ = p.SyncArrivedRequests(ctx)
	}()
}

// NoteTransferTerminal 转存任务已是 done/failed 时给发起用户入队。
func (p *Proactive) NoteTransferTerminal(ctx context.Context, tx pgx.Tx, job *TransferJobRow) (bool, error) {
	if !p.pluginActive(ctx, tx) {
		return false, nil
	}
	status := strings.TrimSpace(job.Status)
	if status != "done" && status != "failed" {
		return false, nil
	}
	if strings.TrimSpace(job.OwnerScope) != "user" {
		return false, nil
	}
	if !userTriggers[strings.TrimSpace(job.Trigger)] {
		return false, nil
	}
	if !p.TransferDoneEnabled(ctx, tx) {
		return false, nil
	}
	userID, err := strconv.ParseInt(strings.TrimSpace(job.OwnerRef), 10, 64)
	if err != nil {
		return false, nil
	}
	bound, err := p.boundUserIDs(ctx, tx, []int64{userID})
	if err != nil {
		return false, err
	}
	if len(bound) == 0 {
		return false, nil
	}
	title := p.ItemTitle(ctx, tx, job.ItemID)
	if status == "done" {
		return p.claim(ctx, tx, KindOK, job.ID, userID, title, ""), nil
	}
	reason := HumanFailReason(job.ErrorKind)
	return p.claim(ctx, tx, KindFail, job.ID, userID, title, reason), nil
}

// ItemTitle 通知里显示的片名（剧集拼「剧名 第X季第Y集」口径）。
func (p *Proactive) ItemTitle(ctx context.Context, q Querier, itemID *int64) string {
	if itemID == nil {
		return "这部片"
	}
	var name *string
	var seriesID *int64
	var season, episode *int
	err := q.QueryRow(ctx,
		`SELECT name, series_id, season_number, episode_number FROM emby_items WHERE id = $1`,
		*itemID).Scan(&name, &seriesID, &season, &episode)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			p.log().Warn("主动提醒查片名失败", "item", *itemID, "error", err)
		}
		return "这部片"
	}
	nameStr := ""
	if name != nil {
		nameStr = strings.TrimSpace(*name)
	}
	if seriesID == nil {
		if nameStr == "" {
			return "这部片"
		}
		return nameStr
	}
	var seriesName *string
	err = q.QueryRow(ctx,
		`SELECT name FROM emby_items WHERE id = $1`, *seriesID).Scan(&seriesName)
	seriesStr := ""
	if err == nil && seriesName != nil {
		seriesStr = strings.TrimSpace(*seriesName)
	}
	if seriesStr == "" {
		if nameStr == "" {
			return "这部片"
		}
		return nameStr
	}
	if season != nil && episode != nil {
		return seriesStr + " 第" + strconv.Itoa(*season) + "季第" + strconv.Itoa(*episode) + "集"
	}
	if nameStr != "" {
		return seriesStr + " · " + nameStr
	}
	return seriesStr
}

func esc(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
	)
	return r.Replace(s)
}

func noticeLine(row Notice) string {
	title := row.Title
	if title == "" {
		title = "这部片"
	}
	title = esc(title)
	switch row.Kind {
	case KindArrival:
		return "你要的《" + title + "》到了"
	case KindOK:
		return "《" + title + "》可以看了"
	default:
		reason := row.Detail
		if reason == "" {
			reason = GenericFail
		}
		return "《" + title + "》没转成：" + esc(reason)
	}
}

// RenderNotice 拼一条合并消息（失败项排前；按钮口径见 Python）。
func RenderNotice(rows []Notice, watchURL string) (string, map[string]any) {
	ordered := append([]Notice(nil), rows...)
	sort.SliceStable(ordered, func(i, j int) bool {
		fi, fj := 0, 0
		if ordered[i].Kind != KindFail {
			fi = 1
		}
		if ordered[j].Kind != KindFail {
			fj = 1
		}
		if fi != fj {
			return fi < fj
		}
		return ordered[i].ID < ordered[j].ID
	})
	hidden := 0
	shown := ordered
	if len(ordered) > MaxLines {
		hidden = len(ordered) - MaxLines
		shown = ordered[:MaxLines]
	}
	hasFail := false
	hasArrival := false
	for _, row := range ordered {
		if row.Kind == KindFail {
			hasFail = true
		}
		if row.Kind == KindArrival || row.Kind == KindOK {
			hasArrival = true
		}
	}
	var text string
	if len(ordered) == 1 && hidden == 0 {
		text = noticeLine(ordered[0])
		if hasFail {
			text += "\n想再了解，私聊发 /whyplay"
		}
	} else {
		lines := []string{"这几部有消息："}
		for _, row := range shown {
			lines = append(lines, "· "+noticeLine(row))
		}
		if hidden > 0 {
			lines = append(lines, "还有 "+strconv.Itoa(hidden)+" 部")
		}
		if hasFail {
			lines = append(lines, "想再了解，私聊发 /whyplay")
		}
		text = strings.Join(lines, "\n")
	}
	if len([]rune(text)) > TextLimit {
		text = string([]rune(text)[:TextLimit-1]) + "…"
	}
	var buttons []any
	if hasFail {
		buttons = append(buttons, []any{map[string]any{
			"text": "为什么播不了", "callback_data": "menu:whyplay",
		}})
	}
	if watchURL != "" && hasArrival {
		buttons = append(buttons, []any{map[string]any{
			"text": "去看看", "url": watchURL,
		}})
	}
	if len(buttons) == 0 {
		return text, nil
	}
	return text, map[string]any{"inline_keyboard": buttons}
}

// WatchURL 「去看看」落点：site_url 直查（不走缓存）+ /game/wishlist。
func (p *Proactive) WatchURL(ctx context.Context, q Querier) string {
	base, err := p.Cfg.ReadValue(ctx, q, "site_url", "")
	if err != nil {
		return ""
	}
	base = strings.TrimSpace(base)
	if base == "" {
		return ""
	}
	return strings.TrimRight(base, "/") + "/game/wishlist"
}

func permanentFailure(errText string) bool {
	t := strings.ToLower(errText)
	for _, needle := range []string{
		"403", "forbidden", "blocked", "deactivated", "chat not found",
		"user not found", "bot can't initiate", "have no rights",
		"peer_id_invalid",
	} {
		if strings.Contains(t, needle) {
			return true
		}
	}
	return false
}

func (p *Proactive) send(ctx context.Context, chatID int64, text string, markup map[string]any) (ok bool, errText string) {
	defer func() {
		if r := recover(); r != nil {
			p.log().Warn("主动提醒发送抛错", "chat", chatID, "error", r)
			ok, errText = false, "发送异常"
		}
	}()
	parseMode := "HTML"
	var markupAny any
	if markup != nil {
		markupAny = markup
	}
	return p.Sender.SendMessage(ctx, chatID, text, markupAny, &parseMode)
}

// FlushDue 把到点的 pending 按用户合并后发出。返回实际调用发送的
// 次数。now 为零时取当前墙钟。
func (p *Proactive) FlushDue(ctx context.Context, now time.Time) int {
	if now.IsZero() {
		now = nowWall()
	}
	ctx2 := ctx
	if !p.pluginActive(ctx2, p.Pool) {
		return 0
	}
	storeOn := p.StoreArrivalEnabled(ctx, p.Pool)
	transferOn := p.TransferDoneEnabled(ctx, p.Pool)
	if !storeOn && !transferOn {
		return 0
	}
	p.requeueStaleInflight(ctx, now)
	window := p.MergeWindowSec(ctx, p.Pool)
	rows, err := p.Pool.Query(ctx,
		`SELECT DISTINCT user_id FROM tg_proactive_notices WHERE status = 'pending'`)
	if err != nil {
		p.log().Warn("主动提醒待发用户查询失败", "error", err)
		return 0
	}
	var userIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			userIDs = append(userIDs, id)
		}
	}
	rows.Close()
	sentCalls := 0
	for _, uid := range userIDs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					p.log().Warn("主动提醒发送失败", "user", uid, "error", r)
				}
			}()
			sentCalls += p.flushUser(ctx, uid, now, window, storeOn, transferOn)
		}()
	}
	return sentCalls
}

func (p *Proactive) requeueStaleInflight(ctx context.Context, now time.Time) {
	cutoff := now.Add(-time.Duration(InflightStaleSec) * time.Second)
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx,
		`SELECT id, attempts FROM tg_proactive_notices
		 WHERE status = 'inflight' AND updated_at IS NOT NULL AND updated_at <= $1`,
		cutoff)
	if err != nil {
		return
	}
	type staleRow struct {
		id       int64
		attempts int
	}
	var stale []staleRow
	for rows.Next() {
		var s staleRow
		var attempts *int
		if err := rows.Scan(&s.id, &attempts); err == nil {
			if attempts != nil {
				s.attempts = *attempts
			}
			stale = append(stale, s)
		}
	}
	rows.Close()
	if len(stale) == 0 {
		return
	}
	for _, s := range stale {
		status := "pending"
		if s.attempts >= MaxSendAttempts {
			status = "gave_up"
		}
		_, _ = tx.Exec(ctx,
			`UPDATE tg_proactive_notices SET status=$2, updated_at=$3 WHERE id=$1`,
			s.id, status, now)
	}
	_ = tx.Commit(ctx)
}

func (p *Proactive) flushUser(ctx context.Context, userID int64, now time.Time, window int, storeOn, transferOn bool) int {
	rows, err := p.Pool.Query(ctx,
		`SELECT id, kind, subject_id, user_id, title, detail, status, attempts, next_attempt_at, created_at, updated_at
		 FROM tg_proactive_notices WHERE user_id = $1 AND status = 'pending' ORDER BY id`,
		userID)
	if err != nil {
		p.log().Warn("主动提醒待发行查询失败", "user", userID, "error", err)
		return 0
	}
	var pending []Notice
	for rows.Next() {
		n, err := scanNotice(rows)
		if err == nil {
			pending = append(pending, n)
		}
	}
	rows.Close()
	var batch []Notice
	for _, row := range pending {
		switch row.Kind {
		case KindArrival:
			if storeOn {
				batch = append(batch, row)
			}
		case KindOK, KindFail:
			if transferOn {
				batch = append(batch, row)
			}
		}
	}
	if len(batch) == 0 {
		return 0
	}
	if !TGAllowed(ctx, p.Pool, &userID, CatSeek) {
		tx, err := p.Pool.Begin(ctx)
		if err != nil {
			return 0
		}
		defer tx.Rollback(ctx)
		for _, row := range batch {
			_, _ = tx.Exec(ctx,
				`UPDATE tg_proactive_notices SET status='muted', updated_at=$2 WHERE id=$1`,
				row.ID, now)
		}
		_ = tx.Commit(ctx)
		return 0
	}
	return p.flushBatch(ctx, userID, batch, now, window)
}

func scanNotice(rows pgx.Rows) (Notice, error) {
	var n Notice
	var attempts *int
	err := rows.Scan(&n.ID, &n.Kind, &n.SubjectID, &n.UserID, &n.Title,
		&n.Detail, &n.Status, &attempts, &n.NextAttemptAt, &n.CreatedAt,
		&n.UpdatedAt)
	if attempts != nil {
		n.Attempts = *attempts
	}
	return n, err
}

func (p *Proactive) flushBatch(ctx context.Context, userID int64, rows []Notice, now time.Time, window int) int {
	var ready []Notice
	for _, row := range rows {
		if row.NextAttemptAt == nil || !row.NextAttemptAt.After(now) {
			ready = append(ready, row)
		}
	}
	if len(ready) == 0 {
		return 0
	}
	oldest := ready[0].CreatedAt
	for _, row := range ready {
		if row.CreatedAt.Before(oldest) {
			oldest = row.CreatedAt
		}
	}
	if oldest.Add(time.Duration(window) * time.Second).After(now) {
		return 0
	}
	// 领取（条件 UPDATE，只领仍 pending 的行）。
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return 0
	}
	var claimed []int64
	for _, row := range ready {
		tag, err := tx.Exec(ctx,
			`UPDATE tg_proactive_notices SET status='inflight', attempts=$2, updated_at=$3
			 WHERE id=$1 AND status='pending'`,
			row.ID, row.Attempts+1, now)
		if err == nil && tag.RowsAffected() > 0 {
			claimed = append(claimed, row.ID)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0
	}
	if len(claimed) == 0 {
		return 0
	}
	qrows, err := p.Pool.Query(ctx,
		`SELECT id, kind, subject_id, user_id, title, detail, status, attempts, next_attempt_at, created_at, updated_at
		 FROM tg_proactive_notices WHERE id = ANY($1) ORDER BY id`, claimed)
	if err != nil {
		return 0
	}
	var claimedRows []Notice
	for qrows.Next() {
		n, err := scanNotice(qrows)
		if err == nil {
			claimedRows = append(claimedRows, n)
		}
	}
	qrows.Close()

	var chatID *int64
	err = p.Pool.QueryRow(ctx,
		`SELECT telegram_id FROM web_users WHERE id = $1`, userID).Scan(&chatID)
	if err != nil || chatID == nil || *chatID == 0 {
		p.markStatus(ctx, claimedRows, "blocked", now, false)
		return 0
	}
	text, markup := RenderNotice(claimedRows, p.WatchURL(ctx, p.Pool))
	ok, errText := p.send(ctx, *chatID, text, markup)
	if ok {
		p.markStatus(ctx, claimedRows, "sent", now, false)
		return 1
	}
	if permanentFailure(errText) {
		p.markStatus(ctx, claimedRows, "blocked", now, false)
		p.log().Info("主动提醒不再重试（对方收不到）", "user", userID)
		return 1
	}
	// 可重试：逐行退避或放弃。
	tx2, err := p.Pool.Begin(ctx)
	if err != nil {
		return 1
	}
	defer tx2.Rollback(ctx)
	for _, row := range claimedRows {
		if row.Attempts >= MaxSendAttempts {
			_, _ = tx2.Exec(ctx,
				`UPDATE tg_proactive_notices SET status='gave_up', next_attempt_at=NULL, updated_at=$2 WHERE id=$1`,
				row.ID, now)
		} else {
			step := row.Attempts - 1
			if step < 0 {
				step = 0
			}
			if step > len(backoffSec)-1 {
				step = len(backoffSec) - 1
			}
			next := now.Add(time.Duration(backoffSec[step]) * time.Second)
			_, _ = tx2.Exec(ctx,
				`UPDATE tg_proactive_notices SET status='pending', next_attempt_at=$2, updated_at=$3 WHERE id=$1`,
				row.ID, next, now)
		}
	}
	_ = tx2.Commit(ctx)
	p.log().Info("主动提醒稍后重试", "user", userID)
	return 1
}

func (p *Proactive) markStatus(ctx context.Context, rows []Notice, status string, now time.Time, _ bool) {
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return
	}
	defer tx.Rollback(ctx)
	for _, row := range rows {
		_, _ = tx.Exec(ctx,
			`UPDATE tg_proactive_notices SET status=$2, updated_at=$3 WHERE id=$1`,
			row.ID, status, now)
	}
	_ = tx.Commit(ctx)
}

// WakeFlusher 唤醒播报冲刷（env 关或未注入时静默 no-op）。
func (p *Proactive) WakeFlusher() {
	if !FlusherEnabled() {
		return
	}
	if p.Wake == nil {
		return
	}
	defer func() { _ = recover() }()
	p.Wake()
}

// RunFlushTick 给定时调度用的一轮。异常不外抛。
func (p *Proactive) RunFlushTick(ctx context.Context) (sent int) {
	defer func() {
		if r := recover(); r != nil {
			p.log().Warn("主动提醒调度轮失败", "error", r)
			sent = 0
		}
	}()
	return p.FlushDue(ctx, time.Time{})
}
