package biz

// 网页播放量测落库与门槛汇总（2026-12-31，包 A）。
//
// 背景：线 5 的客户端失败上报（player_client_error.go）只打日志、
// 零落库，无法回答「网页播放到底有多稳」——没有 attempt 分母、
// 没有首帧分布、成功口径无从核对。本文件把量测落成一张
// web_player_attempts 表（一行 = 一次播放 attempt，attempt_id
// 串联 attempt_started 与唯一终态），并提供 7 天门槛汇总：
//
//   - 样本：eligible = success + failure ≥ 100（gate_blocked /
//     abandoned 单列且剔除分母，started 未终态记 incomplete
//     单列，同样不进分母）；
//   - 成功率：success / eligible ≥ 97%；
//   - 首帧：success 的 first_frame_ms p50 ≤ 4000、p95 ≤ 10000；
//   - 样本不足（含首帧样本缺失）一律 gate_pass=false 并在
//     gate_reasons 里给出机器可读原因，不许拿小样本冒充过门槛。
//
// success 的前端口径（playerTelemetry.ts 的 tracker 钉死）：
// 首帧已呈现 + playing + 播放时钟真实前进 ≥0.5s（seek 跳变不计）。
// audio_ok / frame_source 单列：不参与 success 判定，只做分布
// 统计（audio_ok 可空 = 无法判定，如用户静音/无音轨/首声未到）。
//
// 落库口径：
//   - 幂等 upsert，PK (user_id, attempt_id)：beacon 重发、
//     started 迟到都不重复建行；
//   - 终态先到先得：已终态的行不被后到终态/started 覆盖
//     （前端 tracker 只发一个终态，后到者只可能是重发/乱序）；
//   - legacy 失败事件（remux_fallback 等）带 attemptId 时只把
//     诊断原因挂到 attempt 行（last_reason），不改状态——
//     remux 回落软解成功仍是 success，回落本身不是失败终态；
//   - ensure DDL 与仓内同口径（ensureLibrarySettingsTable /
//     ensureRebateFailureTable）：仓内无迁移运行器，写入前幂等
//     建表，deploy/migrations 下存逐字镜像。
//
// 汇总读取面：最小侵入复用既有上报端点——POST
// /api/user/player/client-error 带 {"query":"web_player_gate"}
// 且登录用户 is_staff 时回汇总 JSON（非 staff 403）。另备
// hPlayerGateSummary 供集成方在 biz.go 挂独立 admin 路由
// （GET /api/admin/player/web-gate）时直接复用同一汇总核心，
// 两条读取面共用 playerGateSummary，不造第二套口径。

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"time"
)

// 门槛常量：改门槛只改这里，汇总出参的 thresholds 同源下发。
const (
	playerGateWindowDays       = 7
	playerGateMinEligible      = 100
	playerGateMinSuccessRate   = 0.97
	playerGateFirstFrameP50Max = 4000  // ms
	playerGateFirstFrameP95Max = 10000 // ms
)

// playerAttemptEvents 是量测事件集：attempt_started 为非终态，
// 其余四个为终态（success/failure 进分母，abandoned/
// gate_blocked 单列剔除）。
var playerAttemptEvents = map[string]bool{
	"attempt_started": true,
	"success":         true,
	"failure":         true,
	"abandoned":       true,
	"gate_blocked":    true,
}

// playerFrameSources 是首帧信号来源白名单（frameSource 单列）：
// rvfc = requestVideoFrameCallback 真呈现帧；ready_state =
// <video> readyState≥2 且有画面尺寸（canplay 同级信号）；
// soft_first_video = 软解 onFirstVideo 回调；unknown = 未标注。
var playerFrameSources = map[string]bool{
	"":                 true,
	"rvfc":             true,
	"ready_state":      true,
	"soft_first_video": true,
	"unknown":          true,
}

// attemptId 形状：前端 crypto.randomUUID 或同形回退串
// （时间戳+随机），只收 URL 安全字符，长度 8..64。
var playerAttemptIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// webPlayerAttemptsDDL 建表口径（与
// deploy/migrations/20261231_web_player_attempts.sql 逐字一致；
// prewarm_hit 列 2027-01-01 起播预热量测追加，存量表靠 ALTER
// 幂等补列，镜像见 deploy/migrations/
// 20270101_web_player_attempts_prewarm.sql）。
const webPlayerAttemptsDDL = `CREATE TABLE IF NOT EXISTS web_player_attempts (
	user_id bigint NOT NULL,
	attempt_id text NOT NULL,
	item_id text NOT NULL DEFAULT '',
	media_source_id text NOT NULL DEFAULT '',
	pipeline text NOT NULL DEFAULT '',
	status text NOT NULL DEFAULT 'started',
	reason text NOT NULL DEFAULT '',
	last_reason text NOT NULL DEFAULT '',
	first_frame_ms bigint,
	elapsed_ms bigint NOT NULL DEFAULT 0,
	audio_ok boolean,
	frame_source text NOT NULL DEFAULT '',
	app_version text NOT NULL DEFAULT '',
	ua text NOT NULL DEFAULT '',
	started_at timestamp NOT NULL DEFAULT now(),
	terminal_at timestamp,
	updated_at timestamp NOT NULL DEFAULT now(),
	prewarm_hit boolean,
	PRIMARY KEY (user_id, attempt_id));
ALTER TABLE web_player_attempts
	ADD COLUMN IF NOT EXISTS prewarm_hit boolean;
CREATE INDEX IF NOT EXISTS idx_web_player_attempts_status_started
	ON web_player_attempts (status, started_at);`

// ensureWebPlayerAttemptsTable 幂等建表（写入/汇总前调用，
// 与 ensureLibrarySettingsTable 同口径）。
func (s *Server) ensureWebPlayerAttemptsTable(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, webPlayerAttemptsDDL)
	return err
}

// playerAttemptInput 是量测字段的解析结果（已清洗/夹值）。
type playerAttemptInput struct {
	AttemptID    string
	FirstFrameMs *int64
	AudioOK      *bool
	FrameSource  string
	// PrewarmHit 是起播预热命中标记（前端详情打开预热 accepted
	// 且 attempt 目标集一致、未过 TTL 时为 true；明确未命中
	// false；旧前端/legacy 不带为 nil = 未知，不进对照组）。
	PrewarmHit *bool
}

// parsePlayerAttemptFields 解析 attemptId / firstFrameMs /
// audioOk / frameSource 四个量测字段。required=true（量测事件）
// 时 attemptId 必填且形状合法；legacy 事件 attemptId 可缺省，
// 带了就必须合法（挂诊断用）。类型非法一律 ok=false（400）。
func parsePlayerAttemptFields(body map[string]any, required bool) (playerAttemptInput, bool) {
	var in playerAttemptInput
	rawID, ok := playerErrStringField(body, "attemptId")
	if !ok {
		return in, false
	}
	in.AttemptID = playerErrClean(rawID, playerErrMaxIDRunes)
	if in.AttemptID == "" {
		if required {
			return in, false
		}
	} else if !playerAttemptIDRe.MatchString(in.AttemptID) {
		return in, false
	}
	if v, present := body["firstFrameMs"]; present && v != nil {
		n, isNum := v.(json.Number)
		if !isNum {
			return in, false
		}
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return in, false
		}
		if f < 0 {
			f = 0
		}
		if f > playerErrMaxElapsedMs {
			f = playerErrMaxElapsedMs
		}
		ms := int64(math.Round(f))
		in.FirstFrameMs = &ms
	}
	if v, present := body["audioOk"]; present && v != nil {
		b, isBool := v.(bool)
		if !isBool {
			return in, false
		}
		in.AudioOK = &b
	}
	if v, present := body["prewarmHit"]; present && v != nil {
		b, isBool := v.(bool)
		if !isBool {
			return in, false
		}
		in.PrewarmHit = &b
	}
	rawFS, ok := playerErrStringField(body, "frameSource")
	if !ok {
		return in, false
	}
	in.FrameSource = playerErrClean(rawFS, 32)
	if !playerFrameSources[in.FrameSource] {
		return in, false
	}
	return in, true
}

// playerAttemptRecord 是一次落库写入的全部字段（handler 组装）。
type playerAttemptRecord struct {
	UserID        int64
	AttemptID     string
	ItemID        string
	MediaSourceID string
	Pipeline      string // '' = 未知（attempt_started 时管线未定）
	Event         string // 量测事件或 legacy 诊断事件
	Reason        string
	ElapsedMs     int64
	FirstFrameMs  *int64
	AudioOK       *bool
	FrameSource   string
	PrewarmHit    *bool
	AppVersion    string
	UA            string
}

// recordPlayerAttempt 把一条量测/诊断事件幂等落到 attempt 行。
//
// 状态机（SQL 内一次完成，防并发乱序）：
//   - 新行：status = 事件对应状态（attempt_started/legacy →
//     started，其余为终态本身），终态事件同时写 terminal_at；
//   - 已有行 + 事件为终态 + 现状态为 started → 迁移到终态；
//   - 已有行已终态 → 状态/terminal_at/first_frame_ms 不动
//     （先到先得），只更新 last_reason 等诊断面；
//   - legacy 事件永不迁移状态，只挂 last_reason 与管线信息；
//   - item/media_source/pipeline 等空值不覆盖已有非空值
//     （attempt_started 时管线未知、终态才知道最终管线）。
func (s *Server) recordPlayerAttempt(ctx context.Context, rec playerAttemptRecord) error {
	if err := s.ensureWebPlayerAttemptsTable(ctx); err != nil {
		return err
	}
	status := "started"
	terminal := false
	if rec.Event != "attempt_started" && playerAttemptEvents[rec.Event] {
		status = rec.Event
		terminal = true
	}
	now := nowNaive()
	var terminalAt any
	if terminal {
		terminalAt = now
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO web_player_attempts
			(user_id, attempt_id, item_id, media_source_id, pipeline,
			 status, reason, last_reason, first_frame_ms, elapsed_ms,
			 audio_ok, frame_source, app_version, ua,
			 started_at, terminal_at, updated_at, prewarm_hit)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$7,$8,$9,$10,$11,$12,$13,$14,$15,$14,$16)
		ON CONFLICT (user_id, attempt_id) DO UPDATE SET
			item_id = CASE WHEN EXCLUDED.item_id <> '' THEN EXCLUDED.item_id
				ELSE web_player_attempts.item_id END,
			media_source_id = CASE WHEN EXCLUDED.media_source_id <> ''
				THEN EXCLUDED.media_source_id ELSE web_player_attempts.media_source_id END,
			pipeline = CASE WHEN EXCLUDED.pipeline <> '' THEN EXCLUDED.pipeline
				ELSE web_player_attempts.pipeline END,
			status = CASE WHEN web_player_attempts.status = 'started'
					AND EXCLUDED.status <> 'started'
				THEN EXCLUDED.status ELSE web_player_attempts.status END,
			reason = CASE WHEN web_player_attempts.status = 'started'
					AND EXCLUDED.status <> 'started'
				THEN EXCLUDED.reason ELSE web_player_attempts.reason END,
			last_reason = CASE WHEN EXCLUDED.last_reason <> ''
				THEN EXCLUDED.last_reason ELSE web_player_attempts.last_reason END,
			first_frame_ms = COALESCE(web_player_attempts.first_frame_ms,
				EXCLUDED.first_frame_ms),
			elapsed_ms = GREATEST(web_player_attempts.elapsed_ms, EXCLUDED.elapsed_ms),
			audio_ok = COALESCE(EXCLUDED.audio_ok, web_player_attempts.audio_ok),
			frame_source = CASE WHEN EXCLUDED.frame_source <> ''
				THEN EXCLUDED.frame_source ELSE web_player_attempts.frame_source END,
			app_version = CASE WHEN EXCLUDED.app_version <> ''
				THEN EXCLUDED.app_version ELSE web_player_attempts.app_version END,
			ua = CASE WHEN EXCLUDED.ua <> '' THEN EXCLUDED.ua
				ELSE web_player_attempts.ua END,
			terminal_at = CASE WHEN web_player_attempts.status = 'started'
					AND EXCLUDED.status <> 'started'
				THEN EXCLUDED.terminal_at ELSE web_player_attempts.terminal_at END,
			prewarm_hit = COALESCE(web_player_attempts.prewarm_hit,
				EXCLUDED.prewarm_hit),
			updated_at = EXCLUDED.updated_at`,
		rec.UserID, rec.AttemptID, rec.ItemID, rec.MediaSourceID, rec.Pipeline,
		status, rec.Reason, rec.FirstFrameMs, rec.ElapsedMs,
		rec.AudioOK, rec.FrameSource, rec.AppVersion, rec.UA,
		now, terminalAt, rec.PrewarmHit)
	return err
}

// playerGateStats 是 7 天窗口的原始计数（汇总查询产出，
// 门槛判定只吃这个结构，纯函数可测）。
type playerGateStats struct {
	AttemptsTotal   int64
	Success         int64
	Failure         int64
	Abandoned       int64
	GateBlocked     int64
	Incomplete      int64 // started 未终态
	FirstFrameCount int64 // success 中带 first_frame_ms 的样本数
	FirstFrameP50Ms *float64
	FirstFrameP95Ms *float64
	AudioOKTrue     int64 // success 中 audio_ok=true
	AudioOKFalse    int64 // success 中 audio_ok=false
	AudioOKUnknown  int64 // success 中 audio_ok IS NULL
	FrameSources    map[string]int64
	ByPipeline      map[string]map[string]int64 // pipeline -> status -> n
	// 起播预热对照（2027-01-01）：命中/未命中两组 success 首帧
	// 分布；PrewarmUnknown 是未带标记的 attempt 数（旧前端），
	// 不进对照。样本不足时 comparable=false，不冒充结论。
	PrewarmHitSamples  int64
	PrewarmHitP50Ms    *float64
	PrewarmHitP95Ms    *float64
	PrewarmMissSamples int64
	PrewarmMissP50Ms   *float64
	PrewarmMissP95Ms   *float64
	PrewarmUnknown     int64
}

// prewarmCompareMinSamples 是预热命中/未命中对照的最小样本
// （每组 success 首帧样本数）：低于它 p95 基本由个位数样本
// 决定，只报数不下结论。
const prewarmCompareMinSamples = 30

// evaluatePlayerGate 门槛判定（纯函数）：eligible =
// success+failure；样本不足/成功率/首帧任一不过即
// gate_pass=false，reasons 给机器可读原因（全过为空数组）。
func evaluatePlayerGate(st playerGateStats) (eligible int64, successRate *float64, pass bool, reasons []string) {
	eligible = st.Success + st.Failure
	reasons = []string{}
	if eligible > 0 {
		r := float64(st.Success) / float64(eligible)
		successRate = &r
	}
	if eligible < playerGateMinEligible {
		reasons = append(reasons, "insufficient_samples")
	}
	if successRate == nil || *successRate < playerGateMinSuccessRate {
		reasons = append(reasons, "success_rate_below_threshold")
	}
	if st.FirstFrameCount < st.Success || st.FirstFrameP50Ms == nil || st.FirstFrameP95Ms == nil {
		// success 却没首帧样本 = 量测不完整，不许拿残缺分布过门槛。
		reasons = append(reasons, "first_frame_samples_missing")
	} else {
		if *st.FirstFrameP50Ms > playerGateFirstFrameP50Max {
			reasons = append(reasons, "first_frame_p50_above_threshold")
		}
		if *st.FirstFrameP95Ms > playerGateFirstFrameP95Max {
			reasons = append(reasons, "first_frame_p95_above_threshold")
		}
	}
	return eligible, successRate, len(reasons) == 0, reasons
}

// playerGateSummary 查 7 天窗口汇总并组装出参（只读）。
// 窗口按 started_at（服务端首次收到该 attempt 的时刻）切，
// 客户端时钟不参与窗口判定。
func (s *Server) playerGateSummary(ctx context.Context) (map[string]any, error) {
	if err := s.ensureWebPlayerAttemptsTable(ctx); err != nil {
		return nil, err
	}
	now := nowNaive()
	since := now.Add(-playerGateWindowDays * 24 * time.Hour)
	st := playerGateStats{
		FrameSources: map[string]int64{},
		ByPipeline:   map[string]map[string]int64{},
	}
	err := s.pool.QueryRow(ctx, `
		SELECT count(*),
			count(*) FILTER (WHERE status = 'success'),
			count(*) FILTER (WHERE status = 'failure'),
			count(*) FILTER (WHERE status = 'abandoned'),
			count(*) FILTER (WHERE status = 'gate_blocked'),
			count(*) FILTER (WHERE status = 'started'),
			count(first_frame_ms) FILTER (WHERE status = 'success'),
			percentile_cont(0.5) WITHIN GROUP (ORDER BY first_frame_ms)
				FILTER (WHERE status = 'success' AND first_frame_ms IS NOT NULL),
			percentile_cont(0.95) WITHIN GROUP (ORDER BY first_frame_ms)
				FILTER (WHERE status = 'success' AND first_frame_ms IS NOT NULL),
			count(*) FILTER (WHERE status = 'success' AND audio_ok IS TRUE),
			count(*) FILTER (WHERE status = 'success' AND audio_ok IS FALSE),
			count(*) FILTER (WHERE status = 'success' AND audio_ok IS NULL),
			count(first_frame_ms) FILTER (WHERE status = 'success'
				AND prewarm_hit IS TRUE),
			percentile_cont(0.5) WITHIN GROUP (ORDER BY first_frame_ms)
				FILTER (WHERE status = 'success' AND first_frame_ms IS NOT NULL
					AND prewarm_hit IS TRUE),
			percentile_cont(0.95) WITHIN GROUP (ORDER BY first_frame_ms)
				FILTER (WHERE status = 'success' AND first_frame_ms IS NOT NULL
					AND prewarm_hit IS TRUE),
			count(first_frame_ms) FILTER (WHERE status = 'success'
				AND prewarm_hit IS FALSE),
			percentile_cont(0.5) WITHIN GROUP (ORDER BY first_frame_ms)
				FILTER (WHERE status = 'success' AND first_frame_ms IS NOT NULL
					AND prewarm_hit IS FALSE),
			percentile_cont(0.95) WITHIN GROUP (ORDER BY first_frame_ms)
				FILTER (WHERE status = 'success' AND first_frame_ms IS NOT NULL
					AND prewarm_hit IS FALSE),
			count(*) FILTER (WHERE prewarm_hit IS NULL)
		FROM web_player_attempts
		WHERE started_at >= $1 AND started_at < $2`, since, now.Add(time.Second)).Scan(
		&st.AttemptsTotal, &st.Success, &st.Failure, &st.Abandoned,
		&st.GateBlocked, &st.Incomplete, &st.FirstFrameCount,
		&st.FirstFrameP50Ms, &st.FirstFrameP95Ms,
		&st.AudioOKTrue, &st.AudioOKFalse, &st.AudioOKUnknown,
		&st.PrewarmHitSamples, &st.PrewarmHitP50Ms, &st.PrewarmHitP95Ms,
		&st.PrewarmMissSamples, &st.PrewarmMissP50Ms, &st.PrewarmMissP95Ms,
		&st.PrewarmUnknown)
	if err != nil {
		return nil, err
	}
	// frame_source / pipeline 分布（success 的 frame_source 单列；
	// pipeline 按状态拆，管线未知归 '' → 出参 unknown）。
	rows, err := s.pool.Query(ctx, `
		SELECT pipeline, status, frame_source, count(*)
		FROM web_player_attempts
		WHERE started_at >= $1 AND started_at < $2
		GROUP BY pipeline, status, frame_source`, since, now.Add(time.Second))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pipeline, status, frameSource string
		var n int64
		if err := rows.Scan(&pipeline, &status, &frameSource, &n); err != nil {
			return nil, err
		}
		if pipeline == "" {
			pipeline = "unknown"
		}
		if st.ByPipeline[pipeline] == nil {
			st.ByPipeline[pipeline] = map[string]int64{}
		}
		st.ByPipeline[pipeline][status] += n
		if status == "success" {
			if frameSource == "" {
				frameSource = "unknown"
			}
			st.FrameSources[frameSource] += n
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	eligible, successRate, pass, reasons := evaluatePlayerGate(st)
	out := map[string]any{
		"window_days":         playerGateWindowDays,
		"since":               since.Format("2006-01-02T15:04:05"),
		"until":               now.Format("2006-01-02T15:04:05"),
		"attempts_total":      st.AttemptsTotal,
		"attempts_eligible":   eligible,
		"success":             st.Success,
		"failure":             st.Failure,
		"abandoned":           st.Abandoned,
		"gate_blocked":        st.GateBlocked,
		"incomplete":          st.Incomplete,
		"success_rate":        successRate,
		"first_frame_samples": st.FirstFrameCount,
		"first_frame_p50_ms":  st.FirstFrameP50Ms,
		"first_frame_p95_ms":  st.FirstFrameP95Ms,
		"audio_ok": map[string]any{
			"true": st.AudioOKTrue, "false": st.AudioOKFalse, "unknown": st.AudioOKUnknown,
		},
		"frame_sources": st.FrameSources,
		"by_pipeline":   st.ByPipeline,
		// 起播预热对照：comparable=false 即样本不足，只报数
		// 不下「预热有效/无效」结论（unknown 为旧前端未带标记）。
		"prewarm": map[string]any{
			"hit": map[string]any{
				"first_frame_samples": st.PrewarmHitSamples,
				"first_frame_p50_ms":  st.PrewarmHitP50Ms,
				"first_frame_p95_ms":  st.PrewarmHitP95Ms,
			},
			"miss": map[string]any{
				"first_frame_samples": st.PrewarmMissSamples,
				"first_frame_p50_ms":  st.PrewarmMissP50Ms,
				"first_frame_p95_ms":  st.PrewarmMissP95Ms,
			},
			"unknown_attempts":        st.PrewarmUnknown,
			"min_samples_for_compare": prewarmCompareMinSamples,
			"comparable": st.PrewarmHitSamples >= prewarmCompareMinSamples &&
				st.PrewarmMissSamples >= prewarmCompareMinSamples,
		},
		"thresholds": map[string]any{
			"min_attempts_eligible":  playerGateMinEligible,
			"min_success_rate":       playerGateMinSuccessRate,
			"first_frame_p50_ms_max": playerGateFirstFrameP50Max,
			"first_frame_p95_ms_max": playerGateFirstFrameP95Max,
		},
		"gate_pass":    pass,
		"gate_reasons": reasons,
	}
	return out, nil
}

// writePlayerGateSummary staff 校验 + 汇总出参（两条读取面共用）。
func (s *Server) writePlayerGateSummary(w http.ResponseWriter, r *http.Request, user *webUser) {
	if user == nil || !user.IsStaff {
		writeDetail(w, http.StatusForbidden, "仅管理员可查播放量测汇总")
		return
	}
	summary, err := s.playerGateSummary(r.Context())
	if err != nil {
		if s.log != nil {
			s.log.Error("player gate summary failed", "error", err)
		}
		writeInternalError(w, "player_gate_summary_failed")
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

// hPlayerGateSummary 是独立 admin 路由版汇总 handler（集成方在
// biz.go 挂 GET /api/admin/player/web-gate 时用；未挂载前汇总
// 经上报端点的 {"query":"web_player_gate"} 读取，口径同一份）。
func (s *Server) hPlayerGateSummary(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	s.writePlayerGateSummary(w, r, user)
}
