// queries.go 对齐 tg_bot/queries.py：P1 自助查询（只读）——
// 查绑定 / 查转存 / 为什么播不了 / 查想看 + 观影时长榜聚合。
package tgbot

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

var providerText = map[string]string{"drive": "谷歌网盘", "pan115": "115 网盘"}

var bindingStatusText = map[string]string{
	"active": "正常", "invalid": "已失效", "expired": "已过期",
}

var jobStatusText = map[string]string{
	"pending": "排队中", "running": "转存中", "done": "已完成",
	"failed": "失败", "cancelled": "已取消",
}

var jobErrorText = map[string]string{
	"no_binding": "绑定已失效", "auth_error": "授权已失效",
	"dead": "原件已失效", "unsupported": "暂不支持该转存",
	"no_drive": "源文件缺失", "no_source_fid": "源文件缺失",
	"orphan": "副本权限异常", "item_gone": "原片已下架",
	"throttled": "触发限流，稍后再试", "retriable": "转存失败，可重试",
	"provider_removed": "该网盘已下线",
}

// BindingErrorMessages 对齐 user_bindings.BINDING_ERROR_MESSAGES
// （含 provider_removed）。
var BindingErrorMessages = map[string]string{
	"auth_error":          "账号凭据不对，请重新绑定。",
	"expired":             "登录已过期，请重新绑定。",
	"throttled":           "账号被限制，请稍后再试或更换账号绑定。",
	"pan115_vip_required": "该 115 账号不是 VIP，115 绑定需要 VIP 账号，请开通后重新绑定。",
	"quark_vip_required":  "该夸克账号不是会员，夸克绑定需要会员账号（免费账号下载限速、容量有限，无法正常使用），请开通会员后重新绑定。",
	"provider_removed":    "该网盘已下线，请改绑 Google Drive。",
}

const (
	queriesRecentLimit = 5
	queriesSearchLimit = 6
)

// PrivateOnlyText 对齐 queries.PRIVATE_ONLY_TEXT。
var PrivateOnlyText = Card(Title("私聊查询", nil),
	[]string{Row("🔒", "使用方式", "个人查询请私聊我发送，群里不查")})

// BindGuideShort 对齐 queries.BIND_GUIDE_SHORT。
const BindGuideShort = "🔗 请先在网页端「我的网盘」里绑定你的网盘，绑定后再回来查询。"

func fmtJobTime(t *time.Time) string {
	if t == nil {
		return "—"
	}
	return t.Format("01-02 15:04")
}

type transferJob struct {
	ID          int64
	ItemID      *int64
	Status      string
	ErrorKind   *string
	DestDriveID *string
	CreatedAt   *time.Time
}

func jobLine(job *transferJob, itemName string) string {
	status, ok := jobStatusText[job.Status]
	if !ok {
		status = escHTML(job.Status)
	}
	suffix := ""
	if job.Status == "failed" && job.ErrorKind != nil && *job.ErrorKind != "" {
		kind := *job.ErrorKind
		text, ok := jobErrorText[kind]
		if !ok {
			text = "原因码：" + escHTML(kind)
		}
		suffix = "（" + text + "）"
	}
	return fmt.Sprintf("• 《%s》｜%s%s｜%s",
		escHTML(itemName), status, suffix, fmtJobTime(job.CreatedAt))
}

func (b *Bot) itemName(ctx context.Context, itemID *int64) string {
	if itemID == nil {
		return "未知条目"
	}
	var name *string
	err := b.Pool.QueryRow(ctx,
		`SELECT name FROM emby_items WHERE id = $1`, *itemID).Scan(&name)
	if err != nil {
		return "未知条目"
	}
	if name == nil {
		return "None" // Python str(None)
	}
	return *name
}

func (b *Bot) userJobs(ctx context.Context, userID int64, trigger *string) []*transferJob {
	q := `SELECT id, item_id, coalesce(status, ''), error_kind, dest_drive_id, created_at
	        FROM emby_transfer_jobs
	       WHERE owner_scope = 'user' AND owner_ref = $1`
	args := []any{strconv.FormatInt(userID, 10)}
	if trigger != nil {
		q += ` AND trigger = $2`
		args = append(args, *trigger)
	}
	q += ` ORDER BY id DESC LIMIT $` + strconv.Itoa(len(args)+1)
	args = append(args, queriesRecentLimit)
	rows, err := b.Pool.Query(ctx, q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*transferJob
	for rows.Next() {
		j := &transferJob{}
		if err := rows.Scan(&j.ID, &j.ItemID, &j.Status, &j.ErrorKind,
			&j.DestDriveID, &j.CreatedAt); err != nil {
			continue
		}
		dest := ""
		if j.DestDriveID != nil {
			dest = *j.DestDriveID
		}
		if strings.HasPrefix(dest, "quark:") || strings.HasPrefix(dest, "pan115:") {
			continue
		}
		out = append(out, j)
	}
	return out
}

type bindingRow struct {
	Provider      string
	Status        string
	AccountLabel  *string
	LastErrorKind *string
}

func (b *Bot) allBindings(ctx context.Context, userID int64) []bindingRow {
	rows, err := b.Pool.Query(ctx,
		`SELECT coalesce(provider, ''), coalesce(status, ''), account_label, last_error_kind
		   FROM user_storage_bindings WHERE user_id = $1 ORDER BY id`, userID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []bindingRow
	for rows.Next() {
		var r bindingRow
		if err := rows.Scan(&r.Provider, &r.Status, &r.AccountLabel,
			&r.LastErrorKind); err == nil {
			out = append(out, r)
		}
	}
	return out
}

// RenderBindings 对齐 queries.render_bindings。
func (b *Bot) RenderBindings(ctx context.Context, user *BotUser) string {
	all := b.allBindings(ctx, user.ID)
	var rows []bindingRow
	for _, r := range all {
		if r.Provider == "drive" {
			rows = append(rows, r)
		}
	}
	var removedNote []string
	if len(rows) != len(all) {
		removedNote = []string{"夸克 / 115 已下线，旧绑定不再可用，请改绑 Google Drive。"}
	}
	if len(rows) == 0 {
		notes := append([]string{BindGuideShort}, removedNote...)
		return Card(Title("我的网盘绑定", nil),
			[]string{Row("🔗", "绑定状态", "你还没有绑定网盘")}, notes...)
	}
	var cardRows []string
	for _, r := range rows {
		provider, ok := providerText[r.Provider]
		if !ok {
			provider = escHTML(r.Provider)
		}
		status, ok := bindingStatusText[r.Status]
		if !ok {
			status = escHTML(r.Status)
		}
		label := ""
		if r.AccountLabel != nil {
			label = *r.AccountLabel
		}
		cardRows = append(cardRows, Row("🔗", escHTML(label),
			fmt.Sprintf("%s｜状态：%s", provider, status)))
		if r.Status != "active" && r.LastErrorKind != nil && *r.LastErrorKind != "" {
			if msg, ok := BindingErrorMessages[*r.LastErrorKind]; ok {
				cardRows = append(cardRows, Row("⚠️", "失效原因", escHTML(msg)))
			}
		}
	}
	notes := append([]string{"绑定失效时请在网页端「我的网盘」里重新绑定。"}, removedNote...)
	return Card(Title("我的网盘绑定", nil), cardRows, notes...)
}

// RenderTransfers 对齐 queries.render_transfers。
func (b *Bot) RenderTransfers(ctx context.Context, user *BotUser) string {
	jobs := b.userJobs(ctx, user.ID, nil)
	if len(jobs) == 0 {
		return Card(Title("转存进度", nil),
			[]string{Row("📦", "转存任务", "还没有转存任务")})
	}
	var cardRows []string
	for _, j := range jobs {
		cardRows = append(cardRows,
			Row("📦", "转存任务", jobLine(j, b.itemName(ctx, j.ItemID))))
	}
	return Card(Title("转存进度", nil), cardRows)
}

// RenderWants 对齐 queries.render_wants。
func (b *Bot) RenderWants(ctx context.Context, user *BotUser) string {
	trigger := "store_want"
	jobs := b.userJobs(ctx, user.ID, &trigger)
	if len(jobs) == 0 {
		return Card(Title("我的想看", nil),
			[]string{Row("⭐", "想看条目", "还没有想看的条目")})
	}
	var cardRows []string
	for _, j := range jobs {
		cardRows = append(cardRows,
			Row("⭐", "想看条目", jobLine(j, b.itemName(ctx, j.ItemID))))
	}
	return Card(Title("我的想看", nil), cardRows)
}

func (b *Bot) findItemsByTitle(ctx context.Context, title string) []*Item {
	rows, err := b.Pool.Query(ctx,
		`SELECT `+itemCols+` FROM emby_items
		  WHERE name ILIKE $1 AND deleted_at IS NULL AND merged_into_id IS NULL
		  ORDER BY id LIMIT $2`, "%"+title+"%", queriesSearchLimit)
	if err != nil {
		return nil
	}
	items, _ := scanItems(rows)
	return items
}

func (b *Bot) latestJob(ctx context.Context, userID, itemID int64) *transferJob {
	j := &transferJob{}
	err := b.Pool.QueryRow(ctx,
		`SELECT id, item_id, coalesce(status, ''), error_kind, dest_drive_id, created_at
		   FROM emby_transfer_jobs
		  WHERE item_id = $1 AND owner_scope = 'user' AND owner_ref = $2
		  ORDER BY id DESC LIMIT 1`,
		itemID, strconv.FormatInt(userID, 10)).Scan(
		&j.ID, &j.ItemID, &j.Status, &j.ErrorKind, &j.DestDriveID, &j.CreatedAt)
	if err != nil {
		return nil
	}
	return j
}

// parseMountPath 对齐 mounts.parse_mount_path。
func parseMountPath(path string) (int64, string, bool) {
	if !strings.HasPrefix(path, "mount://") {
		return 0, "", false
	}
	rest := path[len("mount://"):]
	idPart, rel, _ := strings.Cut(rest, "/")
	if !isAllDigits(idPart) {
		return 0, "", false
	}
	id, err := strconv.ParseInt(idPart, 10, 64)
	if err != nil {
		return 0, "", false
	}
	if rel != "" {
		return id, "/" + rel, true
	}
	return id, "/", true
}

// ItemProvider 对齐 transfer_variant._item_provider。
func (b *Bot) ItemProvider(ctx context.Context, item *Item) *string {
	fp := ""
	if item.FilePath != nil {
		fp = strings.TrimSpace(*item.FilePath)
	}
	if strings.HasPrefix(fp, "115:/") {
		p := "pan115"
		return &p
	}
	if strings.HasPrefix(fp, "mount://") {
		mountID, _, ok := parseMountPath(fp)
		if !ok {
			return nil
		}
		var mountType *string
		err := b.Pool.QueryRow(ctx,
			`SELECT mount_type FROM storage_mounts WHERE id = $1`,
			mountID).Scan(&mountType)
		if err != nil || mountType == nil {
			return nil
		}
		switch *mountType {
		case "115":
			p := "pan115"
			return &p
		case "drive":
			p := "drive"
			return &p
		}
		return nil
	}
	return nil
}

type readyVariant struct {
	ShareRevokedAt *time.Time
}

// NewestReadyVariant 对齐 transfer_variant._newest_ready。
func (b *Bot) NewestReadyVariant(ctx context.Context, itemID int64, scope, ref string) *readyVariant {
	if scope == "user" {
		rows, err := b.Pool.Query(ctx,
			`SELECT share_revoked_at, variant_drive_id FROM emby_transfer_variants
			  WHERE item_id = $1 AND owner_scope = 'user' AND owner_ref = $2
			    AND status = 'ready'
			  ORDER BY id DESC LIMIT 20`, itemID, ref)
		if err != nil {
			return nil
		}
		defer rows.Close()
		for rows.Next() {
			v := &readyVariant{}
			var driveID *string
			if err := rows.Scan(&v.ShareRevokedAt, &driveID); err != nil {
				continue
			}
			d := ""
			if driveID != nil {
				d = *driveID
			}
			if strings.HasPrefix(d, "quark:") || strings.HasPrefix(d, "pan115:") {
				continue
			}
			return v
		}
		return nil
	}
	v := &readyVariant{}
	err := b.Pool.QueryRow(ctx,
		`SELECT share_revoked_at FROM emby_transfer_variants
		  WHERE item_id = $1 AND owner_scope = $2 AND owner_ref = $3
		    AND status = 'ready'
		  ORDER BY id DESC LIMIT 1`, itemID, scope, ref).Scan(&v.ShareRevokedAt)
	if err != nil {
		return nil
	}
	return v
}

func whyplayCard(name string, rows []string, notes ...string) string {
	heading := "为什么播不了"
	if name != "" {
		heading += "｜《" + name + "》"
	}
	return Card(Title(heading, nil), rows, notes...)
}

// DiagnoseWhyplay 对齐 queries.diagnose_whyplay。
func (b *Bot) DiagnoseWhyplay(ctx context.Context, user *BotUser, title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return whyplayCard("", []string{
			Row("❓", "使用方法", "<code>/whyplay 片名</code>"),
			Row("💡", "使用示例", "<code>/whyplay 嫁金钗</code>"),
		})
	}
	items := b.findItemsByTitle(ctx, title)
	if len(items) == 0 {
		return whyplayCard("", []string{
			Row("🔍", "查找结果",
				fmt.Sprintf("没找到叫「%s」的片子，请检查片名再试", escHTML(title))),
		})
	}
	if len(items) > 1 {
		rows := []string{Row("🔍", "查找结果", "片名太宽泛，找到了多个结果，请发送更完整的片名")}
		for _, it := range items[:min(5, len(items))] {
			rows = append(rows, Row("🎬", "候选影片",
				fmt.Sprintf("《%s》", escHTML(it.Name))))
		}
		return whyplayCard("", rows)
	}
	item := items[0]
	name := escHTML(item.Name)
	path := ""
	if item.FilePath != nil {
		path = strings.TrimSpace(*item.FilePath)
	}
	if strings.HasPrefix(path, "byos://") {
		return whyplayCard(name, []string{
			Row("💾", "所在位置", "这部片已在你自己的盘里，直接点播即可"),
		})
	}
	provider := b.ItemProvider(ctx, item)
	if provider == nil {
		return whyplayCard(name, []string{
			Row("❓", "影片来源", "这部片的来源暂无法识别，请在网页端重试一次，仍播不了请联系客服"),
		})
	}
	providerTextVal, ok := providerText[*provider]
	if !ok {
		providerTextVal = escHTML(*provider)
	}
	bindings := b.allBindings(ctx, user.ID)
	if *provider == "pan115" {
		var driveOnly []bindingRow
		for _, br := range bindings {
			if br.Provider == "drive" {
				driveOnly = append(driveOnly, br)
			}
		}
		bindings = driveOnly
	}
	var matching, activeMatching []bindingRow
	for _, br := range bindings {
		if br.Provider == *provider {
			matching = append(matching, br)
			if br.Status == "active" {
				activeMatching = append(activeMatching, br)
			}
		}
	}
	driveActive := false
	for _, br := range bindings {
		if br.Provider == "drive" && br.Status == "active" {
			driveActive = true
		}
	}
	if len(activeMatching) == 0 && !(*provider == "pan115" && driveActive) {
		if *provider == "pan115" {
			return whyplayCard(name, []string{
				Row("🔗", "网盘绑定", "115 已下线，这部片需要先绑定 Google Drive 才能点播"),
			}, BindGuideShort)
		}
		if len(bindings) == 0 {
			return whyplayCard(name, []string{
				Row("🔗", "网盘绑定", "你还没有绑定网盘，点播需要先绑定自己的账号"),
			}, BindGuideShort)
		}
		if len(matching) > 0 {
			row := matching[0]
			rows := []string{Row("🔗", "网盘绑定",
				fmt.Sprintf("你绑的%s已失效，点播前请先重新绑定", providerTextVal))}
			kind := ""
			if row.LastErrorKind != nil {
				kind = *row.LastErrorKind
			}
			if msg, ok := BindingErrorMessages[kind]; ok {
				rows = append(rows, Row("⚠️", "失效原因", escHTML(msg)))
			}
			return whyplayCard(name, rows, BindGuideShort)
		}
		return whyplayCard(name, []string{
			Row("🔗", "网盘绑定", "你绑的网盘（夸克 / 115）已下线，请改绑 Google Drive 后再点播"),
		}, BindGuideShort)
	}
	variant := b.NewestReadyVariant(ctx, item.ID, "user", strconv.FormatInt(user.ID, 10))
	if variant != nil {
		if variant.ShareRevokedAt != nil {
			return whyplayCard(name, []string{
				Row("📦", "副本状态", "副本已就绪，但分享权限曾被收回，重新点播时会自动恢复"),
				Row("▶️", "操作步骤", "如果仍播不了，把这部片从播放器的“继续观看”里移除，再从详情页重新点播放"),
			})
		}
		return whyplayCard(name, []string{
			Row("📦", "副本状态", "副本已就绪，服务端这边没问题"),
			Row("▶️", "操作步骤", "如果播放器里仍播不了，多半是它用了旧链接：把这部片从“继续观看”里移除（或退出重进），再从详情页重新点播放，拿到新链接即可"),
		})
	}
	job := b.latestJob(ctx, user.ID, item.ID)
	if job != nil {
		switch job.Status {
		case "pending", "running":
			return whyplayCard(name, []string{
				Row("📦", "转存状态", "正在转存到你的盘里，转完才可点播"),
				Row("🕒", "任务开始", fmt.Sprintf("%s，请稍后再从详情页点播放", fmtJobTime(job.CreatedAt))),
			})
		case "failed":
			kind := ""
			if job.ErrorKind != nil {
				kind = *job.ErrorKind
			}
			reason, ok := jobErrorText[kind]
			if !ok {
				if kind != "" {
					reason = "原因码：" + escHTML(kind)
				} else {
					reason = "未知原因"
				}
			}
			return whyplayCard(name, []string{
				Row("📦", "转存状态", fmt.Sprintf("上一次转存失败（%s）", reason)),
				Row("▶️", "操作步骤", "重新点播一次可再试，仍失败请联系客服"),
			})
		case "done":
			return whyplayCard(name, []string{
				Row("📦", "转存状态", "转存任务已完成，但副本行暂未就绪"),
				Row("▶️", "操作步骤", "重新点播一次，仍播不了请联系客服"),
			})
		}
	}
	return whyplayCard(name, []string{
		Row("📦", "转存状态", "这部片还没有转存到你的盘里"),
		Row("▶️", "操作步骤", "去详情页点一次播放，系统会先转存再播，转完才可点"),
	})
}

// ---- 观影时长榜 ----

// LeaderboardWindow 对齐 portal.leaderboard_window：回
// (上海帧起点, UTC 帧起点)。
func LeaderboardWindow(period string, now time.Time) (time.Time, time.Time) {
	sh := now.In(shanghaiLoc())
	day := time.Date(sh.Year(), sh.Month(), sh.Day(), 0, 0, 0, 0, shanghaiLoc())
	if period == "week" {
		// Python weekday(): Mon=0..Sun=6。
		wd := (int(sh.Weekday()) + 6) % 7
		day = day.AddDate(0, 0, -wd)
	}
	return day, day.UTC()
}

// PlaybackSeconds 对齐 panel_stats.playback_seconds。
func PlaybackSeconds(positionTicks, itemDurationTicks *int64) int64 {
	var pos int64
	if positionTicks != nil {
		pos = *positionTicks
	}
	if pos <= 0 {
		return 0
	}
	var runtime int64
	if itemDurationTicks != nil && *itemDurationTicks > 0 {
		runtime = *itemDurationTicks
	}
	if runtime > 0 {
		if pos > runtime {
			pos = runtime
		}
		return pos / 10_000_000
	}
	return pos / 10_000_000
}

// RankRow 是 watch_duration_rank 的一行。
type RankRow struct {
	UserID   int64
	Username string
	Seconds  int64
}

// WatchDurationRank 对齐 queries.watch_duration_rank。
func (b *Bot) WatchDurationRank(ctx context.Context, period string, limit int, now time.Time) []RankRow {
	_, startUTC := LeaderboardWindow(period, now)
	rows, err := b.Pool.Query(ctx,
		`SELECT ps.user_id, ps.position_ticks, mi.duration_ticks
		   FROM emby_playback_sessions ps
		   JOIN emby_items mi ON mi.id = ps.item_id
		  WHERE ps.start_time >= $1 AND ps.user_id IS NOT NULL
		    AND mi.deleted_at IS NULL`, startUTC)
	if err != nil {
		return nil
	}
	totals := map[int64]int64{}
	for rows.Next() {
		var uid int64
		var pos, dur *int64
		if err := rows.Scan(&uid, &pos, &dur); err != nil {
			continue
		}
		if secs := PlaybackSeconds(pos, dur); secs > 0 {
			totals[uid] += secs
		}
	}
	rows.Close()
	if len(totals) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(totals))
	for id := range totals {
		ids = append(ids, id)
	}
	urows, err := b.Pool.Query(ctx,
		`SELECT id, coalesce(username, ''), show_on_leaderboard
		   FROM web_users WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil
	}
	defer urows.Close()
	names := map[int64]string{}
	for urows.Next() {
		var id int64
		var uname string
		var shown *bool
		if err := urows.Scan(&id, &uname, &shown); err != nil {
			continue
		}
		if shown == nil || *shown {
			names[id] = uname
		}
	}
	var ranked []RankRow
	for uid, secs := range totals {
		if name, ok := names[uid]; ok {
			ranked = append(ranked, RankRow{UserID: uid, Username: name, Seconds: secs})
		}
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].Seconds != ranked[j].Seconds {
			return ranked[i].Seconds > ranked[j].Seconds
		}
		return ranked[i].UserID < ranked[j].UserID
	})
	if limit == 0 {
		limit = 10
	}
	if limit < 1 {
		limit = 1
	}
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	return ranked
}
