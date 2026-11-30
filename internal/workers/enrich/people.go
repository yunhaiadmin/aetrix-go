package enrich

import (
	"context"
	"log/slog"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// PersonRow 是一条 emby_people 现存行。
type PersonRow struct {
	ID           int64
	Name         string
	Role         string
	Image        string
	SortOrder    int64
	PersonTmdbID string
}

// ApplyPeopleRows 对应 _apply_people_rows：全仓唯一的 people 行写入
// 实现（TMDB credits / 豆瓣演职员 / Bangumi / 多源归并共用）。
// 幂等：已有行不新增；backfillExisting 时只按名补空头像/空 TMDB id；
// 为假时整表跳过（豆瓣兜底口径）。失败只记日志返回 false。
// 返回 true 表示本轮确实动了行。
func ApplyPeopleRows(ctx context.Context, q Querier, log *slog.Logger, itemID int64, rows []tmdb.CastRow, backfillExisting bool) bool {
	if len(rows) == 0 {
		return false
	}
	existing, err := loadPeople(ctx, q, itemID)
	if err != nil {
		if log != nil {
			log.Debug("演员落库失败", "item_id", itemID, "err", err)
		}
		return false
	}
	missingImage := false
	touched := false
	if len(existing) > 0 {
		if !backfillExisting {
			return false
		}
		byName := make(map[string]tmdb.CastRow, len(rows))
		for _, c := range rows {
			byName[c.Name] = c
		}
		for _, p := range existing {
			c, ok := byName[p.Name]
			if ok && c.Image != "" && p.Image == "" {
				if _, err := q.Exec(ctx,
					"UPDATE emby_people SET image=$1 WHERE id=$2",
					truncStr(c.Image, 1024), p.ID); err != nil {
					if log != nil {
						log.Debug("演员头像补空失败", "item_id", itemID, "err", err)
					}
					return false
				}
				p.Image = c.Image
				touched = true
			}
			if ok && c.PersonID != "" && p.PersonTmdbID == "" {
				if _, err := q.Exec(ctx,
					"UPDATE emby_people SET person_tmdb_id=$1 WHERE id=$2",
					truncStr(c.PersonID, 32), p.ID); err != nil {
					if log != nil {
						log.Debug("演员 TMDB id 补空失败", "item_id", itemID, "err", err)
					}
					return false
				}
				touched = true
			}
			if p.Image == "" {
				missingImage = true
			}
		}
	} else {
		for _, c := range rows {
			if strings.TrimSpace(c.Name) == "" {
				continue
			}
			_, err := q.Exec(ctx, `
				INSERT INTO emby_people
					(item_id, name, role, image, sort_order, person_tmdb_id)
				VALUES ($1,$2,$3,$4,$5,$6)`,
				itemID, truncStr(c.Name, 200), truncStr(c.Role, 200),
				truncStr(c.Image, 1024), c.SortOrder,
				truncStr(c.PersonID, 32))
			if err != nil {
				if log != nil {
					log.Debug("演员落库失败", "item_id", itemID, "err", err)
				}
				return false
			}
			touched = true
			if c.Image == "" {
				missingImage = true
			}
		}
	}
	// _kick_person_refresh_if_missing 的进程外等价：Go 侧人物刷新是
	// 独立 Runner（refreshperson，按自身节律轮询缺头像行），无需
	// 进程内唤醒；此处只留计数钩子（见 enrich.go 的 Counters）。
	_ = missingImage
	return touched
}

func loadPeople(ctx context.Context, q Querier, itemID int64) ([]PersonRow, error) {
	rows, err := q.Query(ctx, `
		SELECT id, name, COALESCE(role,''), COALESCE(image,''),
		       COALESCE(sort_order,0), COALESCE(person_tmdb_id,'')
		FROM emby_people WHERE item_id=$1 ORDER BY sort_order, id`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PersonRow
	for rows.Next() {
		var p PersonRow
		if err := rows.Scan(&p.ID, &p.Name, &p.Role, &p.Image,
			&p.SortOrder, &p.PersonTmdbID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// HasPeopleRows 对应 fill 段的人物环节判定（条目是否已有演员行）。
func HasPeopleRows(ctx context.Context, q Querier, itemID int64) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx,
		"SELECT EXISTS(SELECT 1 FROM emby_people WHERE item_id=$1)",
		itemID).Scan(&exists)
	return exists, err
}
