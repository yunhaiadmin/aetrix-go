package biz

// S5b · F10 外部服务/节点中的服与线路面：
//   - api/realms.py + backend/realms.py + backend/line_quota.py
//     （服 CRUD / 线路 CRUD / 流量周期 / 订阅清单 / 同步节点）；
//   - api/emby_servers.py + backend/servers.py 的连接面
//     （EA/外部 Emby 连接、显示名、挂载健康）；
//   - api/admin_license.py + backend/license_client.py。
// /api/admin/servers 外部服务注册表 15 条已在 S3 迁毕
// （seeksvc），不重做。

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/seeksvc"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// ---- 服全行 ----

type realmFullRow struct {
	ID            int64
	Name          string
	Slug          string
	URL           string
	Description   string
	AllowDownload *bool
	IsActive      bool
	SortOrder     int64
	CreatedAt     *time.Time
}

const realmFullCols = `id, name, slug, url, description, allow_download, is_active, sort_order, created_at`

func scanRealmFull(row interface{ Scan(dest ...any) error }) (*realmFullRow, error) {
	r := &realmFullRow{}
	var name, slug, u, desc *string
	var sortOrder *int64
	var active *bool
	err := row.Scan(&r.ID, &name, &slug, &u, &desc, &r.AllowDownload,
		&active, &sortOrder, &r.CreatedAt)
	if err != nil {
		return nil, err
	}
	r.Name = strPtrVal(name)
	r.Slug = strPtrVal(slug)
	r.URL = strPtrVal(u)
	r.Description = strPtrVal(desc)
	r.IsActive = active != nil && *active
	if sortOrder != nil {
		r.SortOrder = *sortOrder
	}
	return r, nil
}

func (s *Server) realmFullByID(ctx context.Context, q webauth.Querier, id int64) (*realmFullRow, error) {
	if q == nil {
		q = s.pool
	}
	r, err := scanRealmFull(q.QueryRow(ctx,
		`SELECT `+realmFullCols+` FROM server_realms WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return r, err
}

func (s *Server) listRealmsFull(ctx context.Context, q webauth.Querier) ([]*realmFullRow, error) {
	if q == nil {
		q = s.pool
	}
	rows, err := q.Query(ctx,
		`SELECT `+realmFullCols+` FROM server_realms ORDER BY sort_order, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*realmFullRow
	for rows.Next() {
		r, err := scanRealmFull(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// setActiveRealm 对齐 realms.set_active_realm（自带提交语义：
// pgx 里随调用方 Querier；端点层用 pool 直写）。
func (s *Server) setActiveRealm(ctx context.Context, q webauth.Querier, realmID int64) error {
	r, err := s.realmFullByID(ctx, q, realmID)
	if err != nil {
		return err
	}
	if r == nil {
		return errors.New("服不存在")
	}
	// set_active_realm 的新行带 description（store.write_values
	// 口径），走 WriteValuesDesc 对齐。
	_, err = s.cfg.WriteValuesDesc(ctx, q, map[string]string{
		"active_realm_id": strconv.FormatInt(realmID, 10),
	}, map[string]string{
		"active_realm_id": "面板当前操作的服（多服运营）",
	})
	return err
}

// realmConfigKey 对齐 realms.realm_key。
var realmConfigBases = map[string]bool{
	"emby_active_mode": true, "emby_managed_url": true,
	"emby_managed_enabled": true, "emby_managed_reachable": true,
	"emby_external_url": true, "emby_external_enabled": true,
	"emby_external_reachable": true, "emby_external_api_key": true,
	"subscription_purchase_enabled":        true,
	"subscription_points_purchase_enabled": true,
	"subscription_line_name":               true, "emby_managed_mounts_health": true,
}

func (s *Server) realmKey(ctx context.Context, q webauth.Querier, base string, realmID *int64) string {
	if !realmConfigBases[base] || realmID == nil {
		return base
	}
	legacy, _ := s.legacyRealmID(ctx, q)
	if legacy != 0 && *realmID == legacy {
		return base
	}
	return fmt.Sprintf("%s__r%d", base, *realmID)
}

// realmConfigGet 对齐 realms.realm_config（store 热读）。
func (s *Server) realmConfigGet(ctx context.Context, q webauth.Querier, base string, realmID *int64, def string) string {
	key := s.realmKey(ctx, q, base, realmID)
	if q == nil || isPoolQuerier(q, s.pool) {
		return s.cfg.GetString(ctx, key, def)
	}
	v, err := s.configValueDirect(ctx, q, key)
	if err != nil || v == nil {
		return def
	}
	return *v
}

func isPoolQuerier(q webauth.Querier, pool webauth.Querier) bool {
	return fmt.Sprintf("%p", q) == fmt.Sprintf("%p", pool)
}

// realmConfigSet 对齐 realms.set_realm_config（write_values）。
func (s *Server) realmConfigSet(ctx context.Context, q webauth.Querier, base, value string, realmID *int64, description string) error {
	key := s.realmKey(ctx, q, base, realmID)
	descs := map[string]string{}
	if description != "" {
		descs[key] = description
	}
	_, err := s.cfg.WriteValuesDesc(ctx, q,
		map[string]string{key: value}, descs)
	return err
}

// serversConfigValue 对齐 servers.config_value（strip 后返回）。
func (s *Server) serversConfigValue(ctx context.Context, q webauth.Querier, key, def string, realmID *int64) string {
	if s.cfg == nil {
		return strings.TrimSpace(def)
	}
	if realmConfigBases[key] {
		return s.realmConfigGet(ctx, q, key, realmID, def)
	}
	if q == nil || isPoolQuerier(q, s.pool) {
		return strings.TrimSpace(s.cfg.GetString(ctx, key, def))
	}
	v, err := s.configValueDirect(ctx, q, key)
	if err != nil || v == nil {
		return strings.TrimSpace(def)
	}
	return strings.TrimSpace(*v)
}

// serversSetConfig 对齐 servers.set_config。
func (s *Server) serversSetConfig(ctx context.Context, q webauth.Querier, key, value, description string, realmID *int64) error {
	if realmConfigBases[key] {
		return s.realmConfigSet(ctx, q, key, value, realmID, description)
	}
	descs := map[string]string{}
	if description != "" {
		descs[key] = description
	}
	_, err := s.cfg.WriteValuesDesc(ctx, q, map[string]string{key: value}, descs)
	return err
}

// serverDisplayName 对齐 servers.server_display_name。
func (s *Server) serverDisplayName(ctx context.Context) string {
	v := s.serversConfigValue(ctx, nil, "emby_server_name", "", nil)
	if v != "" {
		return v
	}
	if env := strings.TrimSpace(os.Getenv("EMBY_SERVER_NAME")); env != "" {
		return env
	}
	return "Aetrix Media Server"
}

// realmPublicURLFull 对齐 realms.realm_public_url（realm 行版）。
func (s *Server) realmPublicURLFull(ctx context.Context, q webauth.Querier, realm *realmFullRow) string {
	if strings.TrimSpace(realm.URL) != "" {
		return strings.TrimRight(strings.TrimSpace(realm.URL), "/")
	}
	mode := s.realmConfigGet(ctx, q, "emby_active_mode", &realm.ID, "")
	if mode == "" {
		mode = "managed_ea"
	}
	var u string
	if mode == "external" {
		u = s.realmConfigGet(ctx, q, "emby_external_url", &realm.ID, "")
	} else {
		u = s.realmConfigGet(ctx, q, "emby_managed_url", &realm.ID, "")
	}
	if strings.TrimSpace(u) != "" {
		return strings.TrimRight(strings.TrimSpace(u), "/")
	}
	legacy, _ := s.legacyRealmID(ctx, q)
	if legacy != 0 && realm.ID == legacy {
		return strings.TrimRight(strings.TrimSpace(os.Getenv("EMBY_PUBLIC_URL")), "/")
	}
	return ""
}

// ---- 线路 ----

type realmLineRow struct {
	ID               int64
	RealmID          int64
	Name             string
	URL              string
	Category         string
	QuotaBytes       int64
	UsageOffsetBytes int64
	PeriodStartedAt  *time.Time
	SortOrder        int64
	IsActive         bool
}

const realmLineCols = `id, realm_id, name, url, category, quota_bytes, usage_offset_bytes, period_started_at, sort_order, is_active`

func scanRealmLine(row interface{ Scan(dest ...any) error }) (*realmLineRow, error) {
	l := &realmLineRow{}
	var name, u, cat *string
	var quota, offset, sortOrder *int64
	var active *bool
	err := row.Scan(&l.ID, &l.RealmID, &name, &u, &cat, &quota, &offset,
		&l.PeriodStartedAt, &sortOrder, &active)
	if err != nil {
		return nil, err
	}
	l.Name = strPtrVal(name)
	l.URL = strPtrVal(u)
	l.Category = strPtrVal(cat)
	if quota != nil {
		l.QuotaBytes = *quota
	}
	if offset != nil {
		l.UsageOffsetBytes = *offset
	}
	if sortOrder != nil {
		l.SortOrder = *sortOrder
	}
	l.IsActive = active != nil && *active
	return l, nil
}

func (s *Server) listRealmLines(ctx context.Context, q webauth.Querier, realmID int64, includeInactive bool) ([]*realmLineRow, error) {
	if q == nil {
		q = s.pool
	}
	sql := `SELECT ` + realmLineCols + ` FROM server_realm_lines WHERE realm_id = $1`
	if !includeInactive {
		sql += ` AND is_active IS TRUE`
	}
	sql += ` ORDER BY sort_order, id`
	rows, err := q.Query(ctx, sql, realmID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*realmLineRow
	for rows.Next() {
		l, err := scanRealmLine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Server) lineByID(ctx context.Context, q webauth.Querier, lineID int64) (*realmLineRow, error) {
	if q == nil {
		q = s.pool
	}
	l, err := scanRealmLine(q.QueryRow(ctx,
		`SELECT `+realmLineCols+` FROM server_realm_lines WHERE id = $1`, lineID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return l, err
}

// lineUsageTotal 对齐 line_quota 的日账总和（读侧直查版）。
func (s *Server) lineUsageTotal(ctx context.Context, q webauth.Querier, lineID int64) (int64, error) {
	if q == nil {
		q = s.pool
	}
	var total int64
	err := q.QueryRow(ctx,
		`SELECT COALESCE(SUM(relay_bytes + local_bytes), 0)
		 FROM line_traffic_usage_daily WHERE line_id = $1`, lineID).Scan(&total)
	return total, err
}

func (s *Server) lineQuotaView(ctx context.Context, q webauth.Querier, line *realmLineRow) (*PyObj, error) {
	quota := line.QuotaBytes
	if quota < 0 {
		quota = 0
	}
	total, err := s.lineUsageTotal(ctx, q, line.ID)
	if err != nil {
		return nil, err
	}
	used := total - line.UsageOffsetBytes
	if used < 0 {
		used = 0
	}
	out := newPyObj()
	out.Set("quota_bytes", quota)
	out.Set("used_bytes", used)
	if quota > 0 {
		rem := quota - used
		if rem < 0 {
			rem = 0
		}
		out.Set("remaining_bytes", rem)
	} else {
		out.Set("remaining_bytes", nil)
	}
	out.Set("exhausted", quota > 0 && used >= quota)
	out.Set("period_started_at", isoOrNull(line.PeriodStartedAt))
	return out, nil
}

func hostKeyOfURLBiz(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return ""
	}
	port := u.Port()
	if port != "" {
		p, _ := strconv.Atoi(port)
		scheme := strings.ToLower(u.Scheme)
		if !((scheme == "https" && p == 443) || (scheme == "http" && p == 80)) {
			return host + ":" + port
		}
	}
	return host
}

func (s *Server) lineViewBiz(ctx context.Context, q webauth.Querier, line *realmLineRow, isPrimary bool) (*PyObj, error) {
	category := strings.TrimSpace(line.Category)
	if category == "" {
		category = "国际线路"
	}
	traffic, err := s.lineQuotaView(ctx, q, line)
	if err != nil {
		return nil, err
	}
	out := newPyObj()
	out.Set("id", line.ID)
	out.Set("realm_id", line.RealmID)
	out.Set("category", category)
	out.Set("name", line.Name)
	out.Set("url", line.URL)
	out.Set("host", hostKeyOfURLBiz(line.URL))
	out.Set("is_primary", isPrimary)
	out.Set("is_active", line.IsActive)
	out.Set("sort_order", line.SortOrder)
	out.Set("traffic", traffic)
	return out, nil
}

func isPlaceholderURLBiz(raw string) bool {
	value := strings.TrimSpace(raw)
	if value == "" {
		return false
	}
	host := ""
	if u, err := url.Parse(value); err == nil {
		host = u.Hostname()
	}
	if host == "" {
		host = strings.Split(strings.Split(value, "/")[0], ":")[0]
	}
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return false
	}
	for _, suffix := range []string{"example.com", "example.org", "example.net"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

const errPlaceholderURL = "该地址是模板占位地址（example.com / example.org / example.net 等 RFC 2606 占位域名），不是真实地址；请填本站真实对外地址"

// ensureRealmLines 对齐 realms.ensure_realm_lines（有写副作用：
// 独立提交——pgx 里走 pool 直写，与 Python 的 commit 同效）。
func (s *Server) ensureRealmLines(ctx context.Context, realm *realmFullRow) ([]*realmLineRow, error) {
	lines, err := s.listRealmLines(ctx, nil, realm.ID, true)
	if err != nil {
		return nil, err
	}
	if len(lines) > 0 {
		return lines, nil
	}
	publicURL := s.realmPublicURLFull(ctx, nil, realm)
	if publicURL == "" {
		return lines, nil
	}
	if isPlaceholderURLBiz(publicURL) {
		s.log.Error("占位配置：服的对外地址是模板占位地址，拒绝生成播放线路",
			"realm", realm.ID, "url", publicURL)
		return lines, nil
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO server_realm_lines (realm_id, name, url, sort_order, category, is_active, created_at, updated_at)
		 VALUES ($1, '主线路', $2, 0, '国际线路', true, $3, $3)`,
		realm.ID, publicURL, webauth.NowWall())
	if err != nil {
		return nil, err
	}
	return s.listRealmLines(ctx, nil, realm.ID, true)
}

func (s *Server) serializeLinesBiz(ctx context.Context, realm *realmFullRow) ([]any, error) {
	lines, err := s.ensureRealmLines(ctx, realm)
	if err != nil {
		return nil, err
	}
	active, err := s.listRealmLines(ctx, nil, realm.ID, false)
	if err != nil {
		return nil, err
	}
	var primaryID *int64
	if len(active) > 0 {
		primaryID = &active[0].ID
	}
	out := []any{}
	for _, line := range lines {
		view, err := s.lineViewBiz(ctx, nil, line,
			primaryID != nil && line.ID == *primaryID)
		if err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	return out, nil
}

// serializeRealmBiz 对齐 realms.serialize（with_stats=True）。
func (s *Server) serializeRealmBiz(ctx context.Context, realm *realmFullRow, statsData *PyObj) (*PyObj, error) {
	legacy, err := s.legacyRealmID(ctx, nil)
	if err != nil {
		return nil, err
	}
	lines, err := s.serializeLinesBiz(ctx, realm)
	if err != nil {
		return nil, err
	}
	out := newPyObj()
	out.Set("id", realm.ID)
	out.Set("name", realm.Name)
	out.Set("slug", realm.Slug)
	out.Set("url", realm.URL)
	out.Set("description", realm.Description)
	if realm.AllowDownload != nil {
		out.Set("allow_download", *realm.AllowDownload)
	} else {
		out.Set("allow_download", nil)
	}
	out.Set("lines", lines)
	out.Set("is_active", realm.IsActive)
	out.Set("sort_order", realm.SortOrder)
	out.Set("is_default", legacy != 0 && realm.ID == legacy)
	out.Set("public_url", s.realmPublicURLFull(ctx, nil, realm))
	nodes := []any{}
	rows, err := s.pool.Query(ctx,
		`SELECT id, name, url, node_key, is_enabled, is_active,
			last_check_ok, last_checked_at, last_check_message
		 FROM remote_servers WHERE realm_id = $1 AND kind = 'ea' ORDER BY id`,
		realm.ID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var name, u, nodeKey, msg *string
		var enabled, active *bool
		var checkOK *bool
		var checkedAt *time.Time
		if err := rows.Scan(&id, &name, &u, &nodeKey, &enabled, &active,
			&checkOK, &checkedAt, &msg); err != nil {
			rows.Close()
			return nil, err
		}
		n := newPyObj()
		n.Set("id", id)
		n.Set("name", strPtrVal(name))
		n.Set("url", strPtrVal(u))
		n.Set("node_key", strPtrVal(nodeKey))
		n.Set("is_enabled", enabled != nil && *enabled)
		n.Set("is_active", active != nil && *active)
		n.Set("online", checkOK != nil && *checkOK)
		n.Set("last_checked_at", isoOrNull(checkedAt))
		n.Set("last_check_message", strPtrVal(msg))
		nodes = append(nodes, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out.Set("nodes", nodes)
	out.Set("created_at", isoOrNull(realm.CreatedAt))
	stats := statsData
	if stats == nil {
		stats, err = s.realmStats(ctx, nil, realm.ID)
		if err != nil {
			return nil, err
		}
	}
	out.Set("stats", stats)
	return out, nil
}

// realmsSummary 对齐 api/realms._summary。
func (s *Server) realmsSummary(ctx context.Context, rows []*realmFullRow, allStats map[int64]*PyObj) (*PyObj, error) {
	if rows == nil {
		var err error
		rows, err = s.listRealmsFull(ctx, nil)
		if err != nil {
			return nil, err
		}
	}
	if allStats == nil {
		allStats = map[int64]*PyObj{}
		for _, r := range rows {
			st, err := s.realmStats(ctx, nil, r.ID)
			if err != nil {
				return nil, err
			}
			allStats[r.ID] = st
		}
	}
	sum := func(key string) int64 {
		var total int64
		for _, st := range allStats {
			if v, has := st.Get(key); has {
				if n, isInt := v.(int64); isInt {
					total += n
				}
			}
		}
		return total
	}
	enabled := 0
	for _, r := range rows {
		if r.IsActive {
			enabled++
		}
	}
	out := newPyObj()
	out.Set("total_realms", int64(len(rows)))
	out.Set("enabled_realms", int64(enabled))
	out.Set("libraries", sum("libraries"))
	out.Set("items", sum("items"))
	out.Set("plans", sum("plans"))
	out.Set("active_subscriptions", sum("active_subscriptions"))
	out.Set("subscribers", sum("subscribers"))
	out.Set("nodes", sum("nodes"))
	out.Set("nodes_online", sum("nodes_online"))
	out.Set("pending_requests", sum("pending_requests"))
	return out, nil
}

// ---- 服写服务（realms.py 写段） ----

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

const errSlugInvalid = "标识只能用小写字母、数字、下划线或短横线，且以字母或数字开头（≤40 字符）"

func validateSlugBiz(raw string) (string, error) {
	slug := strings.ToLower(strings.TrimSpace(raw))
	if !slugRe.MatchString(slug) {
		return "", errors.New(errSlugInvalid)
	}
	return slug, nil
}

var nonSlugRunRe = regexp.MustCompile(`[^a-z0-9]+`)

func (s *Server) autoSlug(ctx context.Context, name string) (string, error) {
	asciiSlug := strings.Trim(nonSlugRunRe.ReplaceAllString(
		strings.ToLower(strings.TrimSpace(name)), "-"), "-")
	base := asciiSlug
	if !slugRe.MatchString(base) {
		base = "realm"
	}
	candidate := base
	for i := 2; ; i++ {
		var exists bool
		err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM server_realms WHERE slug = $1)`,
			candidate).Scan(&exists)
		if err != nil {
			return "", err
		}
		if !exists {
			return candidate, nil
		}
		candidate = fmt.Sprintf("%s-%d", base, i)
	}
}

func rejectPlaceholder(raw string) error {
	if isPlaceholderURLBiz(raw) {
		return errors.New(errPlaceholderURL)
	}
	return nil
}

// createRealm 对齐 realms.create_realm。
func (s *Server) createRealm(ctx context.Context, name, slug, rawURL, description string, isActive bool, allowDownload *bool) (*realmFullRow, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("请填写服的名称")
	}
	var nameTaken bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM server_realms WHERE name = $1)`, name).Scan(&nameTaken); err != nil {
		return nil, err
	}
	if nameTaken {
		return nil, fmt.Errorf("已存在同名的服：%s", name)
	}
	if strings.TrimSpace(rawURL) != "" {
		if err := rejectPlaceholder(strings.TrimSpace(rawURL)); err != nil {
			return nil, err
		}
	}
	slugIn := slug
	if strings.TrimSpace(slugIn) == "" {
		auto, err := s.autoSlug(ctx, name)
		if err != nil {
			return nil, err
		}
		slugIn = auto
	}
	slugOK, err := validateSlugBiz(slugIn)
	if err != nil {
		return nil, err
	}
	slug = slugOK
	var slugTaken bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM server_realms WHERE slug = $1)`, slug).Scan(&slugTaken); err != nil {
		return nil, err
	}
	if slugTaken {
		return nil, fmt.Errorf("标识 %s 已被占用", slug)
	}
	var count int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM server_realms`).Scan(&count); err != nil {
		return nil, err
	}
	now := webauth.NowWall()
	var id int64
	err = s.pool.QueryRow(ctx,
		`INSERT INTO server_realms (name, slug, url, description, allow_download, is_active, sort_order, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8) RETURNING id`,
		name, slug, strings.TrimRight(strings.TrimSpace(rawURL), "/"),
		strings.TrimSpace(description), allowDownload, isActive,
		count+1, now).Scan(&id)
	if err != nil {
		return nil, err
	}
	realm, err := s.realmFullByID(ctx, nil, id)
	if err != nil || realm == nil {
		return realm, err
	}
	if realm.URL != "" {
		if _, err := s.createLine(ctx, realm, "主线路", realm.URL, nil, nil, true, nil); err != nil {
			return nil, err
		}
	}
	return realm, nil
}

// updateRealm 对齐 realms.update_realm。
func (s *Server) updateRealm(ctx context.Context, realm *realmFullRow, name, rawURL, description *string, isActive *bool, sortOrder *int64, allowDownload *bool, downloadPolicy *string) (*realmFullRow, error) {
	oldURL := strings.TrimRight(strings.TrimSpace(realm.URL), "/")
	sets := []string{}
	args := []any{}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
	}
	if name != nil {
		n := strings.TrimSpace(*name)
		if n == "" {
			return nil, errors.New("服的名称不能为空")
		}
		var clash bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM server_realms WHERE name = $1 AND id != $2)`,
			n, realm.ID).Scan(&clash); err != nil {
			return nil, err
		}
		if clash {
			return nil, fmt.Errorf("已存在同名的服：%s", n)
		}
		add("name", n)
	}
	newURL := oldURL
	if rawURL != nil {
		if strings.TrimSpace(*rawURL) != "" {
			if err := rejectPlaceholder(strings.TrimSpace(*rawURL)); err != nil {
				return nil, err
			}
		}
		newURL = strings.TrimRight(strings.TrimSpace(*rawURL), "/")
		add("url", newURL)
	}
	if description != nil {
		add("description", strings.TrimSpace(*description))
	}
	if sortOrder != nil {
		add("sort_order", *sortOrder)
	}
	if isActive != nil {
		add("is_active", *isActive)
	}
	if downloadPolicy != nil {
		switch strings.ToLower(strings.TrimSpace(*downloadPolicy)) {
		case "follow":
			add("allow_download", nil)
		case "allow":
			add("allow_download", true)
		case "deny":
			add("allow_download", false)
		}
	}
	if allowDownload != nil {
		add("allow_download", *allowDownload)
	}
	if len(sets) > 0 {
		// updated_at 随每次实际更新 bump（MB-18，Python onupdate
		// 口径）；无字段变更时不写库，与原行为一致。
		add("updated_at", webauth.NowWall())
		args = append(args, realm.ID)
		_, err := s.pool.Exec(ctx,
			`UPDATE server_realms SET `+strings.Join(sets, ", ")+
				fmt.Sprintf(" WHERE id = $%d", len(args)), args...)
		if err != nil {
			return nil, err
		}
	}
	updated, err := s.realmFullByID(ctx, nil, realm.ID)
	if err != nil || updated == nil {
		return updated, err
	}
	if rawURL != nil && newURL != oldURL {
		if err := s.syncMainLineURL(ctx, updated, oldURL, newURL); err != nil {
			return nil, err
		}
	}
	return updated, nil
}

func (s *Server) syncMainLineURL(ctx context.Context, realm *realmFullRow, oldURL, newURL string) error {
	if oldURL == "" || newURL == "" {
		return nil
	}
	lines, err := s.listRealmLines(ctx, nil, realm.ID, true)
	if err != nil {
		return err
	}
	for _, line := range lines {
		if strings.TrimRight(strings.TrimSpace(line.URL), "/") == oldURL {
			_, err := s.pool.Exec(ctx,
				`UPDATE server_realm_lines SET url = $1, updated_at = $3 WHERE id = $2`,
				newURL, line.ID, webauth.NowWall())
			return err
		}
	}
	return nil
}

// ---- 线路写服务 ----

func validateLineURLBiz(raw string) (string, error) {
	value := strings.TrimRight(strings.TrimSpace(raw), "/")
	if value == "" {
		return "", errors.New("请填写线路地址")
	}
	if len([]rune(value)) > 500 {
		return "", errors.New("线路地址过长（≤500 字符）")
	}
	u, err := url.Parse(value)
	if err != nil {
		return "", errors.New("线路地址不合法")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", errors.New("线路地址必须是带域名的 http(s) 完整地址")
	}
	if err := rejectPlaceholder(value); err != nil {
		return "", err
	}
	return value, nil
}

func normalizeLineCategory(raw *string) (string, error) {
	if raw == nil {
		return "国际线路", nil
	}
	text := strings.TrimSpace(*raw)
	if text == "" {
		return "国际线路", nil
	}
	if len([]rune(text)) > 80 {
		return "", errors.New("大类名过长（≤80 字符）")
	}
	return text, nil
}

func validateQuotaBytes(v int64) (int64, error) {
	if v < 0 {
		return 0, errors.New("流量配额不能为负数")
	}
	return v, nil
}

// createLine 对齐 realms.create_line。
func (s *Server) createLine(ctx context.Context, realm *realmFullRow, name, rawURL string, quotaBytes *int64, sortOrder *int64, isActive bool, category *string) (*realmLineRow, error) {
	u, err := validateLineURLBiz(rawURL)
	if err != nil {
		return nil, err
	}
	existing, err := s.listRealmLines(ctx, nil, realm.ID, true)
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		if len(existing) == 0 {
			name = "主线路"
		} else {
			name = "副线路"
		}
	}
	var order int64
	if sortOrder != nil {
		order = *sortOrder
	} else {
		maxOrder := int64(-1)
		for _, l := range existing {
			if l.SortOrder > maxOrder {
				maxOrder = l.SortOrder
			}
		}
		order = maxOrder + 1
	}
	cat, err := normalizeLineCategory(category)
	if err != nil {
		return nil, err
	}
	var quota int64
	if quotaBytes != nil {
		quota, err = validateQuotaBytes(*quotaBytes)
		if err != nil {
			return nil, err
		}
	}
	var id int64
	err = s.pool.QueryRow(ctx,
		`INSERT INTO server_realm_lines (realm_id, name, url, category, quota_bytes, sort_order, is_active, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8) RETURNING id`,
		realm.ID, name, u, cat, quota, order, isActive, webauth.NowWall()).Scan(&id)
	if err != nil {
		return nil, err
	}
	return s.lineByID(ctx, nil, id)
}

// updateLine 对齐 realms.update_line。
func (s *Server) updateLine(ctx context.Context, line *realmLineRow, name, rawURL *string, quotaBytes, sortOrder *int64, isActive *bool, realmID *int64, category *string) (*realmLineRow, error) {
	sets := []string{}
	args := []any{}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
	}
	if realmID != nil && *realmID != line.RealmID {
		add("realm_id", *realmID)
	}
	if category != nil {
		cat, err := normalizeLineCategory(category)
		if err != nil {
			return nil, err
		}
		add("category", cat)
	}
	if name != nil {
		n := strings.TrimSpace(*name)
		if n == "" {
			return nil, errors.New("线路名称不能为空")
		}
		add("name", n)
	}
	if rawURL != nil {
		u, err := validateLineURLBiz(*rawURL)
		if err != nil {
			return nil, err
		}
		add("url", u)
	}
	if quotaBytes != nil {
		q, err := validateQuotaBytes(*quotaBytes)
		if err != nil {
			return nil, err
		}
		add("quota_bytes", q)
	}
	if sortOrder != nil {
		add("sort_order", *sortOrder)
	}
	if isActive != nil {
		add("is_active", *isActive)
	}
	if len(sets) > 0 {
		// updated_at 随每次实际更新 bump（MB-18，Python onupdate
		// 口径）；无字段变更时不写库，与原行为一致。
		add("updated_at", webauth.NowWall())
		args = append(args, line.ID)
		_, err := s.pool.Exec(ctx,
			`UPDATE server_realm_lines SET `+strings.Join(sets, ", ")+
				fmt.Sprintf(" WHERE id = $%d", len(args)), args...)
		if err != nil {
			return nil, err
		}
	}
	return s.lineByID(ctx, nil, line.ID)
}

// deleteRealm 对齐 realms.delete_realm。返回 payload 对象。
func (s *Server) deleteRealm(ctx context.Context, realm *realmFullRow, moveTo *int64) (*PyObj, error) {
	legacy, err := s.legacyRealmID(ctx, nil)
	if err != nil {
		return nil, err
	}
	if legacy != 0 && realm.ID == legacy {
		return nil, errors.New("默认服不能删除（历史配置挂在它上面）；可以改名，或把数据移走后新建另一套")
	}
	if moveTo != nil && *moveTo == realm.ID {
		return nil, errors.New("不能把数据移交给被删除的服自己")
	}
	var target *realmFullRow
	if moveTo != nil {
		target, err = s.realmFullByID(ctx, nil, *moveTo)
		if err != nil {
			return nil, err
		}
		if target == nil {
			return nil, errors.New("要移交到的服不存在")
		}
	}
	stats, err := s.realmStats(ctx, nil, realm.ID)
	if err != nil {
		return nil, err
	}
	statInt := func(key string) int64 {
		v, _ := stats.Get(key)
		n, _ := v.(int64)
		return n
	}
	payload := newPyObj()
	payload.Set("libraries", statInt("libraries"))
	payload.Set("mounts", statInt("mounts"))
	payload.Set("plans", statInt("plans"))
	payload.Set("subscriptions", statInt("active_subscriptions"))
	if target == nil && (payload.Keys != nil) &&
		(statInt("libraries") != 0 || statInt("mounts") != 0 ||
			statInt("plans") != 0 || statInt("active_subscriptions") != 0) {
		return nil, fmt.Errorf(
			"这个服还有数据（媒体库 %d / 挂载 %d / 套餐 %d / 有效订阅 %d），请先清空，或指定「数据移交给另一个服」",
			statInt("libraries"), statInt("mounts"), statInt("plans"),
			statInt("active_subscriptions"))
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if target != nil {
		for _, table := range []string{
			"emby_libraries", "storage_mounts", "subscription_plans",
			"user_subscriptions", "registration_codes", "movie_requests",
			"remote_servers",
		} {
			if _, err := tx.Exec(ctx,
				`UPDATE `+table+` SET realm_id = $1 WHERE realm_id = $2`,
				target.ID, realm.ID); err != nil {
				return nil, err
			}
		}
	}
	for base := range realmConfigBases {
		key := s.realmKey(ctx, tx, base, &realm.ID)
		if key != base {
			if _, err := tx.Exec(ctx,
				`DELETE FROM system_configs WHERE key = $1`, key); err != nil {
				return nil, err
			}
		}
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM server_realm_lines WHERE realm_id = $1`, realm.ID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM server_realms WHERE id = $1`, realm.ID); err != nil {
		return nil, err
	}
	// 删后若 active 指向被删服 → 切到 target 或 legacy。
	activeRaw, _ := s.configValueDirect(ctx, tx, "active_realm_id")
	if activeRaw != nil {
		if n, ok := parsePyIntBiz(strings.TrimSpace(*activeRaw)); ok && n == realm.ID {
			dest := legacy
			if target != nil {
				dest = target.ID
			}
			if dest != 0 {
				if err := s.setActiveRealm(ctx, tx, dest); err != nil {
					return nil, err
				}
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	out := newPyObj()
	out.Set("deleted", realm.ID)
	if target != nil {
		out.Set("moved_to", target.ID)
	} else {
		out.Set("moved_to", nil)
	}
	for _, k := range payload.Keys {
		v, _ := payload.Get(k)
		out.Set(k, v)
	}
	return out, nil
}

// ---- seeksvc.Obj → PyObj ----

func seekObjToPy(o *seeksvc.Obj) *PyObj {
	if o == nil {
		return newPyObj()
	}
	raw, err := o.MarshalJSON()
	if err != nil {
		return newPyObj()
	}
	v, perr := ParsePyJSON(raw)
	if perr != nil {
		return newPyObj()
	}
	if obj, ok := v.(*PyObj); ok {
		return obj
	}
	return newPyObj()
}

// ---- 服端点 ----

func (s *Server) realmsListPayload(ctx context.Context) (*PyObj, error) {
	rows, err := s.listRealmsFull(ctx, nil)
	if err != nil {
		return nil, err
	}
	allStats := map[int64]*PyObj{}
	for _, r := range rows {
		st, err := s.realmStats(ctx, nil, r.ID)
		if err != nil {
			return nil, err
		}
		allStats[r.ID] = st
	}
	activeID, err := s.activeRealmID(ctx, nil)
	if err != nil {
		return nil, err
	}
	activeName := ""
	if active, err := s.realmFullByID(ctx, nil, activeID); err == nil && active != nil {
		activeName = active.Name
	}
	realmsArr := []any{}
	for _, r := range rows {
		ser, err := s.serializeRealmBiz(ctx, r, allStats[r.ID])
		if err != nil {
			return nil, err
		}
		realmsArr = append(realmsArr, ser)
	}
	summary, err := s.realmsSummary(ctx, rows, allStats)
	if err != nil {
		return nil, err
	}
	out := newPyObj()
	out.Set("realms", realmsArr)
	out.Set("active_realm_id", activeID)
	out.Set("active_realm_name", activeName)
	out.Set("summary", summary)
	return out, nil
}

func (s *Server) hAdminRealmsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	out, err := s.realmsListPayload(r.Context())
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminRealmsOverview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	rows, err := s.listRealmsFull(ctx, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	legacy, _ := s.legacyRealmID(ctx, nil)
	allStats := map[int64]*PyObj{}
	realmsArr := []any{}
	for _, r := range rows {
		st, err := s.realmStats(ctx, nil, r.ID)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "查询失败")
			return
		}
		allStats[r.ID] = st
		item := newPyObj()
		item.Set("id", r.ID)
		item.Set("name", r.Name)
		item.Set("slug", r.Slug)
		item.Set("url", r.URL)
		item.Set("is_active", r.IsActive)
		item.Set("is_default", legacy != 0 && r.ID == legacy)
		item.Set("public_url", s.realmPublicURLFull(ctx, nil, r))
		item.Set("stats", st)
		realmsArr = append(realmsArr, item)
	}
	activeID, err := s.activeRealmID(ctx, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	summary, err := s.realmsSummary(ctx, rows, allStats)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	out := newPyObj()
	out.Set("realms", realmsArr)
	out.Set("active_realm_id", activeID)
	out.Set("summary", summary)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminRealmCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		reqStrField("name"), defStrField("slug", "", 0, 40),
		defStrField("url", "", 0, 500), defStrField("description", "", 0, 300),
		boolField("is_active", true),
		{name: "allow_download", kind: kindBool, optional: true},
	})
	if !ok2 {
		return
	}
	// name 的 min_length=1 由 pydantic 在类型校验后执行；
	// reqStrField 只管必填，空串走服务层 400。
	name, _ := fields["name"].(string)
	if name == "" {
		// pydantic min_length=1 → 422。
		validationError(w, "string_too_short", []any{"body", "name"},
			"String should have at least 1 character", "", "")
		return
	}
	ctx := r.Context()
	var allowDownload *bool
	if v := fields["allow_download"]; v != nil {
		if b, isBool := v.(bool); isBool {
			allowDownload = &b
		}
	}
	realm, err := s.createRealm(ctx, name,
		strFieldVal(fields, "slug"), strFieldVal(fields, "url"),
		strFieldVal(fields, "description"),
		boolFieldVal(fields, "is_active", true), allowDownload)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditSync(ctx, admin.ID, "create_realm", "realm", &realm.ID,
		map[string]any{"name": realm.Name, "slug": realm.Slug}, "")
	ser, err := s.serializeRealmBiz(ctx, realm, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	summary, err := s.realmsSummary(ctx, nil, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("realm", ser)
	out.Set("summary", summary)
	writeJSON(w, http.StatusOK, out)
}

func strFieldVal(fields map[string]any, key string) string {
	v, _ := fields[key].(string)
	return v
}

func boolFieldVal(fields map[string]any, key string, def bool) bool {
	if v, ok := fields[key].(bool); ok {
		return v
	}
	return def
}

func (s *Server) hAdminRealmUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	realmID, _ := strconv.ParseInt(params["realm_id"], 10, 64)
	ctx := r.Context()
	realm, err := s.realmFullByID(ctx, nil, realmID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	if realm == nil {
		writeDetail(w, http.StatusNotFound, "服不存在")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		optStrField("name", 80), optStrField("url", 500),
		optStrField("description", 300),
		{name: "is_active", kind: kindBool, optional: true},
		{name: "sort_order", kind: kindInt, optional: true},
		optStrField("download_policy", 10),
	})
	if !ok2 {
		return
	}
	var nameP, urlP, descP, policyP *string
	var activeP *bool
	var sortP *int64
	if v := fields["name"]; v != nil {
		if sv, isStr := v.(string); isStr {
			nameP = &sv
		}
	}
	if v := fields["url"]; v != nil {
		if sv, isStr := v.(string); isStr {
			urlP = &sv
		}
	}
	if v := fields["description"]; v != nil {
		if sv, isStr := v.(string); isStr {
			descP = &sv
		}
	}
	if v := fields["download_policy"]; v != nil {
		if sv, isStr := v.(string); isStr {
			policyP = &sv
		}
	}
	if v := fields["is_active"]; v != nil {
		if bv, isBool := v.(bool); isBool {
			activeP = &bv
		}
	}
	if v := fields["sort_order"]; v != nil {
		if nv, isInt := v.(int64); isInt {
			sortP = &nv
		}
	}
	updated, err := s.updateRealm(ctx, realm, nameP, urlP, descP, activeP, sortP, nil, policyP)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditSync(ctx, admin.ID, "update_realm", "realm", &updated.ID,
		map[string]any{"name": updated.Name, "is_active": updated.IsActive},
		"")
	ser, err := s.serializeRealmBiz(ctx, updated, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	summary, err := s.realmsSummary(ctx, nil, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("realm", ser)
	out.Set("summary", summary)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminRealmSubscriptions(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	realmID, _ := strconv.ParseInt(params["realm_id"], 10, 64)
	ctx := r.Context()
	q := r.URL.Query()
	statusFilter := q.Get("status")
	search := q.Get("search")
	limit, offset := pgParams(r, 50, 200)
	now := webauth.NowWall()
	weekLater := now.Add(7 * 24 * time.Hour)
	var scopeID *int64
	if realmID != 0 {
		scopeID = &realmID
	}
	where := []string{}
	args := []any{}
	if scopeID != nil {
		args = append(args, *scopeID)
		where = append(where, fmt.Sprintf("realm_id = $%d", len(args)))
	}
	keyword := strings.TrimSpace(search)
	if keyword != "" {
		like := "%" + keyword + "%"
		rows, err := s.pool.Query(ctx,
			`SELECT id FROM web_users WHERE username ILIKE $1 OR email ILIKE $1`, like)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "查询失败")
			return
		}
		ids := []int64{}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
		if len(ids) == 0 {
			ids = []int64{-1}
		}
		args = append(args, ids)
		where = append(where, fmt.Sprintf("user_id = ANY($%d)", len(args)))
	}
	statusWhere := ""
	switch statusFilter {
	case "active":
		statusWhere = "status = 'active' AND end_date > $NOW"
	case "expiring":
		statusWhere = "status = 'active' AND end_date > $NOW AND end_date <= $WEEK"
	case "expired":
		statusWhere = "(status = 'expired' OR end_date <= $NOW)"
	}
	buildWhere := func(extra string) string {
		parts := append([]string{}, where...)
		if extra != "" {
			e := strings.ReplaceAll(extra, "$NOW", fmt.Sprintf("'%s'", now.Format("2006-01-02 15:04:05")))
			e = strings.ReplaceAll(e, "$WEEK", fmt.Sprintf("'%s'", weekLater.Format("2006-01-02 15:04:05")))
			parts = append(parts, e)
		}
		if len(parts) == 0 {
			return ""
		}
		return " WHERE " + strings.Join(parts, " AND ")
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM user_subscriptions`+buildWhere(statusWhere),
		args...).Scan(&total); err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	type subLite struct {
		id, userID, planID int64
		realmID            *int64
		start, end         *time.Time
		status             string
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, user_id, plan_id, realm_id, start_date, end_date, status
		 FROM user_subscriptions`+buildWhere(statusWhere)+
			` ORDER BY end_date ASC LIMIT $`+strconv.Itoa(len(args)+1)+
			` OFFSET $`+strconv.Itoa(len(args)+2),
		append(append([]any{}, args...), int64(limit), int64(offset))...)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	var subs []subLite
	for rows.Next() {
		var sl subLite
		var status *string
		if err := rows.Scan(&sl.id, &sl.userID, &sl.planID, &sl.realmID,
			&sl.start, &sl.end, &status); err != nil {
			rows.Close()
			writeDetail(w, http.StatusInternalServerError, "查询失败")
			return
		}
		sl.status = strPtrVal(status)
		subs = append(subs, sl)
	}
	rows.Close()
	subUserSet := map[int64]bool{}
	for _, sl := range subs {
		subUserSet[sl.userID] = true
	}
	usernames := s.usernameMap(ctx, subUserSet)
	planNames := map[int64]string{}
	realmNames := map[int64]string{}
	if len(subs) > 0 {
		planIDs := []int64{}
		realmIDs := []int64{}
		seenP, seenR := map[int64]bool{}, map[int64]bool{}
		for _, sl := range subs {
			if !seenP[sl.planID] {
				seenP[sl.planID] = true
				planIDs = append(planIDs, sl.planID)
			}
			if sl.realmID != nil && !seenR[*sl.realmID] {
				seenR[*sl.realmID] = true
				realmIDs = append(realmIDs, *sl.realmID)
			}
		}
		if len(planIDs) > 0 {
			pr, _ := s.pool.Query(ctx,
				`SELECT id, name FROM subscription_plans WHERE id = ANY($1)`, planIDs)
			if pr != nil {
				for pr.Next() {
					var id int64
					var nm *string
					if err := pr.Scan(&id, &nm); err == nil {
						planNames[id] = strPtrVal(nm)
					}
				}
				pr.Close()
			}
		}
		if len(realmIDs) > 0 {
			rr, _ := s.pool.Query(ctx,
				`SELECT id, name FROM server_realms WHERE id = ANY($1)`, realmIDs)
			if rr != nil {
				for rr.Next() {
					var id int64
					var nm *string
					if err := rr.Scan(&id, &nm); err == nil {
						realmNames[id] = strPtrVal(nm)
					}
				}
				rr.Close()
			}
		}
	}
	// summary 三计数只按服 scope（不带 search / status 过滤，
	// 对齐端点里 _scoped() 的口径）。
	countScoped := func(extra string) int64 {
		var n int64
		scopedArgs := []any{}
		scopedWhere := ""
		if scopeID != nil {
			scopedArgs = append(scopedArgs, *scopeID)
			scopedWhere = " WHERE realm_id = $1"
		}
		if extra != "" {
			e := strings.ReplaceAll(extra, "$NOW", fmt.Sprintf("'%s'", now.Format("2006-01-02 15:04:05")))
			e = strings.ReplaceAll(e, "$WEEK", fmt.Sprintf("'%s'", weekLater.Format("2006-01-02 15:04:05")))
			if scopedWhere == "" {
				scopedWhere = " WHERE " + e
			} else {
				scopedWhere += " AND " + e
			}
		}
		_ = s.pool.QueryRow(ctx,
			`SELECT count(*) FROM user_subscriptions`+scopedWhere,
			scopedArgs...).Scan(&n)
		return n
	}
	summary := newPyObj()
	summary.Set("active", countScoped("status = 'active' AND end_date > $NOW"))
	summary.Set("expiring_7d", countScoped("status = 'active' AND end_date > $NOW AND end_date <= $WEEK"))
	summary.Set("expired", countScoped("(status = 'expired' OR end_date <= $NOW)"))
	items := []any{}
	for _, sl := range subs {
		item := newPyObj()
		item.Set("id", sl.id)
		item.Set("user_id", sl.userID)
		if nm, ok := usernames[sl.userID]; ok {
			item.Set("username", nm)
		} else {
			item.Set("username", "未知")
		}
		if nm, ok := planNames[sl.planID]; ok {
			item.Set("plan_name", nm)
		} else {
			item.Set("plan_name", fmt.Sprintf("套餐 #%d", sl.planID))
		}
		if sl.realmID != nil {
			item.Set("realm_id", *sl.realmID)
			item.Set("realm_name", realmNames[*sl.realmID])
		} else {
			item.Set("realm_id", nil)
			item.Set("realm_name", "")
		}
		item.Set("start_date", isoOrNull(sl.start))
		item.Set("end_date", isoOrNull(sl.end))
		var daysLeft int64
		if sl.end != nil {
			daysLeft = int64(sl.end.Sub(now).Hours() / 24)
			if daysLeft < 0 {
				daysLeft = 0
			}
		}
		item.Set("days_left", daysLeft)
		status := "expired"
		if sl.status == "active" && sl.end != nil && sl.end.After(now) {
			status = "active"
		}
		item.Set("status", status)
		items = append(items, item)
	}
	activeID, _ := s.activeRealmID(ctx, nil)
	realmName := "全部服"
	if scopeID != nil {
		if realm, err := s.realmFullByID(ctx, nil, *scopeID); err == nil && realm != nil {
			realmName = realm.Name
		}
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("summary", summary)
	if scopeID != nil {
		out.Set("realm_id", *scopeID)
	} else {
		out.Set("realm_id", nil)
	}
	out.Set("realm_name", realmName)
	out.Set("active_realm_id", activeID)
	out.Set("subscriptions", items)
	writeJSON(w, http.StatusOK, out)
}

// ---- 线路端点 ----

func (s *Server) realmOr404(w http.ResponseWriter, ctx context.Context, realmID int64) *realmFullRow {
	realm, err := s.realmFullByID(ctx, nil, realmID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return nil
	}
	if realm == nil {
		writeDetail(w, http.StatusNotFound, "服不存在")
		return nil
	}
	return realm
}

func (s *Server) lineViewForRealm(ctx context.Context, realm *realmFullRow, line *realmLineRow) (*PyObj, error) {
	active, err := s.listRealmLines(ctx, nil, realm.ID, false)
	if err != nil {
		return nil, err
	}
	isPrimary := len(active) > 0 && active[0].ID == line.ID
	return s.lineViewBiz(ctx, nil, line, isPrimary)
}

func (s *Server) hAdminRealmLinesList(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	realmID, _ := strconv.ParseInt(params["realm_id"], 10, 64)
	ctx := r.Context()
	realm := s.realmOr404(w, ctx, realmID)
	if realm == nil {
		return
	}
	lines, err := s.serializeLinesBiz(ctx, realm)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	out := newPyObj()
	out.Set("realm_id", realm.ID)
	out.Set("realm_name", realm.Name)
	out.Set("lines", lines)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminRealmLineCreate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	realmID, _ := strconv.ParseInt(params["realm_id"], 10, 64)
	ctx := r.Context()
	realm := s.realmOr404(w, ctx, realmID)
	if realm == nil {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		defStrField("name", "", 0, 80), reqStrField("url"),
		optStrField("category", 80),
		{name: "quota_bytes", kind: kindInt, optional: true, hasDef: false},
		{name: "sort_order", kind: kindInt, optional: true},
		boolField("is_active", true),
	})
	if !ok2 {
		return
	}
	lineURL := strFieldVal(fields, "url")
	if len([]rune(lineURL)) > 500 {
		validationError(w, "string_too_long", []any{"body", "url"},
			"String should have at most 500 characters", lineURL, "")
		return
	}
	if lineURL == "" {
		validationError(w, "string_too_short", []any{"body", "url"},
			"String should have at least 1 character", lineURL, "")
		return
	}
	var quotaP, sortP *int64
	var categoryP *string
	if v := fields["quota_bytes"]; v != nil {
		if nv, isInt := v.(int64); isInt {
			if nv < 0 {
				validationError(w, "greater_than_equal", []any{"body", "quota_bytes"},
					"Input should be greater than or equal to 0", v, "")
				return
			}
			quotaP = &nv
		}
	}
	if v := fields["sort_order"]; v != nil {
		if nv, isInt := v.(int64); isInt {
			sortP = &nv
		}
	}
	if v := fields["category"]; v != nil {
		if sv, isStr := v.(string); isStr {
			categoryP = &sv
		}
	}
	line, err := s.createLine(ctx, realm, strFieldVal(fields, "name"),
		lineURL, quotaP, sortP, boolFieldVal(fields, "is_active", true), categoryP)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	view, err := s.lineViewForRealm(ctx, realm, line)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	cat := "国际线路"
	if line.Category != "" {
		cat = strings.TrimSpace(line.Category)
	}
	details := newPyObj()
	details.Set("realm_id", realm.ID)
	details.Set("name", line.Name)
	details.Set("url", line.URL)
	details.Set("category", cat)
	details.Set("quota_bytes", line.QuotaBytes)
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "create_realm_line",
		strPtr("realm_line"), &line.ID, details, nil)
	ser, err := s.serializeRealmBiz(ctx, realm, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	summary, err := s.realmsSummary(ctx, nil, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("line", view)
	out.Set("realm", ser)
	out.Set("summary", summary)
	writeJSON(w, http.StatusOK, out)
}

// strPtr 在 adminenrich.go 已定义（同包共用）。

func (s *Server) hAdminRealmLineUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	realmID, _ := strconv.ParseInt(params["realm_id"], 10, 64)
	lineID, _ := strconv.ParseInt(params["line_id"], 10, 64)
	ctx := r.Context()
	realm := s.realmOr404(w, ctx, realmID)
	if realm == nil {
		return
	}
	line, err := s.lineByID(ctx, nil, lineID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	if line == nil || line.RealmID != realm.ID {
		writeDetail(w, http.StatusNotFound, "线路不存在")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		optStrField("name", 80), optStrField("url", 500),
		optStrField("category", 80),
		{name: "quota_bytes", kind: kindInt, optional: true},
		{name: "sort_order", kind: kindInt, optional: true},
		{name: "is_active", kind: kindBool, optional: true},
		{name: "realm_id", kind: kindInt, optional: true},
	})
	if !ok2 {
		return
	}
	var nameP, urlP, catP *string
	var quotaP, sortP, targetRealmP *int64
	var activeP *bool
	if v := fields["name"]; v != nil {
		if sv, isStr := v.(string); isStr {
			nameP = &sv
		}
	}
	if v := fields["url"]; v != nil {
		if sv, isStr := v.(string); isStr {
			urlP = &sv
		}
	}
	if v := fields["category"]; v != nil {
		if sv, isStr := v.(string); isStr {
			catP = &sv
		}
	}
	if v := fields["quota_bytes"]; v != nil {
		if nv, isInt := v.(int64); isInt {
			if nv < 0 {
				validationError(w, "greater_than_equal", []any{"body", "quota_bytes"},
					"Input should be greater than or equal to 0", v, "")
				return
			}
			quotaP = &nv
		}
	}
	if v := fields["sort_order"]; v != nil {
		if nv, isInt := v.(int64); isInt {
			sortP = &nv
		}
	}
	if v := fields["is_active"]; v != nil {
		if bv, isBool := v.(bool); isBool {
			activeP = &bv
		}
	}
	target := realm
	if v := fields["realm_id"]; v != nil {
		if nv, isInt := v.(int64); isInt && nv != realm.ID {
			t, err := s.realmFullByID(ctx, nil, nv)
			if err != nil {
				writeDetail(w, http.StatusInternalServerError, "查询失败")
				return
			}
			if t == nil {
				writeDetail(w, http.StatusNotFound, "服不存在")
				return
			}
			target = t
			targetRealmP = &nv
		}
	}
	updated, err := s.updateLine(ctx, line, nameP, urlP, quotaP, sortP, activeP, targetRealmP, catP)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	view, err := s.lineViewForRealm(ctx, target, updated)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	cat := "国际线路"
	if strings.TrimSpace(updated.Category) != "" {
		cat = strings.TrimSpace(updated.Category)
	}
	details := newPyObj()
	details.Set("realm_id", target.ID)
	details.Set("name", updated.Name)
	details.Set("url", updated.URL)
	details.Set("category", cat)
	details.Set("quota_bytes", updated.QuotaBytes)
	details.Set("is_active", updated.IsActive)
	if targetRealmP != nil {
		details.Set("moved_from_realm_id", realm.ID)
	}
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "update_realm_line",
		strPtr("realm_line"), &updated.ID, details, nil)
	ser, err := s.serializeRealmBiz(ctx, target, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	summary, err := s.realmsSummary(ctx, nil, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("line", view)
	out.Set("realm", ser)
	out.Set("summary", summary)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminRealmLineDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	realmID, _ := strconv.ParseInt(params["realm_id"], 10, 64)
	lineID, _ := strconv.ParseInt(params["line_id"], 10, 64)
	ctx := r.Context()
	realm := s.realmOr404(w, ctx, realmID)
	if realm == nil {
		return
	}
	line, err := s.lineByID(ctx, nil, lineID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	if line == nil || line.RealmID != realm.ID {
		writeDetail(w, http.StatusNotFound, "线路不存在")
		return
	}
	facts := newPyObj()
	facts.Set("realm_id", realm.ID)
	facts.Set("name", line.Name)
	facts.Set("url", line.URL)
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM server_realm_lines WHERE id = $1`, line.ID); err != nil {
		writeDetail(w, http.StatusInternalServerError, "删除失败")
		return
	}
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "delete_realm_line",
		strPtr("realm_line"), &lineID, facts, nil)
	ser, err := s.serializeRealmBiz(ctx, realm, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	summary, err := s.realmsSummary(ctx, nil, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("realm", ser)
	out.Set("summary", summary)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminRealmLineResetTraffic(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	realmID, _ := strconv.ParseInt(params["realm_id"], 10, 64)
	lineID, _ := strconv.ParseInt(params["line_id"], 10, 64)
	ctx := r.Context()
	realm := s.realmOr404(w, ctx, realmID)
	if realm == nil {
		return
	}
	line, err := s.lineByID(ctx, nil, lineID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	if line == nil || line.RealmID != realm.ID {
		writeDetail(w, http.StatusNotFound, "线路不存在")
		return
	}
	before, err := s.lineQuotaView(ctx, nil, line)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	total, err := s.lineUsageTotal(ctx, nil, line.ID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	now := webauth.NowWall()
	if _, err := s.pool.Exec(ctx,
		`UPDATE server_realm_lines SET usage_offset_bytes = $1, period_started_at = $2, updated_at = $2 WHERE id = $3`,
		total, now, line.ID); err != nil {
		writeDetail(w, http.StatusInternalServerError, "重置失败")
		return
	}
	updated, err := s.lineByID(ctx, nil, line.ID)
	if err != nil || updated == nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	view, err := s.lineViewForRealm(ctx, realm, updated)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	usedBefore, _ := before.Get("used_bytes")
	quotaBefore, _ := before.Get("quota_bytes")
	details := newPyObj()
	details.Set("realm_id", realm.ID)
	details.Set("name", updated.Name)
	details.Set("used_bytes_before", usedBefore)
	details.Set("quota_bytes", quotaBefore)
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "reset_realm_line_traffic",
		strPtr("realm_line"), &updated.ID, details, nil)
	ser, err := s.serializeRealmBiz(ctx, realm, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	summary, err := s.realmsSummary(ctx, nil, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("line", view)
	out.Set("realm", ser)
	out.Set("summary", summary)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminRealmActivate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	realmID, _ := strconv.ParseInt(params["realm_id"], 10, 64)
	ctx := r.Context()
	realm := s.realmOr404(w, ctx, realmID)
	if realm == nil {
		return
	}
	if !realm.IsActive {
		writeDetail(w, http.StatusBadRequest, "这个服已停用，先启用再切换过去")
		return
	}
	if err := s.setActiveRealm(ctx, nil, realm.ID); err != nil {
		writeDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditSync(ctx, admin.ID, "activate_realm", "realm", &realm.ID,
		map[string]any{"name": realm.Name}, "")
	ser, err := s.serializeRealmBiz(ctx, realm, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	summary, err := s.realmsSummary(ctx, nil, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("active_realm_id", realm.ID)
	out.Set("realm", ser)
	out.Set("summary", summary)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminRealmSync(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	realmID, _ := strconv.ParseInt(params["realm_id"], 10, 64)
	ctx := r.Context()
	realm := s.realmOr404(w, ctx, realmID)
	if realm == nil {
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, name, kind, url, config, is_enabled, is_active, remark,
			realm_id, node_key, last_checked_at, last_check_ok, last_check_message
		 FROM remote_servers WHERE realm_id = $1 AND kind = 'ea' ORDER BY id`,
		realm.ID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	var nodes []*seeksvc.ServerRow
	for rows.Next() {
		n := &seeksvc.ServerRow{}
		var name, kind, u, remark, nodeKey, msg *string
		var enabled, active *bool
		if err := rows.Scan(&n.ID, &name, &kind, &u, &n.ConfigRaw, &enabled,
			&active, &remark, &n.RealmID, &nodeKey, &n.LastCheckedAt,
			&n.LastCheckOK, &msg); err != nil {
			rows.Close()
			writeDetail(w, http.StatusInternalServerError, "查询失败")
			return
		}
		n.Name = strPtrVal(name)
		n.Kind = strPtrVal(kind)
		n.URL = strPtrVal(u)
		n.Remark = strPtrVal(remark)
		n.NodeKey = strPtrVal(nodeKey)
		n.LastCheckMessage = strPtrVal(msg)
		n.IsEnabled = enabled != nil && *enabled
		n.IsActive = active != nil && *active
		nodes = append(nodes, n)
	}
	rows.Close()
	svc := s.seekHandlers().S
	results := []any{}
	online := 0
	for _, node := range nodes {
		probe, perr := svc.ProbeAndStore(ctx, s.pool, node)
		if perr != nil {
			writeDetail(w, http.StatusInternalServerError, "体检失败")
			return
		}
		okVal, _ := probe.Get("ok")
		ok, _ := okVal.(bool)
		if ok {
			online++
		}
		var identity map[string]any
		if nv, has := probe.Get("node"); has {
			if im, isMap := nv.(map[string]any); isMap {
				if dv, isMap2 := im["data"].(map[string]any); isMap2 {
					identity = dv
				}
			}
		}
		claimed := ""
		reported := ""
		libCount := 0
		if identity != nil {
			claimed, _ = identity["node_key"].(string)
			reported, _ = identity["realm_slug"].(string)
			if libs, isArr := identity["libraries"].([]any); isArr {
				libCount = len(libs)
			}
		}
		if claimed == "" {
			claimed = node.NodeKey
		}
		item := newPyObj()
		item.Set("id", node.ID)
		item.Set("name", node.Name)
		item.Set("url", node.URL)
		item.Set("ok", ok)
		item.Set("message", node.LastCheckMessage)
		item.Set("node_key_claimed", claimed)
		item.Set("realm_slug_reported", reported)
		item.Set("libraries", int64(libCount))
		item.Set("realm_mismatch", reported != "" && reported != realm.Slug)
		results = append(results, item)
	}
	s.auditSync(ctx, admin.ID, "sync_realm_nodes", "realm", &realm.ID,
		map[string]any{"nodes": int64(len(results)), "online": int64(online)},
		"")
	ser, err := s.serializeRealmBiz(ctx, realm, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("nodes", results)
	out.Set("realm", ser)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminRealmDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	realmID, _ := strconv.ParseInt(params["realm_id"], 10, 64)
	ctx := r.Context()
	realm := s.realmOr404(w, ctx, realmID)
	if realm == nil {
		return
	}
	var moveTo *int64
	if raw := r.URL.Query().Get("move_to"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			moveTo = &n
		} else {
			validationError(w, "int_parsing", []any{"query", "move_to"},
				"Input should be a valid integer, unable to parse string as an integer", raw, "")
			return
		}
	}
	result, err := s.deleteRealm(ctx, realm, moveTo)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	details := newPyObj()
	details.Set("name", realm.Name)
	for _, k := range result.Keys {
		v, _ := result.Get(k)
		details.Set(k, v)
	}
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "delete_realm",
		strPtr("realm"), &realmID, details, nil)
	summary, err := s.realmsSummary(ctx, nil, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	for _, k := range result.Keys {
		v, _ := result.Get(k)
		out.Set(k, v)
	}
	out.Set("summary", summary)
	writeJSON(w, http.StatusOK, out)
}

// ---- Emby 服务连接面（api/emby_servers.py） ----

func validateEmbyURL(raw string) (string, bool) {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return "", false
	}
	return u, true
}

func sameURLBiz(a, b string) bool {
	norm := func(raw string) (string, string, string, string, bool) {
		p, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
		if err != nil || p.Hostname() == "" {
			return "", "", "", "", false
		}
		scheme := strings.ToLower(p.Scheme)
		host := strings.ToLower(p.Hostname())
		port := p.Port()
		if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
			port = ""
		}
		return scheme, host, port, strings.TrimRight(p.Path, "/"), true
	}
	sa, ha, pa, ta, oka := norm(a)
	sb, hb, pb, tb, okb := norm(b)
	return oka && okb && sa == sb && ha == hb && pa == pb && ta == tb
}

// resolveProbeKey 对齐 emby_servers._resolve_probe_key。
func (s *Server) resolveProbeKey(ctx context.Context, mode, targetURL, apiKey string, scopeID int64) (string, error) {
	prefix := "emby_external"
	if mode == "managed_ea" {
		prefix = "emby_managed"
	}
	oldURL := s.serversConfigValue(ctx, nil, prefix+"_url", "", &scopeID)
	oldKey := s.serversConfigValue(ctx, nil, prefix+"_api_key", "", &scopeID)
	provided := strings.TrimSpace(apiKey)
	if provided != "" {
		return provided, nil
	}
	if sameURLBiz(targetURL, oldURL) {
		return oldKey, nil
	}
	if mode == "external" {
		return "", errors.New("更换服务器地址时必须提供新的 API 密钥，不能复用旧密钥")
	}
	return "", nil
}

// probeEmbyConn 对齐 emby_servers.probe（servers.probe_ea /
// probe_emby，同一实现走 seeksvc.ProbeServer）。
func (s *Server) probeEmbyConn(ctx context.Context, mode, targetURL, apiKey string) *PyObj {
	svc := s.seekHandlers().S
	if mode == "managed_ea" {
		return seekObjToPy(svc.ProbeServer(ctx, "ea", targetURL, nil))
	}
	cfg := seeksvc.NewObj()
	cfg.Set("api_key", apiKey)
	return seekObjToPy(svc.ProbeServer(ctx, "emby", targetURL, cfg))
}

func (s *Server) entryName(ctx context.Context, kind string, scopeID int64) string {
	var name *string
	err := s.pool.QueryRow(ctx,
		`SELECT name FROM remote_servers WHERE kind = $1 AND realm_id = $2
		 ORDER BY is_active DESC, id LIMIT 1`, kind, scopeID).Scan(&name)
	if err != nil {
		return ""
	}
	return strPtrVal(name)
}

func (s *Server) hAdminEmbyServersGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	var scopeID int64
	if raw := r.URL.Query().Get("realm_id"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			validationError(w, "int_parsing", []any{"query", "realm_id"},
				"Input should be a valid integer, unable to parse string as an integer", raw, "")
			return
		}
		scopeID = n
	} else {
		var err error
		scopeID, err = s.activeRealmID(ctx, nil)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "查询失败")
			return
		}
	}
	realmName := ""
	if realm, err := s.realmFullByID(ctx, nil, scopeID); err == nil && realm != nil {
		realmName = realm.Name
	}
	health := seekObjToPy(s.seekHandlers().S.ReadEAHealth(ctx, s.pool, &scopeID))
	mounts := []any{}
	if mv, has := health.Get("mounts"); has {
		if arr, isArr := mv.([]any); isArr {
			mounts = arr
		}
	}
	failed := 0
	for _, m := range mounts {
		if mo, isObj := m.(*PyObj); isObj {
			if ov, has := mo.Get("ok"); has {
				if ob, isBool := ov.(bool); isBool && !ob {
					failed++
				}
			}
		}
	}
	val := func(key, def string) string {
		return s.serversConfigValue(ctx, nil, key, def, &scopeID)
	}
	managed := newPyObj()
	managed.Set("name", s.entryName(ctx, "ea", scopeID))
	managed.Set("url", val("emby_managed_url", ""))
	managed.Set("enabled", strings.ToLower(val("emby_managed_enabled", "false")) == "true")
	managed.Set("reachable", strings.ToLower(val("emby_managed_reachable", "")) == "true")
	external := newPyObj()
	external.Set("name", s.entryName(ctx, "emby", scopeID))
	external.Set("url", val("emby_external_url", ""))
	external.Set("enabled", strings.ToLower(val("emby_external_enabled", "false")) == "true")
	external.Set("has_api_key", val("emby_external_api_key", "") != "")
	external.Set("reachable", strings.ToLower(val("emby_external_reachable", "")) == "true")
	mh := newPyObj()
	okVal, _ := health.Get("ok")
	okBool, _ := okVal.(bool)
	mh.Set("ok", okBool)
	if cv, has := health.Get("checked_at"); has {
		mh.Set("checked_at", cv)
	} else {
		mh.Set("checked_at", nil)
	}
	errText := ""
	if ev, has := health.Get("error"); has {
		errText, _ = ev.(string)
	}
	mh.Set("error", errText)
	mh.Set("total", int64(len(mounts)))
	mh.Set("failed_count", int64(failed))
	if uv, has := health.Get("unreachable"); has && uv != nil {
		mh.Set("unreachable", uv)
	} else {
		mh.Set("unreachable", []any{})
	}
	out := newPyObj()
	out.Set("realm_id", scopeID)
	out.Set("realm_name", realmName)
	out.Set("server_name", s.serverDisplayName(ctx))
	out.Set("managed_ea", managed)
	out.Set("external", external)
	out.Set("active_mode", val("emby_active_mode", "managed_ea"))
	out.Set("mounts_health", mh)
	writeJSON(w, http.StatusOK, out)
}

// uniqueServerName 对齐 servers.unique_name。
func (s *Server) uniqueServerName(ctx context.Context, q webauth.Querier, base string, excludeID *int64) (string, error) {
	base = strings.TrimSpace(base)
	if runes := []rune(base); len(runes) > 60 {
		base = string(runes[:60])
	}
	if base == "" {
		base = "服务器"
	}
	taken := map[string]bool{}
	rows, err := q.Query(ctx, `SELECT id, name FROM remote_servers`)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var id int64
		var nm *string
		if err := rows.Scan(&id, &nm); err != nil {
			rows.Close()
			return "", err
		}
		if excludeID != nil && id == *excludeID {
			continue
		}
		taken[strPtrVal(nm)] = true
	}
	rows.Close()
	if !taken[base] {
		return base, nil
	}
	for i := 2; i < 100; i++ {
		cand := fmt.Sprintf("%s %d", base, i)
		if !taken[cand] {
			return cand, nil
		}
	}
	return fmt.Sprintf("%s %s", base, time.Now().Format("150405")), nil
}

var serverKindLabels = map[string]string{
	"ea": "后端服（EA）", "emby": "已有 Emby 服",
	"moviepilot": "MoviePilot", "qbittorrent": "qBittorrent",
}

// upsertLegacy 对齐 servers.upsert_legacy（独立事务版）。
func (s *Server) upsertLegacy(ctx context.Context, kind, targetURL, apiKey string, enabled bool, reachable *bool, name string, realmID *int64) error {
	scope, err := s.upsertLegacyScope(ctx, kind, realmID)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := s.upsertLegacyTx(ctx, tx, kind, targetURL, apiKey, enabled, reachable, name, scope); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// upsertLegacyScope 做 upsert_legacy 的前置校验与 scope 解析。
func (s *Server) upsertLegacyScope(ctx context.Context, kind string, realmID *int64) (*int64, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if _, known := serverKindLabels[kind]; !known {
		return nil, fmt.Errorf("未知的服务器类型：%s", kind)
	}
	if realmID != nil {
		return realmID, nil
	}
	active, err := s.activeRealmID(ctx, nil)
	if err != nil {
		return nil, err
	}
	return &active, nil
}

func (s *Server) upsertLegacyTx(ctx context.Context, tx pgx.Tx, kind, targetURL, apiKey string, enabled bool, reachable *bool, name string, scope *int64) error {
	kind = strings.ToLower(strings.TrimSpace(kind))
	label := serverKindLabels[kind]
	if _, ok := validateEmbyURL(targetURL); !ok {
		return errors.New("地址必须是完整的 http:// 或 https:// 地址")
	}
	var rowID int64
	var rowName string
	var configRaw *string
	err := tx.QueryRow(ctx,
		`SELECT id, name, config FROM remote_servers
		 WHERE kind = $1 AND realm_id = $2 ORDER BY is_active DESC, id LIMIT 1`,
		kind, *scope).Scan(&rowID, &rowName, &configRaw)
	if err == pgx.ErrNoRows {
		newName, uerr := s.uniqueServerName(ctx, tx, firstNonEmpty(name, label), nil)
		if uerr != nil {
			return uerr
		}
		err = tx.QueryRow(ctx,
			`INSERT INTO remote_servers (name, kind, url, realm_id, is_enabled, is_active, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, true, false, $5, $5) RETURNING id`,
			newName, kind, targetURL, *scope, webauth.NowWall()).Scan(&rowID)
		if err != nil {
			return err
		}
		rowName = newName
	} else if err != nil {
		return err
	}
	newName := strings.TrimSpace(name)
	if newName != "" && newName != rowName {
		var conflict bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM remote_servers WHERE name = $1 AND id != $2)`,
			newName, rowID).Scan(&conflict); err != nil {
			return err
		}
		if conflict {
			return fmt.Errorf("服务器名称已被占用：%s", newName)
		}
		rowName = newName
	}
	sets := []string{"name = $1", "url = $2", "is_enabled = $3"}
	args := []any{rowName, targetURL, enabled}
	if apiKey != "" {
		cfgObj := newPyObj()
		if configRaw != nil && strings.TrimSpace(*configRaw) != "" {
			if v, perr := ParsePyJSON([]byte(*configRaw)); perr == nil {
				if o, isObj := v.(*PyObj); isObj {
					cfgObj = o
				}
			}
		}
		cfgObj.Set("api_key", apiKey)
		args = append(args, dumpPyJSON(cfgObj))
		sets = append(sets, fmt.Sprintf("config = $%d", len(args)))
	}
	if reachable != nil {
		args = append(args, webauth.NowWall(), *reachable)
		sets = append(sets, fmt.Sprintf("last_checked_at = $%d, last_check_ok = $%d",
			len(args)-1, len(args)))
	}
	if reachable != nil && *reachable {
		if _, err := tx.Exec(ctx,
			`UPDATE remote_servers SET is_active = false, updated_at = $4
			 WHERE kind = $1 AND realm_id = $2 AND id != $3`,
			kind, *scope, rowID, webauth.NowWall()); err != nil {
			return err
		}
		sets = append(sets, "is_active = true")
	}
	// updated_at 每次更新都 bump（MB-18，Python onupdate 口径）。
	sets = append(sets, fmt.Sprintf("updated_at = $%d", len(args)+1))
	args = append(args, webauth.NowWall())
	args = append(args, rowID)
	if _, err := tx.Exec(ctx,
		`UPDATE remote_servers SET `+strings.Join(sets, ", ")+
			fmt.Sprintf(" WHERE id = $%d", len(args)), args...); err != nil {
		return err
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func (s *Server) hAdminEmbyServersPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		reqStrField("mode"), reqStrField("url"),
		optStrField("api_key", -1),
		boolField("enabled", true),
		optStrField("name", 80),
	})
	if !ok2 {
		return
	}
	mode := strFieldVal(fields, "mode")
	rawURL := strFieldVal(fields, "url")
	if len([]rune(rawURL)) < 8 {
		validationError(w, "string_too_short", []any{"body", "url"},
			"String should have at least 8 characters", rawURL, "")
		return
	}
	if len([]rune(rawURL)) > 500 {
		validationError(w, "string_too_long", []any{"body", "url"},
			"String should have at most 500 characters", rawURL, "")
		return
	}
	if mode != "managed_ea" && mode != "external" {
		writeDetail(w, http.StatusBadRequest, "mode 必须是 managed_ea 或 external")
		return
	}
	ctx := r.Context()
	scopeID, err := s.activeRealmID(ctx, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	targetURL, valid := validateEmbyURL(rawURL)
	if !valid {
		writeDetail(w, http.StatusBadRequest, "地址必须是完整的 http:// 或 https:// 地址")
		return
	}
	apiKey := ""
	if v := fields["api_key"]; v != nil {
		apiKey, _ = v.(string)
	}
	probeKey, err := s.resolveProbeKey(ctx, mode, targetURL, apiKey, scopeID)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	result := s.probeEmbyConn(ctx, mode, targetURL, probeKey)
	okVal, _ := result.Get("ok")
	probeOK, _ := okVal.(bool)
	prefix := "emby_external"
	kind := "emby"
	if mode == "managed_ea" {
		prefix = "emby_managed"
		kind = "ea"
	}
	enabled := boolFieldVal(fields, "enabled", true)
	// save_all 一次事务：配置写 + upsert_legacy。
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "保存失败")
		return
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback(ctx)
		}
	}()
	setCfg := func(key, value, desc string) error {
		return s.serversSetConfig(ctx, tx, key, value, desc, &scopeID)
	}
	if err := setCfg(prefix+"_url", targetURL, "Emby 服务地址"); err != nil {
		writeDetail(w, http.StatusInternalServerError, "保存失败")
		return
	}
	enabledText := "false"
	if enabled {
		enabledText = "true"
	}
	if err := setCfg(prefix+"_enabled", enabledText, "Emby 服务是否启用"); err != nil {
		writeDetail(w, http.StatusInternalServerError, "保存失败")
		return
	}
	if mode == "external" && strings.TrimSpace(apiKey) != "" {
		if err := setCfg("emby_external_api_key", strings.TrimSpace(apiKey), "外部 Emby API 密钥"); err != nil {
			writeDetail(w, http.StatusInternalServerError, "保存失败")
			return
		}
	}
	reachText := "false"
	if probeOK {
		reachText = "true"
	}
	if err := setCfg(prefix+"_reachable", reachText, "Emby 服务最近一次连接结果"); err != nil {
		writeDetail(w, http.StatusInternalServerError, "保存失败")
		return
	}
	if enabled && probeOK {
		if err := setCfg("emby_active_mode", mode, "当前 Emby 服务模式"); err != nil {
			writeDetail(w, http.StatusInternalServerError, "保存失败")
			return
		}
	}
	nameVal := ""
	if v := fields["name"]; v != nil {
		nameVal, _ = v.(string)
	}
	// upsert_legacy 与配置写同一事务（Python 同一 session 一次
	// commit）：它抛 ValueError 时整事务回滚并回 400。
	if err := s.upsertLegacyTx(ctx, tx, kind, targetURL, apiKey, enabled,
		&probeOK, strings.TrimSpace(nameVal), &scopeID); err != nil {
		writeDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "保存失败")
		return
	}
	committed = true
	var health *PyObj
	if mode == "managed_ea" && probeOK {
		h, herr2 := s.seekHandlers().S.RefreshMountHealth(ctx, s.pool, targetURL, &scopeID)
		if herr2 == nil {
			health = seekObjToPy(h)
		}
	}
	details := newPyObj()
	details.Set("mode", mode)
	details.Set("ok", probeOK)
	details.Set("realm_id", scopeID)
	nameTrimmed := strings.TrimSpace(nameVal)
	if nameTrimmed != "" {
		details.Set("name", nameTrimmed)
	} else {
		details.Set("name", nil)
	}
	if health != nil {
		hok, _ := health.Get("ok")
		details.Set("mount_health_ok", hok)
	} else {
		details.Set("mount_health_ok", nil)
	}
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "save_emby_server_connection",
		strPtr("system"), nil, details, strPtr(clientIP(r)))
	out := newPyObj()
	out.Set("success", true)
	out.Set("mode", mode)
	out.Set("probe", result)
	if health != nil {
		out.Set("mounts_health", health)
	} else {
		out.Set("mounts_health", nil)
	}
	out.Set("realm_id", scopeID)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminEmbyServerNamePut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		reqStrField("name"),
	})
	if !ok2 {
		return
	}
	nameRaw := strFieldVal(fields, "name")
	if len([]rune(nameRaw)) > 80 {
		validationError(w, "string_too_long", []any{"body", "name"},
			"String should have at most 80 characters", nameRaw, "")
		return
	}
	name := strings.TrimSpace(nameRaw)
	if name == "" {
		writeDetail(w, http.StatusBadRequest, "服务器显示名不能为空")
		return
	}
	ctx := r.Context()
	if err := s.serversSetConfig(ctx, nil, "emby_server_name", name,
		"Emby 服务器显示名", nil); err != nil {
		writeDetail(w, http.StatusInternalServerError, "保存失败")
		return
	}
	s.auditSync(ctx, admin.ID, "save_emby_server_name", "system", nil,
		map[string]any{"name": name}, "")
	out := newPyObj()
	out.Set("success", true)
	out.Set("server_name", name)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminEmbyMountsRefresh(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	scopeID, err := s.activeRealmID(ctx, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	managedURL := s.serversConfigValue(ctx, nil, "emby_managed_url", "", &scopeID)
	if managedURL == "" {
		writeDetail(w, http.StatusBadRequest,
			"这个服还没有配置 EA 服务地址：请先在「服务器」页添加一台后端服（EA）并设为当前使用")
		return
	}
	health, herr2 := s.seekHandlers().S.RefreshMountHealth(ctx, s.pool, managedURL, &scopeID)
	if herr2 != nil {
		writeDetail(w, http.StatusInternalServerError, "体检失败")
		return
	}
	healthPy := seekObjToPy(health)
	hok, _ := healthPy.Get("ok")
	hokBool, _ := hok.(bool)
	s.auditSync(ctx, admin.ID, "refresh_ea_mounts_health", "system", nil,
		map[string]any{"ok": hokBool}, "")
	out := newPyObj()
	out.Set("success", hokBool)
	out.Set("health", healthPy)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminEmbyServersTest(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		reqStrField("mode"), reqStrField("url"),
		optStrField("api_key", -1),
		boolField("enabled", true),
		optStrField("name", 80),
	})
	if !ok2 {
		return
	}
	mode := strFieldVal(fields, "mode")
	rawURL := strFieldVal(fields, "url")
	if len([]rune(rawURL)) < 8 || len([]rune(rawURL)) > 500 {
		validationError(w, "string_too_short", []any{"body", "url"},
			"String should have at least 8 characters", rawURL, "")
		return
	}
	if mode != "managed_ea" && mode != "external" {
		writeDetail(w, http.StatusBadRequest, "mode 必须是 managed_ea 或 external")
		return
	}
	ctx := r.Context()
	scopeID, err := s.activeRealmID(ctx, nil)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "查询失败")
		return
	}
	targetURL, valid := validateEmbyURL(rawURL)
	if !valid {
		writeDetail(w, http.StatusBadRequest, "地址必须是完整的 http:// 或 https:// 地址")
		return
	}
	apiKey := ""
	if v := fields["api_key"]; v != nil {
		apiKey, _ = v.(string)
	}
	probeKey, err := s.resolveProbeKey(ctx, mode, targetURL, apiKey, scopeID)
	if err != nil {
		writeDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	result := s.probeEmbyConn(ctx, mode, targetURL, probeKey)
	okVal, _ := result.Get("ok")
	probeOK, _ := okVal.(bool)
	prefix := "emby_external"
	if mode == "managed_ea" {
		prefix = "emby_managed"
	}
	reachText := "false"
	if probeOK {
		reachText = "true"
	}
	_ = s.serversSetConfig(ctx, nil, prefix+"_reachable", reachText,
		"Emby 服务最近一次连接结果", &scopeID)
	writeJSON(w, http.StatusOK, result)
}

// ---- 软件授权（api/admin_license.py + license_client.py） ----

const (
	licenseDefaultServer  = "https://license.135505.autos"
	licenseDefaultPubkey  = "3dn939gNHaoWyqWNcaA8/ZY2jWJTrqjCspIHLthKt+o="
	licenseCodeMask       = "******"
	licenseGraceFallback  = 7
	licenseStateCacheSecs = 30.0
)

var licenseRevokeReasons = map[string]bool{"disabled": true, "not_found": true}

func licenseEnforced() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AETRIX_LICENSE_ENFORCE"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func licenseServerURL() string {
	if v := strings.TrimSpace(os.Getenv("AETRIX_LICENSE_SERVER")); v != "" {
		return v
	}
	return licenseDefaultServer
}

func licensePubkeyB64() string {
	if v := strings.TrimSpace(os.Getenv("AETRIX_LICENSE_PUBKEY")); v != "" {
		return v
	}
	return licenseDefaultPubkey
}

var licenseSchemeRe = regexp.MustCompile(`^https?://`)

func normalizeDomainBiz(raw string) string {
	d := strings.ToLower(strings.TrimSpace(raw))
	d = licenseSchemeRe.ReplaceAllString(d, "")
	d = strings.Split(d, "/")[0]
	d = strings.Split(d, "?")[0]
	d = strings.Split(d, ":")[0]
	return strings.TrimRight(d, ".")
}

func (s *Server) licenseConfiguredCode(ctx context.Context) string {
	v := s.cfg.GetString(ctx, "license_code", "")
	if strings.TrimSpace(v) != "" {
		return strings.ToUpper(strings.TrimSpace(v))
	}
	return strings.ToUpper(strings.TrimSpace(os.Getenv("AETRIX_LICENSE_CODE")))
}

func (s *Server) licenseConfiguredDomain(ctx context.Context) string {
	v := s.cfg.GetString(ctx, "license_domain", "")
	if strings.TrimSpace(v) != "" {
		return normalizeDomainBiz(v)
	}
	return normalizeDomainBiz(os.Getenv("AETRIX_LICENSE_DOMAIN"))
}

func licenseISO(dt time.Time) string {
	return dt.UTC().Format("2006-01-02T15:04:05Z")
}

func licenseParseISO(text string) *time.Time {
	if text == "" {
		return nil
	}
	t, err := time.Parse("2006-01-02T15:04:05Z", text)
	if err != nil {
		return nil
	}
	return &t
}

// licenseLoadToken 对齐 license_client._load_token（DV-31 边角：
// license 非 dict / signature 空 → 视为无令牌）。
func (s *Server) licenseLoadToken(ctx context.Context) (*PyObj, string) {
	raw := s.cfg.GetString(ctx, "license_token", "")
	if raw == "" {
		return nil, ""
	}
	v, err := ParsePyJSON([]byte(raw))
	if err != nil {
		return nil, ""
	}
	obj, isObj := v.(*PyObj)
	if !isObj {
		return nil, ""
	}
	payloadVal, has := obj.Get("license")
	if !has {
		return nil, ""
	}
	payload, isObj2 := payloadVal.(*PyObj)
	if !isObj2 {
		return nil, ""
	}
	sigVal, has := obj.Get("signature")
	if !has {
		return nil, ""
	}
	sig := pyStrOfAny(sigVal)
	if sig == "" || sig == "None" {
		return nil, ""
	}
	if _, isStr := sigVal.(string); !isStr {
		// Python: signature 非 str 时 str(signature) 也接受——
		// 但 falsy 判定按原值；数字 0 等极端边角不深究。
		sig = pyStrOfAny(sigVal)
	}
	return payload, sig
}

func licenseVerifySignature(payload *PyObj, signatureB64, pubkeyB64 string) bool {
	pubRaw, err := base64.StdEncoding.DecodeString(pubkeyB64)
	if err != nil || len(pubRaw) != ed25519.PublicKeySize {
		return false
	}
	sig, err := base64.StdEncoding.DecodeString(signatureB64)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	// canonical_bytes 口径（signing_util）：键排序＋紧凑分隔＋
	// ensure_ascii=False。
	canonical := dumpPyJSONSorted(payload)
	return ed25519.Verify(ed25519.PublicKey(pubRaw), []byte(canonical), sig)
}

// dumpPyJSONSorted 是 dumpPyJSON 的键排序紧凑变体（canonical 与
// 评估缓存键共用）。
func dumpPyJSONSorted(v any) string {
	var sb strings.Builder
	writePyJSONSorted(&sb, v)
	return sb.String()
}

func writePyJSONSorted(sb *strings.Builder, v any) {
	switch t := v.(type) {
	case *PyObj:
		keys := append([]string{}, t.Keys...)
		sortStrings(keys)
		sb.WriteString("{")
		for i, k := range keys {
			if i > 0 {
				sb.WriteString(",")
			}
			sb.WriteString(dumpPyJSONString(k))
			sb.WriteString(":")
			val, _ := t.Get(k)
			writePyJSONSorted(sb, val)
		}
		sb.WriteString("}")
	case []any:
		sb.WriteString("[")
		for i, e := range t {
			if i > 0 {
				sb.WriteString(",")
			}
			writePyJSONSorted(sb, e)
		}
		sb.WriteString("]")
	default:
		sb.WriteString(dumpPyJSON(v))
	}
}

func hexEncode(raw []byte) string {
	return hex.EncodeToString(raw)
}

// nodeMAC 对齐 uuid.getnode() 的十进制字符串形态。
func nodeMAC() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if len(iface.HardwareAddr) == 6 {
			var n uint64
			for _, b := range iface.HardwareAddr {
				n = n<<8 | uint64(b)
			}
			return strconv.FormatUint(n, 10)
		}
	}
	return ""
}

func (s *Server) licenseBlocked(reason string, extra *PyObj) *PyObj {
	out := newPyObj()
	out.Set("state", "blocked")
	out.Set("allowed", false)
	out.Set("reason", reason)
	out.Set("in_grace", false)
	out.Set("tier", nil)
	out.Set("expires_at", nil)
	out.Set("days_left", nil)
	out.Set("reminder", nil)
	if extra != nil {
		for _, k := range extra.Keys {
			v, _ := extra.Get(k)
			out.Set(k, v)
		}
	}
	return out
}

func (s *Server) licenseEvaluateFresh(ctx context.Context, now time.Time) *PyObj {
	base := newPyObj()
	base.Set("enforced", true)
	base.Set("server", licenseServerURL())
	code := s.licenseConfiguredCode(ctx)
	domain := s.licenseConfiguredDomain(ctx)
	base.Set("code", code)
	base.Set("domain", domain)
	lastChecked := s.cfg.GetString(ctx, "license_last_checked_at", "")
	lastResult := s.cfg.GetString(ctx, "license_last_result", "")
	base.Set("last_checked_at", lastChecked)
	base.Set("last_result", lastResult)
	merge := func(extra *PyObj) *PyObj {
		out := newPyObj()
		for _, k := range base.Keys {
			v, _ := base.Get(k)
			out.Set(k, v)
		}
		for _, k := range extra.Keys {
			v, _ := extra.Get(k)
			out.Set(k, v)
		}
		return out
	}
	if code == "" {
		return merge(s.licenseBlocked("no_code", nil))
	}
	if domain == "" {
		return merge(s.licenseBlocked("no_domain", nil))
	}
	payload, signature := s.licenseLoadToken(ctx)
	if payload == nil {
		if licenseRevokeReasons[lastResult] {
			return merge(s.licenseBlocked(lastResult, nil))
		}
		return merge(s.licenseBlocked("not_activated", nil))
	}
	if !licenseVerifySignature(payload, signature, licensePubkeyB64()) {
		return merge(s.licenseBlocked("invalid_token", nil))
	}
	fp := s.cfg.GetString(ctx, "license_fingerprint", "")
	payloadCode := ""
	if v, has := payload.Get("code"); has {
		payloadCode, _ = v.(string)
	}
	payloadDomain := ""
	if v, has := payload.Get("domain"); has {
		payloadDomain, _ = v.(string)
	}
	tierVal, _ := payload.Get("tier")
	expiresVal, _ := payload.Get("expires_at")
	bindingExtra := newPyObj()
	bindingExtra.Set("tier", tierVal)
	bindingExtra.Set("expires_at", expiresVal)
	fpMismatch := false
	if fp != "" {
		want := ""
		if v, has := payload.Get("fp_sha256"); has {
			want, _ = v.(string)
		}
		sum := sha256Hex(fp)
		fpMismatch = want != sum
	}
	if strings.ToUpper(payloadCode) != code ||
		normalizeDomainBiz(payloadDomain) != domain || fpMismatch {
		return merge(s.licenseBlocked("binding_mismatch", bindingExtra))
	}
	issuedAt := licenseParseISO(pyStrFieldOf(payload, "issued_at"))
	lastCheckedAt := licenseParseISO(lastChecked)
	if licenseRevokeReasons[lastResult] && lastCheckedAt != nil && issuedAt != nil &&
		!lastCheckedAt.Before(*issuedAt) {
		return merge(s.licenseBlocked(lastResult, bindingExtra))
	}
	expiresAt := licenseParseISO(pyStrFieldOf(payload, "expires_at"))
	if expiresAt == nil {
		extra := newPyObj()
		extra.Set("tier", tierVal)
		return merge(s.licenseBlocked("invalid_token", extra))
	}
	graceDays := int64(licenseGraceFallback)
	if gv, has := payload.Get("grace_days"); has {
		// Python isinstance(int) 判定：JSON true 是 bool 子类也算
		// int（True→1）；PyNum 整数才算，浮点不算。
		switch gv.(type) {
		case bool:
			if b, _ := gv.(bool); b {
				graceDays = 1
			} else {
				graceDays = 0
			}
		case PyNum:
			if n, ok := gv.(PyNum); ok && !strings.ContainsAny(n.Raw, ".eE") {
				if parsed, perr := strconv.ParseInt(n.Raw, 10, 64); perr == nil && parsed >= 0 {
					graceDays = parsed
				}
			}
		}
	}
	common := newPyObj()
	common.Set("tier", tierVal)
	common.Set("expires_at", expiresVal)
	if !now.After(*expiresAt) {
		daysLeft := int64(expiresAt.Sub(now).Hours() / 24)
		out := merge(common)
		out.Set("state", "ok")
		out.Set("allowed", true)
		out.Set("reason", "")
		out.Set("in_grace", false)
		out.Set("days_left", daysLeft)
		var reminder any
		switch {
		case daysLeft <= 1:
			reminder = "1"
		case daysLeft <= 7:
			reminder = "7"
		case daysLeft <= 30:
			reminder = "30"
		}
		out.Set("reminder", reminder)
		return out
	}
	if !now.After(expiresAt.Add(time.Duration(graceDays) * 24 * time.Hour)) {
		out := merge(common)
		out.Set("state", "grace")
		out.Set("allowed", true)
		out.Set("reason", "")
		out.Set("in_grace", true)
		out.Set("days_left", int64(0))
		out.Set("reminder", "grace")
		return out
	}
	return merge(s.licenseBlocked("expired", common))
}

func pyStrFieldOf(o *PyObj, key string) string {
	v, has := o.Get(key)
	if !has {
		return ""
	}
	s, _ := v.(string)
	return s
}

// license 进程内 30 秒状态缓存（evaluate 的无 now 路径）。
var (
	licenseCacheMu  sync.Mutex
	licenseCacheAt  time.Time
	licenseCacheKey string
	licenseCacheVal *PyObj
)

func (s *Server) licenseEvaluate(ctx context.Context) *PyObj {
	if !licenseEnforced() {
		out := newPyObj()
		out.Set("enforced", false)
		out.Set("state", "disabled")
		out.Set("allowed", true)
		out.Set("reason", "")
		out.Set("in_grace", false)
		out.Set("tier", nil)
		out.Set("expires_at", nil)
		out.Set("days_left", nil)
		out.Set("reminder", nil)
		out.Set("server", licenseServerURL())
		out.Set("code", "")
		out.Set("domain", "")
		out.Set("last_checked_at", "")
		out.Set("last_result", "")
		return out
	}
	payload, _ := s.licenseLoadToken(ctx)
	payloadJSON := ""
	if payload != nil {
		payloadJSON = dumpPyJSONSorted(payload)
	}
	cacheKey := strings.Join([]string{
		s.licenseConfiguredCode(ctx), s.licenseConfiguredDomain(ctx),
		payloadJSON,
		s.cfg.GetString(ctx, "license_last_result", ""),
		s.cfg.GetString(ctx, "license_last_checked_at", ""),
	}, "\x00")
	licenseCacheMu.Lock()
	if licenseCacheVal != nil && licenseCacheKey == cacheKey &&
		time.Since(licenseCacheAt) < 30*time.Second {
		v := licenseCacheVal
		licenseCacheMu.Unlock()
		return v
	}
	licenseCacheMu.Unlock()
	value := s.licenseEvaluateFresh(ctx, time.Now().UTC())
	licenseCacheMu.Lock()
	licenseCacheAt = time.Now()
	licenseCacheKey = cacheKey
	licenseCacheVal = value
	licenseCacheMu.Unlock()
	return value
}

func licenseInvalidateCache() {
	licenseCacheMu.Lock()
	licenseCacheVal = nil
	licenseCacheKey = ""
	licenseCacheMu.Unlock()
}

func (s *Server) licenseAdminStatus(ctx context.Context) *PyObj {
	state := s.licenseEvaluate(ctx)
	enforcedVal, _ := state.Get("enforced")
	if enforced, _ := enforcedVal.(bool); !enforced {
		state.Set("code", s.licenseConfiguredCode(ctx))
		state.Set("domain", s.licenseConfiguredDomain(ctx))
		state.Set("last_checked_at", s.cfg.GetString(ctx, "license_last_checked_at", ""))
		state.Set("last_result", s.cfg.GetString(ctx, "license_last_result", ""))
	}
	return state
}

func (s *Server) licenseMaskedStatus(ctx context.Context) *PyObj {
	status := s.licenseAdminStatus(ctx)
	code := pyStrFieldOf(status, "code")
	if code != "" {
		status.Set("code", licenseCodeMask)
	} else {
		status.Set("code", "")
	}
	status.Set("license_code_set", code != "")
	return status
}

func (s *Server) licenseRecordCheck(ctx context.Context, now time.Time, result string) {
	_, _ = s.cfg.WriteValuesDesc(ctx, nil, map[string]string{
		"license_last_checked_at": licenseISO(now),
		"license_last_result":     result,
	}, nil)
	licenseInvalidateCache()
}

func (s *Server) licenseMachineFingerprint(ctx context.Context) string {
	existing := s.cfg.GetString(ctx, "license_fingerprint", "")
	if strings.TrimSpace(existing) != "" {
		return strings.TrimSpace(existing)
	}
	parts := []string{}
	for _, path := range []string{"/etc/machine-id", "/sys/class/dmi/id/product_uuid"} {
		if raw, err := os.ReadFile(path); err == nil {
			if v := strings.TrimSpace(string(raw)); v != "" {
				parts = append(parts, v)
			}
		}
	}
	if mac := nodeMAC(); mac != "" {
		parts = append(parts, mac)
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		parts = append(parts, host)
	}
	material := strings.Join(parts, "|")
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	fp := sha256Hex(material + "|" + hexEncode(salt))
	_, _ = s.cfg.WriteValuesDesc(ctx, nil,
		map[string]string{"license_fingerprint": fp},
		map[string]string{"license_fingerprint": "软件授权机器指纹哈希（首次生成后固定复用）"})
	return fp
}

// licenseRefresh 对齐 license_client.refresh（force 路径）。
func (s *Server) licenseRefresh(ctx context.Context, force bool) {
	now := time.Now().UTC()
	if !licenseEnforced() && !force {
		return
	}
	code := s.licenseConfiguredCode(ctx)
	domain := s.licenseConfiguredDomain(ctx)
	if code == "" {
		s.licenseRecordCheck(ctx, now, "no_code")
		return
	}
	if domain == "" {
		s.licenseRecordCheck(ctx, now, "no_domain")
		return
	}
	body := newPyObj()
	body.Set("code", code)
	body.Set("domain", domain)
	body.Set("machine_fp", s.licenseMachineFingerprint(ctx))
	body.Set("version", appVersionBiz())
	payload, _ := s.licenseLoadToken(ctx)
	action := "activate"
	if payload != nil {
		action = "verify"
	}
	target := strings.TrimRight(licenseServerURL(), "/") + "/api/v1/" + action
	status, data, err := licensePostJSON(ctx, target, body)
	if err != nil {
		s.licenseRecordCheck(ctx, now, "unreachable")
		return
	}
	okVal, _ := data.Get("ok")
	okBool, _ := okVal.(bool)
	licenseVal, hasLicense := data.Get("license")
	if status == 200 && okBool && hasLicense && licenseVal != nil {
		sig := pyStrFieldOf(data, "signature")
		tokenObj := newPyObj()
		tokenObj.Set("license", licenseVal)
		tokenObj.Set("signature", sig)
		_, _ = s.cfg.WriteValuesDesc(ctx, nil,
			map[string]string{"license_token": dumpPyJSON(tokenObj)},
			map[string]string{"license_token": "软件授权令牌缓存（服务端签名）"})
		s.licenseRecordCheck(ctx, now, "ok")
		return
	}
	reason := pyStrFieldOf(data, "reason")
	if reason == "" {
		reason = fmt.Sprintf("http_%d", status)
	}
	s.licenseRecordCheck(ctx, now, reason)
}

func licensePostJSON(ctx context.Context, target string, body *PyObj) (int, *PyObj, error) {
	raw := dumpPyJSON(body)
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
		target, strings.NewReader(raw))
	if err != nil {
		return 0, newPyObj(), err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, newPyObj(), err
	}
	defer resp.Body.Close()
	respRaw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	out := newPyObj()
	if v, perr := ParsePyJSON(respRaw); perr == nil {
		if o, isObj := v.(*PyObj); isObj {
			out = o
		}
	}
	return resp.StatusCode, out, nil
}

func (s *Server) hAdminLicenseStatus(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	writeJSON(w, http.StatusOK, s.licenseMaskedStatus(r.Context()))
}

func (s *Server) hAdminLicenseConfigPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		optStrField("code", -1), optStrField("domain", -1),
	})
	if !ok2 {
		return
	}
	ctx := r.Context()
	values := map[string]string{}
	if v := fields["code"]; v != nil {
		if sv, isStr := v.(string); isStr && strings.TrimSpace(sv) != licenseCodeMask {
			values["license_code"] = strings.ToUpper(strings.TrimSpace(sv))
		}
	}
	if v := fields["domain"]; v != nil {
		if sv, isStr := v.(string); isStr {
			values["license_domain"] = normalizeDomainBiz(sv)
		}
	}
	if len(values) > 0 {
		_, _ = s.cfg.WriteValuesDesc(ctx, nil, values, map[string]string{
			"license_code":   "软件授权码（管理端填，env AETRIX_LICENSE_CODE 兜底）",
			"license_domain": "软件授权绑定域名（管理端填，env AETRIX_LICENSE_DOMAIN 兜底）",
		})
		licenseInvalidateCache()
	}
	keys := make([]any, 0, len(values))
	sortedKeys := make([]string, 0, len(values))
	for k := range values {
		sortedKeys = append(sortedKeys, k)
	}
	sortStrings(sortedKeys)
	for _, k := range sortedKeys {
		keys = append(keys, k)
	}
	details := newPyObj()
	details.Set("keys", keys)
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "license_update_config",
		strPtr("system"), nil, details, strPtr(clientIP(r)))
	func() {
		defer func() { _ = recover() }()
		s.licenseRefresh(ctx, true)
	}()
	writeJSON(w, http.StatusOK, s.licenseMaskedStatus(ctx))
}

func (s *Server) hAdminLicenseVerify(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	func() {
		defer func() { _ = recover() }()
		s.licenseRefresh(ctx, true)
	}()
	s.auditSync(ctx, admin.ID, "license_verify_now", "system", nil,
		map[string]any{}, clientIP(r))
	writeJSON(w, http.StatusOK, s.licenseMaskedStatus(ctx))
}
