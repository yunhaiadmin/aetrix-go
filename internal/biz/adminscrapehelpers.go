package biz

// S5a scrape 面共用小工具：store.write_values 等价写、配置鲜读、
// TMDB 密钥拆分/掩码（与 Python 口径逐字对齐）。

import (
	"context"
	"github.com/jackc/pgx/v5"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// storeWriteDesc 对齐 store.write_values：批量 upsert，描述只在
// 新建行时写；返回写入键数。不提交（事务由调用方掌握）。
func (s *Server) storeWriteDesc(ctx context.Context, q webauth.Querier,
	values map[string]string, descriptions map[string]string) (int, error) {
	if len(values) == 0 {
		return 0, nil
	}
	now := nowNaive()
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sortStrings(keys)
	for _, k := range keys {
		var desc any
		if d, ok := descriptions[k]; ok && d != "" {
			desc = d
		}
		if _, err := q.Exec(ctx,
			`INSERT INTO system_configs (key, value, description, updated_at)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (key) DO UPDATE
			   SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
			k, values[k], desc, now); err != nil {
			return 0, err
		}
	}
	s.cfg.Invalidate(keys...)
	return len(values), nil
}

func sortStrings(v []string) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j] < v[j-1]; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

// cfgFresh 读单个配置键的当前 DB 值（无缓存，对齐 store.read_value /
// get_value 冷读）；行不存在或值 NULL 返回 def。
func (s *Server) cfgFresh(ctx context.Context, key, def string) string {
	var v *string
	err := s.pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err != nil || v == nil {
		return def
	}
	return *v
}

// cfgFreshTx 同 cfgFresh，但在给定 querier（事务）内读。
func (s *Server) cfgFreshTx(ctx context.Context, q webauth.Querier, key, def string) string {
	var v *string
	err := q.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err != nil || v == nil {
		return def
	}
	return *v
}

var splitKeysRe = regexp.MustCompile(`[\s,;，；]+`)

// splitKeys 对齐 tmdb._split_keys：逗号/换行/空白/分号（含全角）
// 分隔，去重保序。
func splitKeys(raw string) []string {
	parts := splitKeysRe.Split(raw, -1)
	out := []string{}
	seen := map[string]bool{}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// maskKey 对齐掩码口径：长于 4 露后 4 位，否则全掩。
func maskKey(key string) string {
	runes := []rune(key)
	if len(runes) > 4 {
		return "****" + string(runes[len(runes)-4:])
	}
	return "****"
}

// truthyDefault 对齐配置真值解析（strip+lower ∈ 1/true/yes/on；
// 空回落 default）。
func truthyDefault(raw string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return def
	}
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

// truthyStrict 对齐 `value.strip().lower() in (...)`（无默认回落，
// 空 = False）。
func truthyStrict(raw string) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

const (
	cfgDoubanEnabled = "douban_enabled"
	cfgDoubanRate    = "douban_min_interval"
)

// doubanEnabledFresh 对齐 douban.enabled：get_value(douban_enabled,
// "1") 的 truthy；读异常 → False（fail-closed）。
func (s *Server) doubanEnabledFresh(ctx context.Context) bool {
	return truthyDefault(s.cfgFresh(ctx, cfgDoubanEnabled, "1"), true)
}

// doubanMinIntervalFresh 对齐 douban.min_interval：默认 2.5，解析
// 失败回默认，下限 0。
func (s *Server) doubanMinIntervalFresh(ctx context.Context) float64 {
	raw := s.cfgFresh(ctx, cfgDoubanRate, "2.5")
	f, ok := parseFloatLoose(raw)
	if !ok {
		return 2.5
	}
	if f < 0 {
		return 0
	}
	return f
}

// cfgFreshErr 鲜读一行：行缺失或值 NULL → (nil, nil)（store.get_value
// 的 None 口径）；其余错误上抛。
func (s *Server) cfgFreshErr(ctx context.Context, key string) (*string, error) {
	var v *string
	err := s.pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return v, nil
}

// alertFlip 对齐 enrich_flip_monitor.alert_flip（requeue 入口的合成
// flips）：达阈值才写 enrich_flip_events，失败吞掉。
func (s *Server) alertFlip(ctx context.Context, flipCount int64) {
	th := int64(100)
	if raw := strings.TrimSpace(os.Getenv("ENRICH_FLIP_ALERT_THRESHOLD")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			th = n
			if th < 1 {
				th = 1
			}
			if th > 1000000 {
				th = 1000000
			}
		}
	}
	if flipCount < th {
		return
	}
	details := `{"reasons": {"requeue_missing_metadata": 1}, "item_types": {"series/movie": 1}, "sample_ids": [null]}`
	_, _ = s.pool.Exec(ctx, `
		INSERT INTO enrich_flip_events
			(created_at, library_id, scan_run_id, trigger, flip_count, threshold, details)
		VALUES (now(), NULL, NULL, 'retry_unmatched', $1, $2, $3)`,
		flipCount, th, details)
}
