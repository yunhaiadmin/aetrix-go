package biz

// 正在放映快照（#358 深审 P2-6）：总览聚合 playback part、
// /stats/playback、轻量轮询接口 /stats/now-playing 三处共用
// 一套实现（横切能力只许一套）。
//
// 旧口径两处各写一份 now_playing 拼装，且场数只能拿列表长度
// 猜——列表 LIMIT 10 截断，>10 场时总览「N 场」少报。现口径：
//   - 列表仍 LIMIT 10（放映带只展示前 4 条 +「+N」，拉全量浪费）；
//   - now_playing_total / now_playing_users 走一条聚合查询拿
//     真实场数与去重人数，不受列表截断影响；
//   - 列表拼装一条 LEFT JOIN 查询完成（旧口径 3–4 条查询串行
//     补用户名/条目名/剧名），轮询接口因此足够轻：2 条查询。

import (
	"context"
	"net/http"
	"time"
)

type nowPlayingSnapshot struct {
	Items []any
	Total int64
	Users int64
}

func (s *Server) nowPlayingSnapshot(ctx context.Context) (*nowPlayingSnapshot, error) {
	snap := &nowPlayingSnapshot{Items: []any{}}
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*), count(DISTINCT user_id)
		 FROM emby_playback_sessions WHERE ended_at IS NULL`).
		Scan(&snap.Total, &snap.Users); err != nil {
		return nil, err
	}
	if snap.Total == 0 {
		return snap, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT u.username, i.name, i.item_type, si.name,
		        s.client_name, s.device_name, s.is_paused,
		        s.position_ticks, i.duration_ticks, s.start_time
		 FROM emby_playback_sessions s
		 LEFT JOIN web_users u ON u.id = s.user_id
		 LEFT JOIN emby_items i ON i.id = s.item_id
		 LEFT JOIN emby_items si ON si.id = i.series_id
		 WHERE s.ended_at IS NULL
		 ORDER BY s.last_update_at DESC, s.id DESC LIMIT 10`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var username, name, itemType, seriesName, client, device *string
		var paused *bool
		var posTicks, durTicks *int64
		var startTime *time.Time
		if err := rows.Scan(&username, &name, &itemType, &seriesName,
			&client, &device, &paused, &posTicks, &durTicks, &startTime); err != nil {
			return nil, err
		}
		sn := ""
		if itemType != nil && *itemType == "episode" {
			sn = strPtrVal(seriesName)
		}
		var pos, dur int64
		if posTicks != nil {
			pos = *posTicks
		}
		if durTicks != nil {
			dur = *durTicks
		}
		o := newPyObj()
		o.Set("username", strPtrVal(username))
		o.Set("name", strPtrVal(name))
		o.Set("series_name", sn)
		o.Set("client_name", strPtrVal(client))
		o.Set("device_name", strPtrVal(device))
		o.Set("is_paused", paused != nil && *paused)
		o.Set("position_ticks", pos)
		o.Set("duration_ticks", dur)
		o.Set("start_time", isoFull(startTime))
		snap.Items = append(snap.Items, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return snap, nil
}

// hAdminNowPlaying GET /api/admin/stats/now-playing
// 总览放映带轻量轮询专用：只回正在放映快照，不带今日统计与
// 两份排行榜（/stats/playback 每 30 秒轮询太重）。
func (s *Server) hAdminNowPlaying(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	snap, err := s.nowPlayingSnapshot(r.Context())
	if err != nil {
		writeInternalError(w, "admin_stats_now_playing_failed")
		return
	}
	out := newPyObj()
	out.Set("now_playing", snap.Items)
	out.Set("now_playing_total", snap.Total)
	out.Set("now_playing_users", snap.Users)
	writeJSON(w, http.StatusOK, out)
}
