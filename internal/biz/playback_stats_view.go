package biz

// 播放统计统一视图（2027-01-01 用户批准）：客户端 × 线路 × 成功率
// 一页看完，服务客服自检——用户报「某客户端/某线路播不了」时，
// 先看这里分清是全站问题、单客户端问题还是单线路问题，再决定
// 查什么。只复用现有量测，不新增埋点：
//
//   - 客户端 × 线路矩阵：emby_playback_sessions（第三方客户端
//     会话）按 client_name × 订阅线路大类分组。线路维度取用户
//     当前有效订阅的 line_category（存量为空 = 未标注、按存量
//     口径属国际线路；无有效订阅单列）——现有量测不记实际入口
//     Host，所以这是「权益线路」不是「实际入口」，页面明示，
//     不冒充入口统计。成功 = 有效播放：position_ticks > 0 或
//     会话持续（last_update_at - start_time）≥ 30 秒；未达 =
//     未起播/秒退（awaiting_first_report 在会话清理时也会被
//     清掉，不能拿它当成功判据）。窗口按 start_time 切。
//   - 起播 resolve 事件：emby_play_start_events 按
//     provider × method × variant 分组，成功 = result='ok'，
//     附 resolve_ms 均值/最大值与 error_kind 分布。写入侧有
//     60 秒同键节流去重，计数是「起播事件」不是取流请求数。
//   - 网页播放：web_player_attempts 按 pipeline 分组，成功率
//     口径与门槛汇总同一份（eligible = success + failure，
//     abandoned / gate_blocked / started 单列不进分母），另附
//     固定 7 天门槛汇总（playerGateSummary，不造第二套口径）。
//   - relay 热缓存：proto 进程内嵌 relay 的 /__stats（内网
//     回环只读口，单容器同机）。这是进程启动以来累计值、不是
//     窗口值，页面明示；取不到就明示取不到，不编数。
//
// 样本纪律：每行带样本量 n 与 sufficient 标记（n ≥ 20 才算
// 样本充足）；样本不足时成功率照常给出但前端必须标「样本
// 不足」且不按好坏上色，不拿小样本冒充结论。n = 0 时成功率
// 为 null。四个分区各自容错：某一路量测查不到（如旧库缺表）
// 只在该分区回 error，其余分区照常返回，客服页不整页挂。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// playbackStatsMinSample 是「样本充足」门槛：分母达到它，成功率
// 才许按好坏解读；未达到只许看计数。改门槛只改这里，出参
// min_sample 同源下发，前端文案不写死数字。
const playbackStatsMinSample = 20

// playbackStatsWindowHours 把 hours 参数收敛到两档窗口：
// ≤24 → 24 小时，其余（含缺省/非法）→ 168 小时（7 天）。
// 客服自检只需要「今天」与「这一周」两档，不开任意窗口。
func playbackStatsWindowHours(raw string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err == nil && v > 0 && v <= 24 {
		return 24
	}
	return 168
}

// playbackRate 组装一行成功率：rate 在分母为 0 时为 nil（前端
// 显示 —），sufficient 表示分母达到样本门槛、可按好坏解读。
func playbackRate(success, total int64) (rate *float64, sufficient bool) {
	if total <= 0 {
		return nil, false
	}
	r := float64(success) / float64(total)
	return &r, total >= playbackStatsMinSample
}

// playbackStatsRow 是一行分组统计的统一出参形状。
func playbackStatsRow(dimA, dimB string, total, success int64) map[string]any {
	rate, sufficient := playbackRate(success, total)
	return map[string]any{
		"dim_a":      dimA,
		"dim_b":      dimB,
		"total":      total,
		"success":    success,
		"failed":     total - success,
		"rate":       rate,
		"sufficient": sufficient,
	}
}

// sortPlaybackRows 按样本量降序（同量按维度名，保证出参稳定）。
func sortPlaybackRows(rows []map[string]any) {
	sort.SliceStable(rows, func(i, j int) bool {
		ti, _ := rows[i]["total"].(int64)
		tj, _ := rows[j]["total"].(int64)
		if ti != tj {
			return ti > tj
		}
		ai, _ := rows[i]["dim_a"].(string)
		aj, _ := rows[j]["dim_a"].(string)
		if ai != aj {
			return ai < aj
		}
		bi, _ := rows[i]["dim_b"].(string)
		bj, _ := rows[j]["dim_b"].(string)
		return bi < bj
	})
}

// clientLineStats 查客户端 × 线路矩阵。line_category 列在旧库/
// 夹具可能不存在：带列查询失败时回落无列查询，线路统一记
// 「未标注」，不让整区挂掉。
func (s *Server) clientLineStats(ctx context.Context, since time.Time) ([]map[string]any, error) {
	const successExpr = `count(*) FILTER (WHERE COALESCE(s.position_ticks, 0) > 0
		OR s.last_update_at >= s.start_time + interval '30 seconds')`
	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(NULLIF(TRIM(s.client_name), ''), '未知客户端'),
		       CASE
		         WHEN sub.line_category IS NULL AND sub.id IS NULL THEN '无有效订阅'
		         WHEN COALESCE(NULLIF(TRIM(sub.line_category), ''), '') = '' THEN '未标注（存量默认国际）'
		         ELSE TRIM(sub.line_category)
		       END,
		       count(*), `+successExpr+`
		  FROM emby_playback_sessions s
		  LEFT JOIN LATERAL (
		    SELECT id, line_category FROM user_subscriptions
		     WHERE user_id = s.user_id AND status = 'active' AND end_date > now()
		     ORDER BY end_date DESC LIMIT 1
		  ) sub ON true
		 WHERE s.start_time >= $1
		 GROUP BY 1, 2`, since)
	if err != nil {
		rows, err = s.pool.Query(ctx, `
			SELECT COALESCE(NULLIF(TRIM(s.client_name), ''), '未知客户端'),
			       '未标注',
			       count(*), `+successExpr+`
			  FROM emby_playback_sessions s
			 WHERE s.start_time >= $1
			 GROUP BY 1, 2`, since)
		if err != nil {
			return nil, err
		}
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var client, line string
		var total, success int64
		if err := rows.Scan(&client, &line, &total, &success); err != nil {
			return nil, err
		}
		out = append(out, playbackStatsRow(client, line, total, success))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortPlaybackRows(out)
	if len(out) > 100 {
		out = out[:100]
	}
	return out, nil
}

// resolveStats 查起播 resolve 事件：provider × method 分组 +
// error_kind 分布（与 hPlayStartStats 同源表，分组维度不同：
// 这里按取流方式拆，客服看「哪种取流在失败」）。
func (s *Server) resolveStats(ctx context.Context, since time.Time) (map[string]any, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT provider,
		       COALESCE(NULLIF(TRIM(method), ''), '未标注'),
		       count(*),
		       count(*) FILTER (WHERE result = 'ok'),
		       avg(resolve_ms), max(resolve_ms)
		  FROM emby_play_start_events
		 WHERE created_at >= $1
		 GROUP BY 1, 2`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var provider, method string
		var total, okCount int64
		var avgMs *float64
		var maxMs *int64
		if err := rows.Scan(&provider, &method, &total, &okCount, &avgMs, &maxMs); err != nil {
			return nil, err
		}
		row := playbackStatsRow(provider, method, total, okCount)
		if avgMs != nil {
			row["avg_resolve_ms"] = pyRound1(*avgMs)
		} else {
			row["avg_resolve_ms"] = nil
		}
		row["max_resolve_ms"] = maxMs
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortPlaybackRows(out)

	erows, err := s.pool.Query(ctx, `
		SELECT COALESCE(NULLIF(TRIM(error_kind), ''), 'unknown'), count(*)
		  FROM emby_play_start_events
		 WHERE created_at >= $1 AND result = 'error'
		 GROUP BY 1 ORDER BY 2 DESC LIMIT 20`, since)
	if err != nil {
		return nil, err
	}
	defer erows.Close()
	byError := []map[string]any{}
	for erows.Next() {
		var kind string
		var total int64
		if err := erows.Scan(&kind, &total); err != nil {
			return nil, err
		}
		byError = append(byError, map[string]any{"error_kind": kind, "total": total})
	}
	if err := erows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{"rows": out, "by_error_kind": byError}, nil
}

// webPipelineStats 查网页播放按 pipeline 分组（窗口与页面一致；
// 固定 7 天门槛汇总另由 playerGateSummary 给）。
func (s *Server) webPipelineStats(ctx context.Context, since time.Time) ([]map[string]any, error) {
	if err := s.ensureWebPlayerAttemptsTable(ctx); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(NULLIF(TRIM(pipeline), ''), 'unknown'),
		       count(*) FILTER (WHERE status IN ('success', 'failure')),
		       count(*) FILTER (WHERE status = 'success'),
		       count(*) FILTER (WHERE status = 'abandoned'),
		       count(*) FILTER (WHERE status = 'gate_blocked'),
		       count(*) FILTER (WHERE status = 'started'),
		       percentile_cont(0.5) WITHIN GROUP (ORDER BY first_frame_ms)
		         FILTER (WHERE status = 'success' AND first_frame_ms IS NOT NULL),
		       percentile_cont(0.95) WITHIN GROUP (ORDER BY first_frame_ms)
		         FILTER (WHERE status = 'success' AND first_frame_ms IS NOT NULL)
		  FROM web_player_attempts
		 WHERE started_at >= $1
		 GROUP BY 1`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var pipeline string
		var eligible, success, abandoned, gateBlocked, incomplete int64
		var p50, p95 *float64
		if err := rows.Scan(&pipeline, &eligible, &success, &abandoned,
			&gateBlocked, &incomplete, &p50, &p95); err != nil {
			return nil, err
		}
		row := playbackStatsRow(pipeline, "", eligible, success)
		row["abandoned"] = abandoned
		row["gate_blocked"] = gateBlocked
		row["incomplete"] = incomplete
		row["first_frame_p50_ms"] = p50
		row["first_frame_p95_ms"] = p95
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortPlaybackRows(out)
	return out, nil
}

// relayStatsURL 是 proto 内嵌 relay 的内网只读统计口（单容器
// 同机回环，端口与 cmd/proto 默认一致）。变量形态供单测替换。
var relayStatsURL = "http://127.0.0.1:18083/__stats"

// fetchRelayStats 读 relay 热缓存累计统计；取不到回 error，
// 调用方明示，不编数。超时短：客服页不许被统计口拖住。
func fetchRelayStats(ctx context.Context) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, relayStatsURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &relayStatsError{status: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var stats map[string]any
	if err := json.Unmarshal(body, &stats); err != nil {
		return nil, err
	}
	// 命中率在服务端算好下发，口径一处：hit / (hit + miss)，
	// 分母为 0 时为 null（前端显示 —，不显 0% 冒充全未命中）。
	hit, _ := stats["hit_requests"].(float64)
	miss, _ := stats["miss_requests"].(float64)
	if hit+miss > 0 {
		stats["hit_rate"] = hit / (hit + miss)
	} else {
		stats["hit_rate"] = nil
	}
	return stats, nil
}

type relayStatsError struct{ status int }

func (e *relayStatsError) Error() string {
	return "relay stats http " + strconv.Itoa(e.status)
}

// hPlaybackStatsView GET /api/admin/playback/stats-view?hours=24|168
// 播放统计统一视图（口径见文件头）。管理员鉴权与其它
// /api/admin/* 同口径。
func (s *Server) hPlaybackStatsView(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	hours := playbackStatsWindowHours(r.URL.Query().Get("hours"))
	now := nowNaive()
	since := now.Add(-time.Duration(hours) * time.Hour)

	section := func(v any, err error) map[string]any {
		if err != nil {
			if s.log != nil {
				s.log.Error("playback stats view section failed", "error", err)
			}
			return map[string]any{"error": "该分区量测暂时查不到，其余分区不受影响"}
		}
		return map[string]any{"data": v}
	}

	clientLine, errCL := s.clientLineStats(ctx, since)
	resolve, errResolve := s.resolveStats(ctx, since)
	web, errWeb := s.webPipelineStats(ctx, since)
	gate, errGate := s.playerGateSummary(ctx)
	relay, errRelay := fetchRelayStats(ctx)

	writeJSON(w, http.StatusOK, map[string]any{
		"window_hours": hours,
		"since":        since.Format("2006-01-02T15:04:05"),
		"until":        now.Format("2006-01-02T15:04:05"),
		"min_sample":   playbackStatsMinSample,
		"client_line":  section(clientLine, errCL),
		"resolve":      section(resolve, errResolve),
		"web":          section(web, errWeb),
		"web_gate_7d":  section(gate, errGate),
		"relay":        section(relay, errRelay),
	})
}
