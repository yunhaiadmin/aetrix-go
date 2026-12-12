package proto

// 第三方兼容弹幕口 /api/danmu/{item_id}（需鉴权）：站内弹幕 +
// 外部弹幕源（internal/danmusrc，与 biz 网页播放器同一份数据、
// 同一缓存口径）合并下发 B 站形态 XML。条目不存在/无弹幕/源
// 故障一律回合法空文档，不报错打扰客户端。

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/danmusrc"
)

func (s *Server) handleDanmu(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	body := s.danmuXMLForItem(ctx, params["item_id"])
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func (s *Server) danmuXMLForItem(ctx context.Context, ref string) string {
	if s.pool == nil || ref == "" {
		return danmusrc.EmptyXML
	}
	var item danmusrc.Item
	var seriesID *int64
	scan := func(query string, arg any) bool {
		return s.pool.QueryRow(ctx, query, arg).Scan(
			&item.ID, &item.Type, &item.Name, &item.Year,
			&item.FilePath, &item.Size, &item.DurationTicks,
			&seriesID, &item.Season, &item.Episode) == nil
	}
	cols := `id, item_type, name, production_year, file_path, size,
		duration_ticks, series_id, season_number, episode_number`
	found := scan(`SELECT `+cols+` FROM emby_items WHERE guid = $1`, ref)
	if !found {
		if n, err := strconv.ParseInt(ref, 10, 64); err == nil {
			found = scan(`SELECT `+cols+` FROM emby_items WHERE id = $1`, n)
		}
	}
	if !found {
		return danmusrc.EmptyXML
	}
	if seriesID != nil {
		var name *string
		if err := s.pool.QueryRow(ctx,
			`SELECT name FROM emby_items WHERE id = $1`, *seriesID).Scan(&name); err == nil && name != nil {
			item.SeriesName = *name
		}
	}
	local := []danmusrc.Comment{}
	rows, err := s.pool.Query(ctx, `
		SELECT position_seconds, text FROM danmaku_comments
		WHERE item_id = $1 AND position_seconds >= 0
		  AND position_seconds <= 604800
		ORDER BY position_seconds ASC, id ASC LIMIT 5000`, item.ID)
	if err == nil {
		for rows.Next() {
			var pos float64
			var text string
			if err := rows.Scan(&pos, &text); err == nil {
				local = append(local, danmusrc.Comment{Position: pos, Text: text, Mode: 1, Color: 16777215})
			}
		}
		rows.Close()
	}
	var external []danmusrc.Comment
	if s.shared != nil &&
		s.shared.ExactConfigValue(ctx, "danmu_api_external_enabled", "true") == "true" {
		base := strings.TrimSpace(s.shared.ExactConfigValue(ctx,
			"danmu_api_external_url", danmusrc.DefaultBaseURL))
		if base != "" {
			timeout := 15.0
			if f, ferr := strconv.ParseFloat(strings.TrimSpace(
				s.shared.ExactConfigValue(ctx, "danmu_api_external_timeout_seconds", "")), 64); ferr == nil {
				timeout = f
			}
			if timeout < 3 {
				timeout = 3
			}
			if timeout > 60 {
				timeout = 60
			}
			src := &danmusrc.Source{
				BaseURL: base,
				Timeout: time.Duration(timeout * float64(time.Second)),
			}
			external = src.Fetch(ctx, item)
		}
	}
	return danmusrc.RenderXML(local, external)
}
