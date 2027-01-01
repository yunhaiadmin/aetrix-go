package coverrotation

import (
	"context"
	"errors"
	"os"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// coverFingerprintColumnDDL 是 hero 指纹列的幂等建列语句（与
// deploy/migrations/20261229_cover_hero_fingerprint.sql 逐字一致）。
const coverFingerprintColumnDDL = `ALTER TABLE emby_libraries
	ADD COLUMN IF NOT EXISTS cover_hero_fingerprint text`

// EnsureSchema 幂等建 coverrotation 需要的列（emby_libraries.
// cover_hero_fingerprint）。worker 启动时调用一次（cmd/worker/main.go
// 与 itemproj.EnsureIndexes 同位置）；dbx.EnsureColumns 先查系统目录、
// 列已存在则不执行 DDL（不取表锁），缺失才跑带 IF NOT EXISTS 的
// ALTER。失败由调用方只记日志不挡启动。
func EnsureSchema(ctx context.Context, q dbx.Querier) error {
	_, err := dbx.EnsureColumns(ctx, q, "emby_libraries",
		[]string{"cover_hero_fingerprint"}, coverFingerprintColumnDDL)
	return err
}

// PgStore 是 Store 的 PG 实现。
type PgStore struct {
	pool *pgxpool.Pool
	sys  *workers.SysConfig
}

// NewPgStore 建 PG 存储。
func NewPgStore(pool *pgxpool.Pool) *PgStore {
	return &PgStore{pool: pool, sys: workers.NewSysConfig(pool)}
}

// LastRunDate 读上次运行日期（行不存在/空值 → ""）。
func (s *PgStore) LastRunDate(ctx context.Context) (string, error) {
	v, err := s.sys.Get(ctx, LastRunKey, "")
	if err != nil {
		return "", err
	}
	return v, nil
}

// SetLastRunDate 写上次运行日期。
func (s *PgStore) SetLastRunDate(ctx context.Context, day string) error {
	return s.sys.Set(ctx, LastRunKey, day, "")
}

const libraryCols = `id, guid, name, collection_type, kind,
	cover_path, cover_template, cover_title, cover_subtitle,
	cover_source, cover_refresh_mode, COALESCE(cover_auto_regen,false),
	cover_hero_fingerprint`

func scanLibrary(row pgx.Row) (*Library, error) {
	var lib Library
	err := row.Scan(&lib.ID, &lib.GUID, &lib.Name, &lib.CollectionType,
		&lib.Kind, &lib.CoverPath, &lib.CoverTemplate, &lib.CoverTitle,
		&lib.CoverSubtitle, &lib.CoverSource, &lib.CoverRefreshMode,
		&lib.CoverAutoRegen, &lib.CoverHeroFingerprint)
	if err != nil {
		return nil, err
	}
	return &lib, nil
}

// ListLibraries 按 id 升序读全部库（与 Python run_daily_rotation 的
// order_by(Library.id).all() 一致）。
func (s *PgStore) ListLibraries(ctx context.Context) ([]Library, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+libraryCols+` FROM emby_libraries ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Library
	for rows.Next() {
		lib, err := scanLibrary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *lib)
	}
	return out, rows.Err()
}

// GetLibrary 按 id 读一个库；不存在返回 (nil, nil)。
func (s *PgStore) GetLibrary(ctx context.Context, id int64) (*Library, error) {
	lib, err := scanLibrary(s.pool.QueryRow(ctx,
		`SELECT `+libraryCols+` FROM emby_libraries WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return lib, nil
}

// usableSource 复刻 library_cover_render._usable_source：http(s) →
// 远程（留给出图阶段下载）；本地路径文件在才可用。
func usableSource(v *string) (string, bool) {
	if v == nil || *v == "" {
		return "", false
	}
	text := *v
	if len(text) >= 7 && (text[:7] == "http://" || (len(text) >= 8 && text[:8] == "https://")) {
		return text, true
	}
	if fi, err := os.Stat(text); err == nil && fi.Mode().IsRegular() {
		return text, true
	}
	return "", false
}

// scanHeroCandidates 是选图的共用筛法：逐行按候选列顺序取第一个可用
// 来源，凑满 limit 即停（与 Python pick_* 的逐行 break 口径一致）。
// 查询多取的是 (id, 首选列, 备选列)；返回带条目 id 的候选供同轮去重
// 与 hero 指纹使用。
func scanHeroCandidates(rows pgx.Rows, kind string, limit int) ([]HeroCandidate, error) {
	defer rows.Close()
	var picked []HeroCandidate
	for rows.Next() {
		var id int64
		var first, second *string
		if err := rows.Scan(&id, &first, &second); err != nil {
			continue
		}
		for _, cand := range []*string{first, second} {
			if src, ok := usableSource(cand); ok {
				picked = append(picked, HeroCandidate{ItemID: id, Kind: kind, Source: src})
				break
			}
		}
		if len(picked) >= limit {
			break
		}
	}
	return picked, rows.Err()
}

// PickPosterCandidates 取该库海报候选（带条目 id）：动态库走成员
// 快照（当前代＋rank 序），静态库按 last_scraped_at 倒序。limit 是
// 目标张数；查询多取 max(limit*4, 20) 行再筛（Python 同口径）。
// 静态库 last_scraped_at / 动态库 rank 并列时按 id ASC 二级排序兜底，
// 消除同权值行的输出顺序抖动（hero 候选顺序/指纹跟着抖）。
func (s *PgStore) PickPosterCandidates(ctx context.Context, lib Library, limit int) ([]HeroCandidate, error) {
	if limit <= 0 {
		limit = 1
	}
	fetch := limit * 4
	if fetch < 20 {
		fetch = 20
	}
	var rows pgx.Rows
	var err error
	if strVal(lib.Kind) == "dynamic" {
		gen, ok, gerr := s.currentDynamicGeneration(ctx, lib.ID)
		if gerr != nil || !ok {
			return nil, gerr
		}
		rows, err = s.pool.Query(ctx, `
			SELECT i.id, i.poster_path, i.primary_image_url
			FROM emby_dynamic_library_items d
			JOIN emby_items i ON i.id = d.item_id
			WHERE d.library_id = $1 AND d.generation = $2
			ORDER BY d.rank ASC, i.id ASC LIMIT $3`, lib.ID, gen, fetch)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT id, poster_path, primary_image_url
			FROM emby_items
			WHERE library_id = $1 AND last_scraped_at IS NOT NULL
			  AND (poster_path IS NOT NULL OR primary_image_url IS NOT NULL)
			ORDER BY last_scraped_at DESC, id ASC LIMIT $2`, lib.ID, fetch)
	}
	if err != nil {
		return nil, err
	}
	return scanHeroCandidates(rows, HeroKindPoster, limit)
}

// PickPosters 取海报来源（顺序与 PickPosterCandidates 一致）。
func (s *PgStore) PickPosters(ctx context.Context, lib Library, limit int) ([]string, error) {
	cands, err := s.PickPosterCandidates(ctx, lib, limit)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.Source)
	}
	return out, nil
}

// backdropCandidateWindow 是旧 PickBackdrop 的候选窗口（原 LIMIT 20
// 口径不变）；轮换路径用 heroCandidatesPerLib 更大的窗口给同轮跨库
// 去重留顺延余地。
const backdropCandidateWindow = 20

// PickBackdropCandidates 取该库横图候选（带条目 id）：动态库按成员
// rank 序，静态库按 last_scraped_at 倒序；poster/backdrop 两列口径与
// Python pick_recent_backdrop / pick_dynamic_library_backdrop 一致。
// 同样以 id ASC 作二级排序，消除并列权值时 PickBackdrop / hero 首选的抖动。
func (s *PgStore) PickBackdropCandidates(ctx context.Context, lib Library, limit int) ([]HeroCandidate, error) {
	if limit <= 0 {
		limit = backdropCandidateWindow
	}
	var rows pgx.Rows
	var err error
	if strVal(lib.Kind) == "dynamic" {
		gen, ok, gerr := s.currentDynamicGeneration(ctx, lib.ID)
		if gerr != nil || !ok {
			return nil, gerr
		}
		rows, err = s.pool.Query(ctx, `
			SELECT i.id, i.backdrop_path, i.backdrop_image_url
			FROM emby_dynamic_library_items d
			JOIN emby_items i ON i.id = d.item_id
			WHERE d.library_id = $1 AND d.generation = $2
			ORDER BY d.rank ASC, i.id ASC LIMIT $3`, lib.ID, gen, limit)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT id, backdrop_path, backdrop_image_url
			FROM emby_items
			WHERE library_id = $1 AND last_scraped_at IS NOT NULL
			  AND (backdrop_path IS NOT NULL OR backdrop_image_url IS NOT NULL)
			ORDER BY last_scraped_at DESC, id ASC LIMIT $2`, lib.ID, limit)
	}
	if err != nil {
		return nil, err
	}
	return scanHeroCandidates(rows, HeroKindBackdrop, limit)
}

// PickBackdrop 取横图来源：窗口内第一个可用者；无 → ""。
func (s *PgStore) PickBackdrop(ctx context.Context, lib Library) (string, error) {
	cands, err := s.PickBackdropCandidates(ctx, lib, backdropCandidateWindow)
	if err != nil || len(cands) == 0 {
		return "", err
	}
	return cands[0].Source, nil
}

// PickHeroCandidates 取本轮拼贴 hero 的有序候选：有横图则取横图（按
// 优先序），一张可用横图都没有才回落海报候选（与旧口径「无横图时用
// 第一张海报」一致，只是多给了顺延候选）。
func (s *PgStore) PickHeroCandidates(ctx context.Context, lib Library, limit int) ([]HeroCandidate, error) {
	if limit <= 0 {
		limit = heroCandidatesPerLib
	}
	backdrops, err := s.PickBackdropCandidates(ctx, lib, limit)
	if err != nil {
		return nil, err
	}
	if len(backdrops) > 0 {
		return backdrops, nil
	}
	return s.PickPosterCandidates(ctx, lib, limit)
}

// currentDynamicGeneration 复刻 _current_dynamic_generation：当前
// 成员代号（max(generation)）；无成员 → ok=false。
func (s *PgStore) currentDynamicGeneration(ctx context.Context, libraryID int64) (int64, bool, error) {
	var gen *int64
	err := s.pool.QueryRow(ctx,
		`SELECT max(generation) FROM emby_dynamic_library_items WHERE library_id = $1`,
		libraryID).Scan(&gen)
	if err != nil {
		return 0, false, err
	}
	if gen == nil || *gen == 0 {
		return 0, false, nil
	}
	return *gen, true, nil
}

// SaveCover 条件写回封面：单条 UPDATE 原子完成「验旧值＋写新值」
// （cover_path/cover_source='generated'/cover_hero_fingerprint，与
// Python _write_generated_cover 的字段写回一致，另加 hero 指纹；
// 指纹为空写 NULL）。条件两条，任一不成立即 0 行、saved=false：
//   - cover_path IS NOT DISTINCT FROM expectedOld：渲染开始前读到
//     的旧值仍是现值（NULL 与空串严格区分，照读到的原样传）；
//   - 来源不是手传 upload：管理员在渲染窗口内手传封面时 cover_path
//     可能与旧值同名（直传文件名 guid.<ext> 确定性命名、同扩展名
//     重传路径不变），光比路径挡不住，来源守卫兜这一格——轮换
//     永远不许覆盖手传封面。
//
// saved=true 时返回旧 cover_path 供调用方清理旧图文件；0 行时
// 调用方删新文件，库上现封面（多半是刚手传的、删了不可再生）
// 一根汗毛不动。
func (s *PgStore) SaveCover(ctx context.Context, id int64, relPath, heroFingerprint string, expectedOld *string) (string, bool, error) {
	var fp *string
	if heroFingerprint != "" {
		fp = &heroFingerprint
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE emby_libraries
		 SET cover_path = $1, cover_source = 'generated', cover_hero_fingerprint = $2
		 WHERE id = $3
		   AND cover_path IS NOT DISTINCT FROM $4
		   AND btrim(COALESCE(cover_source, '')) <> 'upload'`,
		relPath, fp, id, expectedOld)
	if err != nil {
		return "", false, err
	}
	if tag.RowsAffected() == 0 {
		return "", false, nil
	}
	return strVal(expectedOld), true, nil
}
