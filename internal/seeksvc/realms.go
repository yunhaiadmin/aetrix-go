package seeksvc

// realms.serialize / 线路（server_realm_lines）序列化与
// line_quota.line_view 的移植（overview 的 realms 载荷用）。

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// lineRow 是 server_realm_lines 的行面。
type lineRow struct {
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

const lineCols = `id, realm_id, name, url, category, quota_bytes,
	usage_offset_bytes, period_started_at, sort_order, is_active`

func scanLine(row interface{ Scan(dest ...any) error }) (*lineRow, error) {
	l := &lineRow{}
	var name, urlv, cat *string
	var quota, offset, sortOrder *int64
	var active *bool
	err := row.Scan(&l.ID, &l.RealmID, &name, &urlv, &cat, &quota,
		&offset, &l.PeriodStartedAt, &sortOrder, &active)
	if err != nil {
		return nil, err
	}
	l.Name = strOr(name, "")
	l.URL = strOr(urlv, "")
	l.Category = strOr(cat, "")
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

// listLines 对齐 realms.list_lines。
func (s *Service) listLines(ctx context.Context, q Querier, realmID int64, includeInactive bool) ([]*lineRow, error) {
	sql := `SELECT ` + lineCols + ` FROM server_realm_lines WHERE realm_id = $1`
	if !includeInactive {
		sql += ` AND is_active = true`
	}
	sql += ` ORDER BY sort_order, id`
	rows, err := q.Query(ctx, sql, realmID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*lineRow
	for rows.Next() {
		l, err := scanLine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// hostKeyOfURL 对齐 line_quota.host_key_of_url。
func hostKeyOfURL(raw string) string {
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

// isPlaceholderURL 对齐 realms.is_placeholder_url。
func isPlaceholderURL(raw string) bool {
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

// quotaView 对齐 line_quota.quota_view（用量直查 SUM，不走 TTL 缓存）。
func (s *Service) quotaView(ctx context.Context, q Querier, line *lineRow) (*Obj, error) {
	quota := line.QuotaBytes
	if quota < 0 {
		quota = 0
	}
	var total int64
	err := q.QueryRow(ctx,
		`SELECT COALESCE(SUM(relay_bytes + local_bytes), 0)
		 FROM line_traffic_usage_daily WHERE line_id = $1`, line.ID).Scan(&total)
	if err != nil {
		return nil, err
	}
	used := total - line.UsageOffsetBytes
	if used < 0 {
		used = 0
	}
	var remaining any
	if quota > 0 {
		r := quota - used
		if r < 0 {
			r = 0
		}
		remaining = r
	}
	return NewObj().
		Set("quota_bytes", quota).
		Set("used_bytes", used).
		Set("remaining_bytes", remaining).
		Set("exhausted", quota > 0 && used >= quota).
		Set("period_started_at", pyISO(line.PeriodStartedAt)), nil
}

// lineView 对齐 line_quota.line_view。
func (s *Service) lineView(ctx context.Context, q Querier, line *lineRow, isPrimary bool) (*Obj, error) {
	category := strings.TrimSpace(line.Category)
	if category == "" {
		category = "国际线路"
	}
	traffic, err := s.quotaView(ctx, q, line)
	if err != nil {
		return nil, err
	}
	return NewObj().
		Set("id", line.ID).
		Set("realm_id", line.RealmID).
		Set("category", category).
		Set("name", line.Name).
		Set("url", line.URL).
		Set("host", hostKeyOfURL(line.URL)).
		Set("is_primary", isPrimary).
		Set("is_active", line.IsActive).
		Set("sort_order", line.SortOrder).
		Set("traffic", traffic), nil
}

// ensureRealmLines 对齐 realms.ensure_realm_lines（读时写：无任何
// 线路时按对外地址生成主线路并独立提交）。
func (s *Service) ensureRealmLines(ctx context.Context, realm *RealmRow) ([]*lineRow, error) {
	pool := s.deps.Pool
	lines, err := s.listLines(ctx, pool, realm.ID, true)
	if err != nil {
		return nil, err
	}
	if len(lines) > 0 {
		return lines, nil
	}
	publicURL, err := s.realmPublicURL(ctx, pool, &realm.ID)
	if err != nil {
		return nil, err
	}
	if publicURL == "" {
		return lines, nil
	}
	if isPlaceholderURL(publicURL) {
		s.deps.Log.Error("占位配置：服的对外地址是模板占位地址，拒绝生成播放线路",
			"realm", realm.ID, "url", publicURL)
		return lines, nil
	}
	var id int64
	err = pool.QueryRow(ctx,
		`INSERT INTO server_realm_lines (realm_id, name, url, sort_order, category, is_active, created_at, updated_at)
		 VALUES ($1, '主线路', $2, 0, '国际线路', true, $3, $3) RETURNING id`,
		realm.ID, publicURL, wallNow()).Scan(&id)
	if err != nil {
		return nil, err
	}
	return s.listLines(ctx, pool, realm.ID, true)
}

// serializeLines 对齐 realms.serialize_lines。
func (s *Service) serializeLines(ctx context.Context, realm *RealmRow) ([]any, error) {
	lines, err := s.ensureRealmLines(ctx, realm)
	if err != nil {
		return nil, err
	}
	var primaryID *int64
	active, err := s.listLines(ctx, s.deps.Pool, realm.ID, false)
	if err != nil {
		return nil, err
	}
	if len(active) > 0 {
		primaryID = &active[0].ID
	}
	out := make([]any, 0, len(lines))
	for _, line := range lines {
		view, err := s.lineView(ctx, s.deps.Pool, line, primaryID != nil && line.ID == *primaryID)
		if err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	return out, nil
}

// nodesOfRealm 对齐 realms.nodes_of_realm（realm 内 kind=ea 按 id）。
func (s *Service) nodesOfRealm(ctx context.Context, q Querier, realmID int64) ([]*ServerRow, error) {
	rows, err := q.Query(ctx,
		`SELECT `+serverCols+` FROM remote_servers
		 WHERE realm_id = $1 AND kind = 'ea' ORDER BY id`, realmID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ServerRow
	for rows.Next() {
		r, err := scanServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SerializeRealm 对齐 realms.serialize（with_stats=False 形态；
// S3 消费面只需无 stats 版）。
func (s *Service) SerializeRealm(ctx context.Context, q Querier, realm *RealmRow) (*Obj, error) {
	legacy, err := s.legacyRealmID(ctx, q)
	if err != nil {
		return nil, err
	}
	lines, err := s.serializeLines(ctx, realm)
	if err != nil {
		return nil, err
	}
	publicURL, err := s.realmPublicURL(ctx, q, &realm.ID)
	if err != nil {
		return nil, err
	}
	nodes, err := s.nodesOfRealm(ctx, q, realm.ID)
	if err != nil {
		return nil, err
	}
	nodeObjs := make([]any, 0, len(nodes))
	for _, n := range nodes {
		nodeObjs = append(nodeObjs, NewObj().
			Set("id", n.ID).
			Set("name", n.Name).
			Set("url", n.URL).
			Set("node_key", n.NodeKey).
			Set("is_enabled", n.IsEnabled).
			Set("is_active", n.IsActive).
			Set("online", n.LastCheckOK != nil && *n.LastCheckOK).
			Set("last_checked_at", pyISO(n.LastCheckedAt)).
			Set("last_check_message", n.LastCheckMessage))
	}
	return NewObj().
		Set("id", realm.ID).
		Set("name", realm.Name).
		Set("slug", realm.Slug).
		Set("url", realm.URL).
		Set("description", realm.Description).
		Set("allow_download", boolOrNil(realm.AllowDownload)).
		Set("lines", lines).
		Set("is_active", realm.IsActive).
		Set("sort_order", realm.SortOrder).
		Set("is_default", legacy != nil && realm.ID == *legacy).
		Set("public_url", publicURL).
		Set("nodes", nodeObjs).
		Set("created_at", pyISO(realm.CreatedAt)), nil
}

var _ = pgx.ErrNoRows
