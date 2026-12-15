// Package libsettings 是「媒体库设置」（user_library_settings）的
// 跨服务共享实现：设置读取与 canonical 排序口径只此一份，biz
// （设置读写端点与 home/sections）与 readapi/proto（Emby Views
// 供数）共用，不许在各服务里另造一套。
//
// 2026-12-15 用户拍板删「默认主题」（影视/动漫）：首页恒全库
// 呈现，设置只剩集合显隐/排序一份扁平清单。存量文档的旧形态
// {"<theme>": [Pref, ...]} 读时合并（见 Load），下次保存自然
// 写成扁平数组；default_theme 列不再读写（存量列留置无害）。
package libsettings

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ---- 设置存储（读） ----

// Pref 是用户对单个集合（分区或片库）的显隐/排序设置。
// 落库 JSON 形态为扁平数组 [Pref, ...]。
type Pref struct {
	Key     string `json:"key"`
	Visible bool   `json:"visible"`
	Sort    int64  `json:"sort"`
}

// Settings 是 user_library_settings 一行的读出形态。
// Found=false 表示无行（或表尚不存在）。
type Settings struct {
	Prefs []Pref
	Found bool
}

// IsUndefinedTable 判断 err 是否为 PG 的 42P01（表不存在）。
func IsUndefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

// Load 读用户设置。无行、或表尚不存在（部署未建表时各供数面必须
// 照常工作）→ Found=false 且不报错。sections 解析失败时按空
// 清单处理（与 biz 原实现同口径）。
//
// 存量旧形态 {"film": [...], "anime": [...]}（默认主题时期的
// 分主题清单）合并读入：片库在旧口径下恰属一主题，两份清单的
// 片库条目天然不重叠、直接并集；通用分区（recently_updated）
// 两份都有时以用户当时的 default_theme 那份为准（那是他实际
// 看到的呈现），其余 key 同理按此优先级去重。
func Load(ctx context.Context, pool *pgxpool.Pool, userID int64) (*Settings, error) {
	st := &Settings{}
	var defaultTheme string
	var raw []byte
	err := pool.QueryRow(ctx,
		`SELECT default_theme, sections FROM user_library_settings
		 WHERE user_id = $1`, userID).Scan(&defaultTheme, &raw)
	if err == pgx.ErrNoRows || IsUndefinedTable(err) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	st.Found = true
	st.Prefs = parseSections(raw, defaultTheme)
	return st, nil
}

// parseSections 解析 sections 列：新形态扁平数组直读；旧形态
// 分主题对象按 defaultTheme 优先合并去重。无法解析 → 空清单。
func parseSections(raw []byte, defaultTheme string) []Pref {
	if len(raw) == 0 {
		return nil
	}
	var flat []Pref
	if err := json.Unmarshal(raw, &flat); err == nil {
		return flat
	}
	var doc map[string][]Pref
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return nil
	}
	// 合并顺序：非默认主题先入、默认主题后入覆盖同 key，
	// 保证用户实际看到的那份偏好胜出；输出保持首见顺序。
	merged := []Pref{}
	pos := map[string]int{}
	add := func(prefs []Pref) {
		for _, p := range prefs {
			if i, ok := pos[p.Key]; ok {
				merged[i] = p
				continue
			}
			pos[p.Key] = len(merged)
			merged = append(merged, p)
		}
	}
	keys := make([]string, 0, len(doc))
	for k := range doc {
		if k != defaultTheme {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		add(doc[k])
	}
	add(doc[defaultTheme])
	return merged
}

// EffectivePref 取某 key 在 prefs 中的有效显隐/排序：有设置用
// 设置的，没有则默认全显、sort = 调用方给的默认序。
func EffectivePref(prefs []Pref, key string, defaultSort int64) (bool, int64) {
	for _, p := range prefs {
		if p.Key == key {
			return p.Visible, p.Sort
		}
	}
	return true, defaultSort
}

// ---- 片库 canonical ----

// LibraryRef 是片库的最小引用（canonical 排序的输入）。
type LibraryRef struct {
	ID        int64
	Name      string
	Kind      string // emby_libraries.kind：local / dynamic / …
	IsVirtual bool
	SortOrder int64
}

// LibraryKey 是片库在设置清单中的 key（"library:<id>"）。
func LibraryKey(id int64) string {
	return "library:" + strconv.FormatInt(id, 10)
}

// ParseLibraryKey 解析 "library:<id>"，非片库 key 返回 ok=false。
func ParseLibraryKey(key string) (int64, bool) {
	rest, ok := strings.CutPrefix(key, "library:")
	if !ok || rest == "" {
		return 0, false
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// SortCanonical 按默认序（原 readapi Views 库设序）就地排序：任一库
// sort_order 非零才排；排序键 =（sort_order 为零者殿后、
// sort_order、id）。全零时保持入参顺序（与 Views 现行为一致）。
// biz 设置清单与 readapi Views 共用这一口径，保证设置页的默认序
// 与首页默认呈现序一致。
func SortCanonical(libs []LibraryRef) {
	anyOrder := false
	for _, lib := range libs {
		if lib.SortOrder != 0 {
			anyOrder = true
			break
		}
	}
	if !anyOrder {
		return
	}
	sort.SliceStable(libs, func(i, j int) bool {
		ki := sortKey(libs[i])
		kj := sortKey(libs[j])
		if ki[0] != kj[0] {
			return ki[0] < kj[0]
		}
		if ki[1] != kj[1] {
			return ki[1] < kj[1]
		}
		return ki[2] < kj[2]
	})
}

func sortKey(lib LibraryRef) [3]int64 {
	if lib.SortOrder != 0 {
		return [3]int64{0, lib.SortOrder, lib.ID}
	}
	return [3]int64{1, 0, lib.ID}
}
