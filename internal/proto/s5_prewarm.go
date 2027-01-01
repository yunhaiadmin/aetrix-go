package proto

// s5_prewarm.go · 起播预热（详情打开时异步预解析）
//
// 背景：冷起播的贵段不在 PlaybackInfo 本体（p50 约 16ms），而在
// 取流首字节前的挂载解析（rclone rc 路径查询约 0.4–0.75s）与
// Drive 直链轻探测（冷条目约 1.3–1.8s 往返）。用户打开详情页到
// 点播放之间通常有数秒停留，这段时间足够把解析/探测/签名/基础体
// 提前做完，点播时直接吃现成缓存。
//
// 口径（与 PlaybackInfo 预热首段 spawnWarmupFirstSegment 的分工）：
//   - 本文件只做「不拉视频字节」的预备：resolvePlayTarget 填
//     600s 解析缓存、drive usercontent 轻探测填正/负缓存（复用
//     #464/#466 的同一探测器与其全局并发上限 16 + 429 全局冷却，
//     不建第二套；仅 mount_direct_play_enabled 开着时打——302 关
//     时探测结论无人消费，白占并发并可能触发 429 冷却）、
//     PlaybackInfo 基础体缓存（pi2 键）预填、
//     play_sign 签发预演（纯计算，热旋钮缓存）、交付计划预计算
//     （spawnEnsurePlan 同一入口）。首段 1MiB 热缓存仍归
//     PlaybackInfo 时刻的 spawnWarmupFirstSegment，详情停留期
//     不拉字节守 Drive 下载额度。
//   - 下一集（剧集目标集的下一集）同做 resolve+轻探测，并预备
//     字幕：外挂文本字幕提前 resolve+取回丢弃（字幕文件 KB 级，
//     暖挂载路径与解析缓存）；内嵌字幕只查抽取缓存是否已在位，
//     绝不提前抽取（ffmpeg 抽取要拉整段媒体字节，违额度口径）。
//     弹幕首窗由前端在收到本端点回包后走既有弹幕窗接口预拉
//     （外部源后台填充缓存同一套，biz 面），本文件不碰弹幕。
//   - 鉴权与 PlaybackInfo 逐字同路：RequireVisibleItem →
//     ensurePlaybackAllowedReq（付费墙 + 线路入口）→
//     ensureBindingPlaybackAllowedForItem（资格门）。无订阅/线路
//     不符的用户预热请求直接被拒，不产生任何上游探测，不绕门禁。
//   - 只预热高意图：触发点只有网页详情页打开（前端单点调用），
//     列表/悬停不触发；服务端再加两道闸——同用户同目标集短 TTL
//     去重（120s 内重复打开只回 deduped，不重复上游动作）、
//     全局预热并发上限（打满直接回 busy 不排队，探测本身另有
//     探测器自己的上限与冷却）。
//   - 开关 playback_prewarm_enabled（管理端交付编排节，默认开）；
//     关时端点回 accepted=false reason=disabled，前端不标记
//     量测命中、不预拉弹幕窗。
//
// 量测：前端把 accepted 的目标集记为预热命中，attempt 上报带
// prewarmHit，web_player_attempts 落列后按命中/未命中拆首帧
// p50/p95（internal/biz/player_gate.go 汇总面）。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

const (
	// prewarmDedupeTTL 是同用户同目标集的去重窗口：详情页反复
	// 进出/切集回来不重复打上游；解析缓存 600s、探测正缓存
	// 20 分钟都比它长，窗口内点播仍吃热缓存。
	prewarmDedupeTTL = 120 * time.Second
	// prewarmMaxConcurrent 是全局预热任务并发上限（一个任务含
	// 目标集+下一集两条 resolve/探测）。打满回 busy 不排队：
	// 预热是锦上添花，排队只会把冷解析拖到点播之后。
	prewarmMaxConcurrent = 8
	// prewarmTaskTimeout 是单个预热任务的总上限（resolve 冷解析
	// 本身另有 120s 合并上限，这里给目标+下一集+字幕留足但
	// 不许无限挂住并发名额）。
	prewarmTaskTimeout = 45 * time.Second
	// prewarmRegistryMax 是去重登记表条数上限（有界内存；超限
	// 先清过期行，仍超限整表清空——去重失效只多打一次上游，
	// 不影响正确性）。
	prewarmRegistryMax = 8192
)

// prewarmState 是起播预热的进程级状态（挂 s5Fields）。
type prewarmState struct {
	sem chan struct{}
	mu  sync.Mutex
	// seen: "userID:targetItemID" -> 登记时刻（去重窗口起点）。
	seen map[string]time.Time
}

func newPrewarmState() *prewarmState {
	return &prewarmState{
		sem:  make(chan struct{}, prewarmMaxConcurrent),
		seen: map[string]time.Time{},
	}
}

// claim 登记一次预热意图：窗口内已有登记回 deduped=true（不
// 再跑任务）；否则登记并回 false。now 注入便于单测。
func (p *prewarmState) claim(key string, now time.Time) (deduped bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if at, ok := p.seen[key]; ok && now.Sub(at) < prewarmDedupeTTL {
		return true
	}
	if len(p.seen) >= prewarmRegistryMax {
		for k, at := range p.seen {
			if now.Sub(at) >= prewarmDedupeTTL {
				delete(p.seen, k)
			}
		}
		if len(p.seen) >= prewarmRegistryMax {
			p.seen = map[string]time.Time{}
		}
	}
	p.seen[key] = now
	return false
}

// release 撤销登记（任务没能起跑时用，如并发打满：下一次打开
// 还能再试，不被一次 busy 挡满整个去重窗口）。
func (p *prewarmState) release(key string) {
	p.mu.Lock()
	delete(p.seen, key)
	p.mu.Unlock()
}

// tryAcquire 非阻塞占一个预热并发名额；打满回 false。
func (p *prewarmState) tryAcquire() bool {
	select {
	case p.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (p *prewarmState) done() { <-p.sem }

// playbackPrewarmEnabled 读总开关（与 delivery_plan_enabled 同
// 读法：ExactConfigValue 热读、缺省开、假值集关）。
func (s *Server) playbackPrewarmEnabled(ctx context.Context) bool {
	raw := strings.ToLower(strings.TrimSpace(
		s.shared.ExactConfigValue(ctx, "playback_prewarm_enabled", "")))
	if raw == "" {
		return true
	}
	return raw != "0" && raw != "false" && raw != "no" && raw != "off"
}

// prewarmScope 把可见库范围翻成 SQL 参数：scopeAll=true 表示
// 不过滤（ScopeIDs nil，绝大多数部署）；受限时给 id 集；
// 空集（全部不可见）ok=false 直接不预热。用显式布尔参数而非
// NULL 数组，避开 pgx nil slice 的编码语义依赖。
func (s *Server) prewarmScope(ctx context.Context, user *readapi.User) (ids []int64, all bool, ok bool) {
	scope := s.shared.ScopeIDs(ctx, user)
	if scope == nil {
		return []int64{}, true, true
	}
	ids = make([]int64, 0, len(scope))
	for id := range scope {
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, false, false
	}
	return ids, false, true
}

// prewarmTargetOf 定预热目标集：电影/单集详情目标就是条目本身；
// 剧集详情落到「点播放会播的那一集」——第一集未看完/未看集
// （与 resolveSeriesPlaybackEpisode 同口径：可见库范围内、
// 有文件、未隐藏、非合并副本，按季/集/id 排序，首个未看集，
// 全看完回第一集），但用单条 SQL 取代逐集往返（详情打开是
// 高频面，不许为预热把大剧集列表逐行查一遍）。
// 季详情/无文件条目回 nil（不预热）。
func (s *Server) prewarmTargetOf(ctx context.Context, user *readapi.User,
	item *readapi.Item) *readapi.Item {
	switch item.ItemType {
	case "movie", "episode":
		if item.FilePath == nil || strings.TrimSpace(*item.FilePath) == "" {
			return nil
		}
		return item
	case "series":
		scopeIDs, scopeAll, ok := s.prewarmScope(ctx, user)
		if !ok {
			return nil
		}
		var id int64
		err := s.pool.QueryRow(ctx, `
			SELECT e.id FROM emby_items e
			LEFT JOIN emby_user_media_data u
			  ON u.item_id = e.id AND u.user_id = $2
			WHERE e.series_id = $1 AND e.item_type = 'episode'
			  AND COALESCE(e.is_hidden, false) = false
			  AND e.merged_into_id IS NULL
			  AND e.file_path IS NOT NULL AND e.file_path != ''
			  AND ($4 OR e.library_id = ANY($3))
			ORDER BY COALESCE(u.played, false) ASC,
			  e.season_number ASC NULLS LAST,
			  e.episode_number ASC NULLS LAST, e.id ASC
			LIMIT 1`, item.ID, user.ID, scopeIDs, scopeAll).Scan(&id)
		if err != nil {
			return nil
		}
		ep, err := s.shared.ItemByID(ctx, id)
		if err != nil {
			return nil
		}
		return ep
	}
	return nil
}

// prewarmNextOf 取目标集的下一集（同剧、排序在其后、同一可见
// 口径）；电影/无下一集回 nil。排序键与 prewarmTargetOf 的集
// 序一致（季/集 NULLS LAST + id），用行比较一次取到。
func (s *Server) prewarmNextOf(ctx context.Context, user *readapi.User,
	target *readapi.Item) *readapi.Item {
	if target == nil || target.ItemType != "episode" || target.SeriesID == nil {
		return nil
	}
	scopeIDs, scopeAll, ok := s.prewarmScope(ctx, user)
	if !ok {
		return nil
	}
	var id int64
	err := s.pool.QueryRow(ctx, `
		SELECT e.id FROM emby_items e
		WHERE e.series_id = $1 AND e.item_type = 'episode'
		  AND COALESCE(e.is_hidden, false) = false
		  AND e.merged_into_id IS NULL
		  AND e.file_path IS NOT NULL AND e.file_path != ''
		  AND ($6 OR e.library_id = ANY($5))
		  AND (COALESCE(e.season_number, 2147483647),
		       COALESCE(e.episode_number, 2147483647), e.id)
		    > (COALESCE($2::bigint, 2147483647),
		       COALESCE($3::bigint, 2147483647), $4)
		ORDER BY e.season_number ASC NULLS LAST,
		  e.episode_number ASC NULLS LAST, e.id ASC
		LIMIT 1`,
		*target.SeriesID, target.SeasonNumber, target.EpisodeNumber,
		target.ID, scopeIDs, scopeAll).Scan(&id)
	if err != nil {
		return nil
	}
	ep, err := s.shared.ItemByID(ctx, id)
	if err != nil {
		return nil
	}
	return ep
}

// handlePlaybackPrewarm 是详情打开时的起播预热端点
// （POST /Items/{item_id}/PlaybackPrewarm，需鉴权）。
// 同步段只做鉴权门禁 + 目标集定位 + 去重/并发闸，贵活全丢
// 后台；回包带目标集/下一集 GUID 供前端预拉弹幕首窗与量测
// 命中标记。门禁拒绝与 PlaybackInfo 同状态码同文案。
func (s *Server) handlePlaybackPrewarm(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user := authUser(r)
	guid := r.PathValue("item_id")
	item, status, detail := s.shared.RequireVisibleItem(ctx, user, guid)
	if status != 0 {
		writeDetail(w, status, detail)
		return
	}
	if ge := s.ensurePlaybackAllowedReq(ctx, r, user); ge != nil {
		writeDetail(w, ge.Status, ge.Detail)
		return
	}
	if ge := s.ensureBindingPlaybackAllowedForItem(ctx, user, nil, item.GUID); ge != nil {
		writeDetail(w, ge.Status, ge.Detail)
		return
	}
	reply := func(accepted bool, reason string, target, next *readapi.Item, deduped bool) {
		out := map[string]any{
			"accepted": accepted,
			"deduped":  deduped,
			"ttl_sec":  int(prewarmDedupeTTL / time.Second),
		}
		if reason != "" {
			out["reason"] = reason
		}
		if target != nil {
			out["target_id"] = target.GUID
		}
		if next != nil {
			out["next_id"] = next.GUID
		}
		writeJSON(w, http.StatusOK, out)
	}
	if !s.playbackPrewarmEnabled(ctx) {
		reply(false, "disabled", nil, nil, false)
		return
	}
	target := s.prewarmTargetOf(ctx, user, item)
	if target == nil {
		reply(false, "no_target", nil, nil, false)
		return
	}
	next := s.prewarmNextOf(ctx, user, target)
	if s.s5 == nil || s.s5.prewarm == nil {
		// 极简装配（单测 Server）：不跑后台任务，如实回未接受，
		// 前端不标记命中。
		reply(false, "unavailable", target, next, false)
		return
	}
	pw := s.s5.prewarm
	key := strconv.FormatInt(user.ID, 10) + ":" + strconv.FormatInt(target.ID, 10)
	if pw.claim(key, time.Now()) {
		reply(true, "", target, next, true)
		return
	}
	if !pw.tryAcquire() {
		pw.release(key)
		reply(false, "busy", target, next, false)
		return
	}
	baseURL := s.shared.ClientBaseURL(r)
	apiKey := s.shared.APIKeyFor(r)
	go s.runPlaybackPrewarm(pw, user, target, next, baseURL, apiKey)
	reply(true, "", target, next, false)
}

// runPlaybackPrewarm 后台执行一轮预热：目标集全套（解析/探测/
// 基础体/签名/交付计划），下一集解析/探测/字幕预备。
// 失败静默（只打一条结构化日志），绝不影响详情与点播。
func (s *Server) runPlaybackPrewarm(pw *prewarmState, user *readapi.User,
	target, next *readapi.Item, baseURL, apiKey string) {
	defer pw.done()
	defer func() { _ = recover() }()
	ctx, cancel := context.WithTimeout(context.Background(), prewarmTaskTimeout)
	defer cancel()
	t0 := time.Now()
	// Drive 轻探测只服务于 302 直链下发前的判定：mount_direct
	// 开关关着时（生产现关）探测结论无人消费，白打目标集+下一集
	// 两次探测、占探测器 16 并发名额、还可能触发 429 全局冷却
	// 连累真点播。故一轮只读一次开关，关时整轮不打轻探测；
	// resolve/基础体/签名/交付计划预备照常（中继路径仍受益）。
	probeDirect := s.mountDirectPlayEnabled(ctx)
	targetOK := s.prewarmOne(ctx, user, target, baseURL, apiKey, true, probeDirect)
	nextOK := false
	subState := ""
	if next != nil {
		nextOK = s.prewarmOne(ctx, user, next, baseURL, apiKey, false, probeDirect)
		subState = s.prewarmNextSubtitle(ctx, next)
	}
	if s.log != nil {
		s.log.Info("playback prewarm done",
			"user_id", user.ID,
			"target_id", target.ID,
			"target_ok", targetOK,
			"next_ok", nextOK,
			"subtitle", subState,
			"elapsed_ms", time.Since(t0).Milliseconds(),
		)
	}
}

// prewarmOne 对单条做不拉字节的预备：
//  1. resolvePlayTarget（填解析缓存；挂载条目才有冷解析成本，
//     本地文件解析近乎零成本照常走同一入口）；
//  2. Drive fid 轻探测（填探测缓存，复用 #464/#466 探测器；
//     仅 probeDirect=true 即 mount_direct 302 开关开着时打，
//     关时结论无人消费、纯占并发与 429 冷却预算，整步跳过）；
//  3. PlaybackInfo 基础体缓存预填 + 签名预演（只对目标集：
//     下一集的基础体等真切集时 PlaybackInfo 再建不迟，省 DB
//     往返给高意图目标）；
//  4. 交付计划预计算（只对目标集，spawnEnsurePlan 同一入口）。
//
// 回 resolve 是否成功（日志口径，不下发）。
func (s *Server) prewarmOne(ctx context.Context, user *readapi.User,
	it *readapi.Item, baseURL, apiKey string, full, probeDirect bool) bool {
	filePath := derefStr(it.FilePath)
	resolveOK := false
	if filePath != "" {
		anchor := s.itemAnchorOf(ctx, it.ID)
		anchorMount, _ := s.resolveAnchorMount(ctx, it, anchor)
		if _, err := s.resolvePlayTarget(ctx, filePath, anchorMount); err == nil {
			resolveOK = true
		}
	}
	if fid := strings.TrimSpace(derefStr(it.DriveFileID)); probeDirect && fid != "" {
		if p := s.driveUsercontentProbe(); p != nil {
			// onFresh=nil：预热探测不打 WARN（回落判定在真点播
			// 时由 mountDirectProbeAllows 按缓存结论处理，日志
			// 只在真下发路径打一次，不被预热刷屏）。
			_ = p.Check(ctx, fid, nil)
		}
	}
	if !full {
		return resolveOK
	}
	// 基础体缓存预填：键与 PlaybackInfo 逐字同构（共用
	// playbackInfoBaseCacheKey），已在缓存则跳过构建。
	cacheKey := playbackInfoBaseCacheKey(it.GUID, baseURL)
	if _, ok := s.cacheGet(ctx, cacheKey, ""); !ok {
		if built := s.shared.MediaSourceBase(ctx, user, it, baseURL); built != nil {
			if raw, err := json.Marshal(built); err == nil {
				s.cacheSet(ctx, cacheKey, string(raw),
					envx.IntPlain(os.Getenv("PLAYBACKINFO_CACHE_TTL"), 600), "")
			}
		}
	}
	// 签名预演：纯计算 + 旋钮热读，结果丢弃（真签名在
	// PlaybackInfo 时刻现签，exp 不提前消耗）。
	_, _, _ = s.shared.SignedStreamURL(ctx, user, it, baseURL, apiKey, true)
	s.spawnEnsurePlan(user.ID, it.ID)
	return resolveOK
}

// prewarmNextSubtitle 预备下一集字幕（不拉视频字节口径）：
//   - 外挂文本轨：resolve 挂载路径 + 取回字幕文件丢弃（KB 级），
//     暖解析缓存与挂载路径，真切集取字幕少一次冷解析；
//   - 内嵌文本轨：只查抽取缓存文件是否已在位，在位回
//     embedded_cached，未在位回 embedded_cold 且绝不抽取
//     （抽取拉媒体字节，守额度）；
//   - 无文本轨回 none。
//
// 只备第一条文本轨（默认轨优先序的近似：外挂优先，与
// defaultSubtitleIndex 的外挂优先口径一致）。
func (s *Server) prewarmNextSubtitle(ctx context.Context, next *readapi.Item) string {
	streams := s.itemStreams(ctx, next.ID)
	var external, embedded *subStream
	for i := range streams {
		st := &streams[i]
		if !strings.EqualFold(st.StreamType, "subtitle") || !isTextTrack(st.Codec) {
			continue
		}
		if st.IsExternal && strings.TrimSpace(st.ExternalPath) != "" {
			if external == nil {
				external = st
			}
		} else if embedded == nil {
			embedded = st
		}
	}
	if external != nil {
		path := strings.TrimSpace(external.ExternalPath)
		if url, headers, ok := s.resolveMountSource(ctx, path); ok {
			if prewarmFetchBounded(ctx, url, headers) {
				return "external_warmed"
			}
			return "external_failed"
		}
		if st, err := os.Stat(path); err == nil && st.Size() > 0 && st.Size() <= 2<<20 {
			return "external_local"
		}
		return "external_failed"
	}
	if embedded != nil {
		cached := filepath.Join(subCacheDir(),
			next.GUID+"_"+strconv.FormatInt(embedded.StreamIndex, 10)+".vtt")
		if st, err := os.Stat(cached); err == nil && st.Size() > 0 {
			return "embedded_cached"
		}
		return "embedded_cold"
	}
	return "none"
}

// prewarmFetchBounded 取回外挂字幕并丢弃（暖挂载路径用）：
// 只读前 2MiB（文本字幕远小于此），防异常大文件被预热无界
// 拉取烧额度/内存；状态非 2xx/3xx 或读不到字节回 false。
func prewarmFetchBounded(ctx context.Context, rawURL string, headers map[string]string) bool {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return false
	}
	n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, 2<<20))
	return n > 0
}
