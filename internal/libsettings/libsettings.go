// Package libsettings 是「媒体库设置」（user_library_settings）的
// 跨服务共享实现：主题注册表、设置读取、片库主题分类与 canonical
// 排序口径只此一份，biz（设置读写端点与 home/sections）与
// readapi/proto（Emby Views 供数）共用，不许在各服务里另造一套。
package libsettings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ---- 主题注册表 ----

// Theme 是主题注册表条目（契约固定两套，顺序即出参顺序）。
type Theme struct {
	Key   string
	Title string
}

// Themes 是全部主题（顺序即设置端点的 themes 出参顺序）。
var Themes = []Theme{
	{Key: "film", Title: "影视"},
	{Key: "anime", Title: "动漫"},
}

// DefaultTheme 是缺省主题（无保存记录、或存量主题值非法时回落）。
const DefaultTheme = "film"

// AnimeTheme 是动漫主题的 key（分类结果取值之一）。
const AnimeTheme = "anime"

// ValidTheme 判断 key 是否在注册表内。
func ValidTheme(key string) bool {
	for _, t := range Themes {
		if t.Key == key {
			return true
		}
	}
	return false
}

// ---- 设置存储（读） ----

// Pref 是用户对单个集合（分区或片库）的显隐/排序设置，
// 落库 JSON 形态 {"<theme>": [Pref, ...]}。
type Pref struct {
	Key     string `json:"key"`
	Visible bool   `json:"visible"`
	Sort    int64  `json:"sort"`
}

// Settings 是 user_library_settings 一行的读出形态。
// Doc 只含用户保存过的主题；Found=false 表示无行（或表尚不存在）。
type Settings struct {
	DefaultTheme string
	Doc          map[string][]Pref
	Found        bool
}

// IsUndefinedTable 判断 err 是否为 PG 的 42P01（表不存在）。
func IsUndefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

// Load 读用户设置。无行、或表尚不存在（部署未建表时各供数面必须
// 照常工作）→ Found=false 且不报错。主题值非法时回落 DefaultTheme，
// Doc 解析失败时按空 Doc 处理（与 biz 原实现同口径）。
func Load(ctx context.Context, pool *pgxpool.Pool, userID int64) (*Settings, error) {
	st := &Settings{DefaultTheme: DefaultTheme, Doc: map[string][]Pref{}}
	var raw []byte
	err := pool.QueryRow(ctx,
		`SELECT default_theme, sections FROM user_library_settings
		 WHERE user_id = $1`, userID).Scan(&st.DefaultTheme, &raw)
	if err == pgx.ErrNoRows || IsUndefinedTable(err) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	st.Found = true
	if !ValidTheme(st.DefaultTheme) {
		st.DefaultTheme = DefaultTheme
	}
	if len(raw) > 0 {
		doc := map[string][]Pref{}
		if jerr := json.Unmarshal(raw, &doc); jerr == nil && doc != nil {
			st.Doc = doc
		}
	}
	return st, nil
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

// ---- 分区主题归属 ----

// genericSectionKeys 是与来源库无关的通用分区：最近更新的供数
// 跨全部 enabled 库，不绑定某个来源库，故两套主题都包含。
// （继续观看行由首页独立供数、不进设置清单，2026-12-15 盘点
// 删除：设置里的开关/排序对它从来没有消费者。）
var genericSectionKeys = map[string]bool{
	"recently_updated": true,
}

// SectionInTheme 判断分区（按 key）是否属于某主题：通用分区两套
// 主题都含，其余分区只归「影视」（主题定义即影视＝其余集合）。
// 分区表 emby_home_sections 没有来源库字段，推导只能到这一层；
// 将来若新增绑定来源库的分区，在此处一处扩展。
func SectionInTheme(key, theme string) bool {
	if genericSectionKeys[key] {
		return true
	}
	return theme == DefaultTheme
}

// ---- 片库 canonical 与主题分类 ----

// LibraryRef 是片库的最小引用（canonical 排序与主题分类的输入）。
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

// LibraryInTheme 判断片库是否属于某主题：片库恰属一主题，
// 分类结果（film / anime）与主题 key 相同即属于该主题。
func LibraryInTheme(classOf map[int64]string, lib LibraryRef, theme string) bool {
	return classOf[lib.ID] == theme
}

// ---- 片库主题分类（内容类型占比推导） ----

// 分类依据（真实数据推导，非库名猜测）：emby_libraries 没有任何
// 标记动漫类的字段（collection_type 只有 movies/tvshows、kind
// 只有 local/dynamic、cms_area_bucket 全空——2026-12-04 生产实查）。
// 唯一可推导的是内容本身：库内 movie/series 条目挂「动画」类型
// facet（emby_item_facets kind='genre'，TMDB Animation 的中英
// 写法）的占比。生产实测：动漫库 67%、动画电影库 77%，其余
// 本地库 ≤8%，动态库（当前代成员口径）9%–33%，阈值 50% 两侧
// 余量都很大。
var animeGenreValues = []string{"动画", "Animation", "Anime"}

// AnimeShareThreshold 是判动漫类的动画类型占比阈值（含界）。
const AnimeShareThreshold = 0.5

// classifierTTL 是分类结果的进程内缓存时长：占比随刮削缓慢
// 变化，10 分钟一刷足够（与 readapi 既有进程内缓存同量级）。
const classifierTTL = 10 * time.Minute

// Classifier 是片库主题分类器（零值可用，进程内缓存）。
// 分类是全库聚合（贵），Views 与设置端点高频调用，必须走缓存；
// 缓存只按库 id 存结论，新库未覆盖时触发一次重算。
type Classifier struct {
	mu        sync.Mutex
	cache     map[int64]string
	fetchedAt time.Time
}

// Themes 返回 libs 中每个库的主题分类（map[库 id]主题 key）。
// virtual 库没有自有内容、推导不出 → 归影视（DefaultTheme）。
// facets/动态成员表不存在（42P01）时对应来源按零条目计（归
// 影视），其余错误原样返回，调用方自行决定降级。
func (c *Classifier) Themes(ctx context.Context, pool *pgxpool.Pool, libs []LibraryRef) (map[int64]string, error) {
	out := make(map[int64]string, len(libs))
	var need []LibraryRef
	c.mu.Lock()
	fresh := c.cache != nil && time.Since(c.fetchedAt) < classifierTTL
	for _, lib := range libs {
		if lib.IsVirtual {
			out[lib.ID] = DefaultTheme
			continue
		}
		if fresh {
			if v, ok := c.cache[lib.ID]; ok {
				out[lib.ID] = v
				continue
			}
		}
		need = append(need, lib)
	}
	c.mu.Unlock()
	if len(need) == 0 {
		return out, nil
	}
	computed, err := classifyLibraries(ctx, pool, need)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.cache == nil {
		c.cache = map[int64]string{}
	}
	for id, theme := range computed {
		c.cache[id] = theme
		out[id] = theme
	}
	c.fetchedAt = time.Now()
	c.mu.Unlock()
	return out, nil
}

// classifyLibraries 对一批库现算分类：本地库按自有条目、动态库
// 按当前代成员条目，分别聚合动画类型占比。
func classifyLibraries(ctx context.Context, pool *pgxpool.Pool, libs []LibraryRef) (map[int64]string, error) {
	out := make(map[int64]string, len(libs))
	var localIDs, dynamicIDs []int64
	for _, lib := range libs {
		if lib.IsVirtual {
			out[lib.ID] = DefaultTheme
		} else if lib.Kind == "dynamic" {
			dynamicIDs = append(dynamicIDs, lib.ID)
		} else {
			localIDs = append(localIDs, lib.ID)
		}
	}
	if len(localIDs) > 0 {
		shares, err := animeShares(ctx, pool, localShareSQL, localIDs)
		if err != nil {
			return nil, err
		}
		for _, id := range localIDs {
			out[id] = themeByShare(shares[id])
		}
	}
	if len(dynamicIDs) > 0 {
		shares, err := animeShares(ctx, pool, dynamicShareSQL, dynamicIDs)
		if err != nil {
			return nil, err
		}
		for _, id := range dynamicIDs {
			out[id] = themeByShare(shares[id])
		}
	}
	return out, nil
}

func themeByShare(share float64) string {
	if share >= AnimeShareThreshold {
		return AnimeTheme
	}
	return DefaultTheme
}

// animeShares 跑一条聚合 SQL 返回 map[库 id]动画占比（无条目
// 的库不出现在结果里，占比按 0 计）。42P01（表不存在）→ 空结果。
func animeShares(ctx context.Context, pool *pgxpool.Pool, sql string, ids []int64) (map[int64]float64, error) {
	rows, err := pool.Query(ctx, sql, ids, animeGenreValues)
	if err != nil {
		if IsUndefinedTable(err) {
			return map[int64]float64{}, nil
		}
		return nil, fmt.Errorf("libsettings classify: %w", err)
	}
	defer rows.Close()
	out := map[int64]float64{}
	for rows.Next() {
		var id, total, anime int64
		if err := rows.Scan(&id, &total, &anime); err != nil {
			return nil, err
		}
		if total > 0 {
			out[id] = float64(anime) / float64(total)
		}
	}
	return out, rows.Err()
}

// localShareSQL：本地库自有条目（movie/series、未软删）的
// 动画类型占比。DISTINCT 计数避免一条目多 facet 重复计。
const localShareSQL = `
SELECT i.library_id,
	COUNT(DISTINCT i.id),
	COUNT(DISTINCT i.id) FILTER (WHERE f.value = ANY($2))
FROM emby_items i
LEFT JOIN emby_item_facets f
	ON f.item_id = i.id AND f.kind = 'genre'
WHERE i.library_id = ANY($1)
	AND i.item_type IN ('movie', 'series')
	AND i.deleted_at IS NULL
GROUP BY i.library_id`

// dynamicShareSQL：动态库当前代成员条目的动画类型占比。
const dynamicShareSQL = `
SELECT d.library_id,
	COUNT(DISTINCT d.item_id),
	COUNT(DISTINCT d.item_id) FILTER (WHERE f.value = ANY($2))
FROM emby_dynamic_library_items d
JOIN emby_items i ON i.id = d.item_id
LEFT JOIN emby_item_facets f
	ON f.item_id = i.id AND f.kind = 'genre'
WHERE d.library_id = ANY($1)
	AND d.generation = (
		SELECT MAX(generation) FROM emby_dynamic_library_items g
		WHERE g.library_id = d.library_id)
	AND i.deleted_at IS NULL
GROUP BY d.library_id`
