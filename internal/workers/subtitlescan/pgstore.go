package subtitlescan

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/probe"
)

// PgStore 是 Store 的 PG 实现。
type PgStore struct {
	pool *pgxpool.Pool
	sys  *workers.SysConfig
}

// NewPgStore 建 PG 存储。
func NewPgStore(pool *pgxpool.Pool) *PgStore {
	return &PgStore{pool: pool, sys: workers.NewSysConfig(pool)}
}

func (s *PgStore) Cursor(ctx context.Context) (int64, error) {
	v, err := s.sys.Get(ctx, CursorKey, "0")
	if err != nil {
		return 0, err
	}
	return parseCursor(v), nil
}

func parseCursor(v string) int64 {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	var n int64
	for _, ch := range v {
		if ch < '0' || ch > '9' {
			if ch == '-' {
				continue
			}
			return 0
		}
		n = n*10 + int64(ch-'0')
	}
	return n
}

func (s *PgStore) FetchBatch(ctx context.Context, after int64, limit int) ([]ItemRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, file_path FROM emby_items
		WHERE item_type IN ('movie','episode')
		  AND deleted_at IS NULL AND merged_into_id IS NULL
		  AND file_path IS NOT NULL AND id > $1
		ORDER BY id ASC LIMIT $2`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ItemRow
	for rows.Next() {
		var r ItemRow
		var name *string
		if err := rows.Scan(&r.ID, &name, &r.FilePath); err != nil {
			return nil, err
		}
		if name != nil {
			r.Name = *name
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *PgStore) DBExternalSubtitles(ctx context.Context, itemID int64) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT external_path FROM emby_media_streams
		WHERE item_id = $1 AND stream_type = 'Subtitle' AND is_external = TRUE`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var p *string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if p != nil && *p != "" {
			out[*p] = true
		}
	}
	return out, rows.Err()
}

func (s *PgStore) UpdateExternalSubtitles(ctx context.Context, item ItemRow, streams []MatchedSubtitle) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		DELETE FROM emby_media_streams
		WHERE item_id = $1 AND stream_type = 'Subtitle' AND is_external = TRUE`, item.ID); err != nil {
		return 0, err
	}
	count := 0
	if len(streams) > 0 {
		// 现有轨道的最大 index，从它后面开始编号。
		var maxIdx *int
		err := tx.QueryRow(ctx, `
			SELECT MAX(stream_index) FROM emby_media_streams WHERE item_id = $1`, item.ID).Scan(&maxIdx)
		if err != nil {
			return 0, err
		}
		nextIdx := 0
		if maxIdx != nil {
			nextIdx = *maxIdx + 1
		}
		for _, st := range streams {
			ext := "srt"
			if i := strings.LastIndex(st.Path, "."); i >= 0 && i < len(st.Path)-1 {
				ext = strings.ToLower(st.Path[i+1:])
			}
			lang := st.Language
			if lang == "" {
				lang = "und"
			}
			base := st.Path
			if i := strings.LastIndex(base, "/"); i >= 0 {
				base = base[i+1:]
			}
			// 写前截断（MB-09）：Python 建行后走
			// sanitize_stream_strings 按列宽截断，这里走全仓唯一
			// 口径 probe.SanitizeStreamText（display_title/title
			// 500、external_path 1024）；is_forced 显式 false
			// （MB-08，Python ORM 默认）；created_at 补 ORM 默认
			// now。
			base = probe.SanitizeStreamText("display_title", base)
			extPath := probe.SanitizeStreamText("external_path", st.Path)
			if _, err := tx.Exec(ctx, `
				INSERT INTO emby_media_streams
				  (item_id, stream_index, stream_type, codec, language,
				   display_title, title, is_default, is_forced, is_external,
				   external_path, created_at)
				VALUES ($1,$2,'Subtitle',$3,$4,$5,$5,$6,FALSE,TRUE,$7,$8)`,
				item.ID, nextIdx, ext, lang, base, count == 0, extPath, time.Now()); err != nil {
				return 0, err
			}
			nextIdx++
			count++
		}
	}
	// 同步 subtitle_languages：全部字幕轨语言去重排序逗号拼接，无则 NULL。
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT language FROM emby_media_streams
		WHERE item_id = $1 AND stream_type = 'Subtitle' AND language IS NOT NULL`, item.ID)
	if err != nil {
		return 0, err
	}
	var langs []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			rows.Close()
			return 0, err
		}
		if l != "" {
			langs = append(langs, l)
		}
	}
	rows.Close()
	sort.Strings(langs)
	var langsVal *string
	if len(langs) > 0 {
		joined := strings.Join(langs, ",")
		langsVal = &joined
	}
	if _, err := tx.Exec(ctx, `
		UPDATE emby_items SET subtitle_languages = $2 WHERE id = $1`, item.ID, langsVal); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return count, nil
}

func (s *PgStore) SaveCursor(ctx context.Context, cursor int64) error {
	return s.sys.Set(ctx, CursorKey, itoa(cursor), "外挂字幕扫描游标（条目 id）")
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
