package metasources

import (
	"encoding/json"
	"strconv"
	"strings"
)

// 快照构建：复刻 metasources/config.py 的 read_config 主干（顺序、
// 开关、密钥、总开关、中文优先）。配置读取统一走注入的 getter
// （store.get_value 的 Go 形态），刮削时只读快照不查库。

const (
	ConfigEnabled      = "meta_sources_enabled"
	ConfigPreferCN     = "meta_sources_prefer_chinese"
	ConfigOrder        = "meta_sources_order"
	configSourceKeys   = "meta_source_keys_%s"
	configSourceRate   = "meta_source_rate_%s"
	configSourceSwitch = "meta_source_enabled_%s"
	tmdbKeysConfigKey  = "tmdb_api_keys"
	defaultRate        = 1.0
)

// ConfigFunc 读配置键（缺失返回 def）。
type ConfigFunc func(key, def string) string

func truthy(raw string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return def
	}
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

// SplitKeys 多 key 切分（tmdb._split_keys）：逗号/换行/空白分隔，去重保序。
func SplitKeys(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '，' || r == '；' ||
			r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	seen := map[string]bool{}
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func parseOrder(raw string, known []string) []string {
	var want []string
	if strings.TrimSpace(raw) != "" {
		var arr []string
		if err := json.Unmarshal([]byte(raw), &arr); err == nil {
			want = arr
		}
	}
	knownSet := map[string]bool{}
	for _, id := range known {
		knownSet[id] = true
	}
	var seen []string
	seenSet := map[string]bool{}
	for _, id := range want {
		if knownSet[id] && !seenSet[id] {
			seenSet[id] = true
			seen = append(seen, id)
		}
	}
	for _, id := range DefaultOrder {
		if knownSet[id] && !seenSet[id] {
			seenSet[id] = true
			seen = append(seen, id)
		}
	}
	return seen
}

func rateValue(raw string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || v < 0 {
		return defaultRate
	}
	return v
}

// SnapshotFromConfig 把配置读成快照（read_config）。specs 决定已知
// 源集合与静态属性；douban 的 rate 在 Python 侧取豆瓣自己的最小
// 间隔键，这里同样从 meta_source_rate_douban 读不到时回退默认——
// rate 只喂每次新建的 RateGate（引擎路径恒不等），不影响行为，
// S2 接线时以豆瓣客户端 MinInterval 为准覆盖。
func SnapshotFromConfig(cfg ConfigFunc, specs []*SourceSpec) *Snapshot {
	get := func(key, def string) string {
		if cfg == nil {
			return def
		}
		return cfg(key, def)
	}
	known := make([]string, 0, len(specs))
	byID := map[string]*SourceSpec{}
	for _, s := range specs {
		known = append(known, s.ID)
		byID[s.ID] = s
	}
	order := parseOrder(get(ConfigOrder, ""), known)
	var sources []SourceConfig
	for _, id := range order {
		spec := byID[id]
		var keys []string
		if id == "tmdb" {
			keys = SplitKeys(get(tmdbKeysConfigKey, ""))
		} else {
			keys = SplitKeys(get(sprintf(configSourceKeys, id), ""))
		}
		sources = append(sources, SourceConfig{
			ID:          id,
			Label:       spec.Label,
			Enabled:     truthy(get(sprintf(configSourceSwitch, id), ""), true),
			RequiresKey: spec.RequiresKey,
			Lang:        spec.Lang,
			Keys:        keys,
			Rate:        rateValue(get(sprintf(configSourceRate, id), "")),
			KeyStorage:  spec.KeyStorage,
		})
	}
	return &Snapshot{
		Enabled:       truthy(get(ConfigEnabled, ""), true),
		PreferChinese: truthy(get(ConfigPreferCN, ""), true),
		Sources:       sources,
	}
}

func sprintf(format, id string) string {
	return strings.Replace(format, "%s", id, 1)
}
