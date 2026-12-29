package proto

// S7 · 流面收口（规格 §18）：video_stream 全链编排 + File/Download
// + 字幕 + HLS 通配 + 裸流 + 拼写修复口。鉴权走 get_play_user
// （播放签名/令牌双通道，S5 已对拍），门禁与字节层见 s7_gates /
// s7_serve / s7_target / s7_subtitles。挂载/Drive 字节走
// internal/relay 进程内直调（§8 强化：省一跳内网转发）。

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/mountcreds"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
	"github.com/yunhaiadmin/aetrix-go/internal/relay"
)

// ---- 播放变体名（play_variants 常量） -------------------------------------

const (
	variantDriveRelay      = "drive_relay"
	variantDriveDirect     = "drive_direct"
	variantMountDirect     = "mount_direct"
	variantMountRelay      = "mount_relay"
	variantLocalFile       = "local_file"
	variantByos115Direct   = "byos115_direct"
	variantByosDriveRelay  = "byos_drive_relay"
	variantByosDriveDirect = "byos_drive_direct"
	variantByosQuarkRelay  = "byos_quark_relay"
	variantUsercopyRelay   = "usercopy_relay"
)

var directRedirectHeaders = map[string]string{
	"Cache-Control":   "no-cache, no-store",
	"Referrer-Policy": "no-referrer",
}

// ---- 进程级状态 -------------------------------------------------------------

type s7Fields struct {
	tokens    relay.TokenSource
	creds     *mountcreds.Creds
	relayInst *relay.Relay

	exists       *s7ExistsState
	resolveCache *s7ResolveCache
	statCache    *mountServingStatCache
	rangeLimiter *rangeLimiter

	// stream302 是取流 302 下发的默认风控限流器（按用户 / 用户+条目 /
	// IP 滑窗，默认开启，Redis 不可用时回落内存滑窗；见
	// s7_stream_ratelimit.go）。中继 Range 分片不经过它。
	stream302 *stream302Limiter

	// usercontentProbe 是 mount_direct 下发 Drive usercontent 直链前的
	// 轻探测 + 有界正负缓存（防盲跳登录墙无限转圈；见 s7_drive_probe.go）。
	usercontentProbe *driveUsercontentProbe

	streamPol struct {
		mu   sync.Mutex
		at   time.Time
		rows []streamPolicy
	}
	paceMem *paceMemoryStore

	playEvents    chan playStartEvent
	playEventsOn  bool
	playMu        sync.Mutex
	playLast      map[string]time.Time
	watchEvents   chan watchEvent
	watchEventsOn bool
	watchMu       sync.Mutex
	watchLast     map[string]time.Time

	trafficOn          bool
	trafficMu          sync.Mutex
	trafficPending     map[trafficKey]*trafficCell
	trafficLinePending map[lineTrafficKey]*trafficCell
	trafficStartOnce   sync.Once
}

func (s *Server) initS7Fields() {
	f := &s7Fields{
		exists:             newS7ExistsState(),
		resolveCache:       &s7ResolveCache{entries: map[resolveCacheKey]resolveCacheEntry{}},
		statCache:          &mountServingStatCache{entries: map[string]mountServingStatEntry{}},
		rangeLimiter:       newRangeLimiter(),
		usercontentProbe:   newDriveUsercontentProbe(),
		paceMem:            newPaceMemoryStore(),
		playEvents:         make(chan playStartEvent, 2048),
		playLast:           map[string]time.Time{},
		watchEvents:        make(chan watchEvent, 1024),
		watchLast:          map[string]time.Time{},
		trafficPending:     map[trafficKey]*trafficCell{},
		trafficLinePending: map[lineTrafficKey]*trafficCell{},
	}
	f.tokens = &s7StaticTokenSource{token: os.Getenv("AETRIX_GO_DRIVE_TOKEN")}
	f.creds = mountcreds.FromEnv(s.cfg.Get("SECRET_KEY", ""), os.Getenv, s.log)
	f.playEventsOn = envx.FlagPresentLookup("PLAY_START_EVENTS_ENABLED", true)
	f.watchEventsOn = envx.FlagPresentLookup("WATCH_ACTIVITY_ENABLED", true)
	f.trafficOn = envx.FlagPresentLookup("TRAFFIC_METER_ENABLED", true)
	// 302 下发风控限流（默认开）：s5Redis 已由 initS5Fields 装配；为 nil
	// 时走进程内滑窗，仍生效。
	var stream302Redis stream302Eval
	if s.s5Redis != nil {
		stream302Redis = s.s5Redis
	}
	getenv := os.Getenv
	if s.cfg != nil {
		getenv = func(k string) string { return s.cfg.Get(k, "") }
	}
	f.stream302 = newStream302Limiter(stream302ConfigFrom(getenv), stream302Redis)
	// 中继进程内实例（与 cmd/relay 同口径装配：LoadConfig +
	// 热缓存上限走 SystemConfig 热读）。
	relayCfg := relay.LoadConfig(s.cfg)
	hot := relay.NewHotCache(relayCfg, s7MaxBytesStore{s: s})
	f.relayInst = relay.NewRelay(relayCfg, hot, f.tokens)
	s.s7 = f
	go s.playEventsFlusher()
	go s.watchActivityFlusher()
}

// s7MaxBytesStore 是 relay 热缓存上限的 SystemConfig 读口。
type s7MaxBytesStore struct{ s *Server }

func (st s7MaxBytesStore) GetValue(key string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var v string
	err := st.s.pool.QueryRow(ctx,
		`SELECT COALESCE(value,'') FROM system_configs WHERE key=$1`,
		key).Scan(&v)
	if err != nil {
		return "", false
	}
	return v, true
}

func (s *Server) s7ResolveCache() *s7ResolveCache { return s.s7.resolveCache }

func (s *Server) s7StatCache() *mountServingStatCache { return s.s7.statCache }

// ---- 小工具 -----------------------------------------------------------------

var mountHTTPClientInstance = &http.Client{Timeout: 120 * time.Second}

func mountHTTPClient() *http.Client { return mountHTTPClientInstance }

// runRcloneLink 对齐 rclone link CLI 取直链。
func runRcloneLink(ctx context.Context, target string) (string, error) {
	out, err := exec.CommandContext(ctx, "rclone", "link", target).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// runRcloneCat 对齐 rclone cat 读全文（旁挂小文件）。
func runRcloneCat(ctx context.Context, target string) (string, error) {
	out, err := exec.CommandContext(ctx, "rclone", "cat", target).Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// writeS7Error 写出 S7 错误：500 定式走纯文本（Starlette 默认
// 500 形态），其余走 {"detail": ...} + 附加头。
func writeS7Error(w http.ResponseWriter, e *s7HTTPError) {
	if e == nil {
		return
	}
	for k, v := range e.Headers {
		w.Header().Set(k, v)
	}
	if e.Status == http.StatusInternalServerError &&
		e.Detail == "Internal Server Error" {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	writeDetail(w, e.Status, e.Detail)
}

func s7InternalError() *s7HTTPError {
	return &s7HTTPError{Status: 500, Detail: "Internal Server Error"}
}

// queryMap 把请求查询串压成 map[string]string（首值），对齐
// S5 门禁函数的入参口径。
func queryMap(r *http.Request) map[string]string {
	out := map[string]string{}
	for k, vs := range r.URL.Query() {
		if len(vs) > 0 {
			out[k] = vs[0]
		}
	}
	return out
}

// s7AuthItem 是流端点共同入口：get_play_user + 可见条目。
// 返回 nil 表示响应已写出。
func (s *Server) s7AuthItem(w http.ResponseWriter, r *http.Request,
	itemGUID string) (*readapi.User, *readapi.Item, bool) {
	ctx := r.Context()
	user, status, detail := s.getPlayUser(ctx, r, itemGUID)
	if user == nil {
		writeDetail(w, status, detail)
		return nil, nil, false
	}
	it, status, detail := s.shared.RequireVisibleItem(ctx, user, itemGUID)
	if it == nil {
		if status == http.StatusInternalServerError {
			writeText(w, status, "Internal Server Error")
		} else {
			writeDetail(w, status, detail)
		}
		return nil, nil, false
	}
	return user, it, true
}

// ---- 路由登记 ---------------------------------------------------------------

var streamExtSuffixes = []string{
	"mkv", "mp4", "strm", "avi", "mov", "ts", "m2ts", "webm", "flv", "wmv", "mpeg",
}

func (s *Server) registerS7Routes(both, embyOnly func(route)) {
	// 主流：大写 Videos（裸 + /emby）。
	both(route{"/Videos/{item_id}/stream", getOnly(), false, s.handleVideoStreamMain})
	// 通用 stream.{container}（stream_routes，仅大写系）：Go ServeMux
	// 不支持混合段模式，与 Python 的 video_hls 同路——由下方 HLS
	// 路由的 stream. 前缀分发覆盖（两条 Python 路由都委派
	// video_stream，行为等价）。
	// 显式后缀组（api.video_stream_ext：/emby 小写 + /emby 大写）。
	for _, ext := range streamExtSuffixes {
		embyOnly(route{"/videos/{item_id}/stream." + ext, getOnly(), false, s.handleVideoStreamMain})
		embyOnly(route{"/Videos/{item_id}/stream." + ext, getOnly(), false, s.handleVideoStreamMain})
	}
	// 裸流小写（api.video_stream_bare：仅 /emby 系 + 裸小写；
	// both 一次注册两条，不再另加 embyOnly 防重复注册 panic）。
	both(route{"/videos/{item_id}/stream", getOnly(), false, s.handleVideoStreamBare})
	// HLS 通配（转码已移除）：Python 是 {transcode_path:path} 全
	// 捕获（大小写 × 前缀共四条），未命中其他路由的 /Videos/{id}/
	// 任意余段都落这里。用 Go 的 {transcode_path...} 多段通配
	// 等价实现；字幕等更具体模式优先命中、不受影响。
	both(route{"/Videos/{item_id}/{transcode_path...}", getOnly(), false, s.handleVideoHLS})
	both(route{"/videos/{item_id}/{transcode_path...}", getOnly(), false, s.handleVideoHLS})

	// 字幕 8 形态。
	// 字幕四形态（大写 Subtitles 四/五段 + 小写 subtitles 三/四段）在
	// Go ServeMux 里两两冲突，改为按段数注册 + handler 内分发，
	// 语义与 FastAPI 按序匹配一致（media_source_id 只参与路由）。
	both(route{"/Videos/{item_id}/{sa}/{sb}/{streamfile}", getOnly(), false, s.handleSubtitle})
	both(route{"/Videos/{item_id}/{sa}/{sb}/{sc}/{streamfile}", getOnly(), false, s.handleSubtitle})
	both(route{"/Videos/{item_id}/{sa}/{sb}/{sc}/{sd}/{streamfile}", getOnly(), false, s.handleSubtitle})

	// File / Download。
	both(route{"/Items/{item_id}/File", getOnly(), false, s.handleItemFile})
	both(route{"/Items/{item_id}/Download", getOnly(), false, s.handleItemDownload})
}

// mangledRepairRe 对齐 api.mangled_playback_url_repair 的路径形：
// /emby{scheme}://{embedded}。
var mangledRepairRe = regexp.MustCompile(`^/emby(https?)://(.+)$`)

// wrapS7Mangled 在 mux 之前拦截被客户端拼坏的播放地址。
func (s *Server) wrapS7Mangled(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if m := mangledRepairRe.FindStringSubmatch(r.URL.Path); m != nil {
				s.handleMangledRepair(w, r, m[1], m[2])
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// issuedPlaybackHosts 对齐 _issued_playback_hosts：请求基址主机 +
// stream_accel_domain 名单 + stream_nodes 注册表主机；任一读失败
// 只缩小集合、永不抛。
func (s *Server) issuedPlaybackHosts(ctx context.Context, r *http.Request) map[string]bool {
	hosts := map[string]bool{}
	add := func(raw string) {
		h := normalizeRefererHost(raw)
		if h != "" {
			hosts[h] = true
		}
	}
	// 请求基址主机：以转发头/Host 还原（public_url 口径近似：
	// X-Forwarded-Host 首段优先，否则 Host）。
	host := r.Host
	if xfh := r.Header.Get("X-Forwarded-Host"); xfh != "" {
		host = strings.TrimSpace(strings.Split(xfh, ",")[0])
	}
	add(host)
	if domains := s.shared.ConfigString(ctx, "stream_accel_domain", ""); domains != "" {
		for _, d := range strings.FieldsFunc(domains, func(c rune) bool {
			return c == ',' || c == '\n' || c == ' '
		}) {
			add(d)
		}
	}
	rows, err := s.pool.Query(ctx,
		`SELECT COALESCE(url,'') FROM stream_nodes WHERE COALESCE(url,'') <> ''`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var u string
			if err := rows.Scan(&u); err == nil {
				add(u)
			}
		}
	}
	return hosts
}

func (s *Server) handleMangledRepair(w http.ResponseWriter, r *http.Request,
	scheme, embedded string) {
	ctx := r.Context()
	// embedded 形如 host[:port]/path...：主机须是已下发过的播放主机。
	host := embedded
	if i := strings.Index(embedded, "/"); i >= 0 {
		host = embedded[:i]
	}
	if !s.issuedPlaybackHosts(ctx, r)[normalizeRefererHost(host)] {
		writeDetail(w, http.StatusNotFound, "Not Found")
		return
	}
	target := scheme + "://" + embedded
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusFound)
}

// ---- HLS 通配 / 裸流 ---------------------------------------------------------

func (s *Server) handleVideoHLS(w http.ResponseWriter, r *http.Request,
	params map[string]string) {
	tp := params["transcode_path"]
	if strings.HasPrefix(tp, "stream.") {
		s.handleVideoStreamMain(w, r, params)
		return
	}
	// Python video_hls 的鉴权/可见性依赖在分支之前：未过先回
	// 401/403/条目 404，过了才回转码文案。
	user, it, ok := s.s7AuthItem(w, r, params["item_id"])
	if !ok {
		return
	}
	// 网页播放器音频转码 HLS（2026-12-08）：播放列表与分片。
	if tp == "audio-transcode.m3u8" || strings.HasPrefix(tp, "audio-transcode/") {
		s.handleAudioTranscodeHLS(w, r, params, user, it)
		return
	}
	writeDetail(w, http.StatusNotFound, "服务端转码已移除，请使用直连播放")
}

func (s *Server) handleVideoStreamBare(w http.ResponseWriter, r *http.Request,
	params map[string]string) {
	ctx := r.Context()
	user, status, detail := s.getPlayUser(ctx, r, params["item_id"])
	if user == nil {
		writeDetail(w, status, detail)
		return
	}
	it, status, detail := s.shared.RequireVisibleItem(ctx, user, params["item_id"])
	if it == nil {
		if status == http.StatusInternalServerError {
			writeText(w, status, "Internal Server Error")
		} else {
			writeDetail(w, status, detail)
		}
		return
	}
	if directStreamSuffix(it) == "" {
		writeDetail(w, http.StatusNotFound, "播放容器未知，无后缀流地址不可用")
		return
	}
	s.videoStream(w, r, user, it)
}

func (s *Server) handleVideoStreamMain(w http.ResponseWriter, r *http.Request,
	params map[string]string) {
	user, it, ok := s.s7AuthItem(w, r, params["item_id"])
	if !ok {
		return
	}
	s.videoStream(w, r, user, it)
}

// ---- 字幕 ---------------------------------------------------------------------

func (s *Server) handleSubtitle(w http.ResponseWriter, r *http.Request,
	params map[string]string) {
	// Go ServeMux 不支持 Stream.{fmt} 混合段：用 {streamfile} 通配
	// 后在此还原 FastAPI 的段内匹配。形态不合时 FastAPI 是「路由
	// 未命中」→ 落 HLS 全捕获路由（先鉴权、后转码 404），此处
	// 同口径回落，不自造 404 文案。
	fallback := func() {
		if _, _, ok := s.s7AuthItem(w, r, params["item_id"]); !ok {
			return
		}
		writeDetail(w, http.StatusNotFound, "服务端转码已移除，请使用直连播放")
	}
	streamfile := params["streamfile"]
	if !strings.HasPrefix(streamfile, "Stream.") ||
		len(streamfile) <= len("Stream.") {
		fallback()
		return
	}
	// 四形态分发（sa/sb/sc/sd 为段位占位）：五段=大写带 ticks；
	// 四段=大写无 ticks（sb=="Subtitles"）或小写带 ticks
	// （sa=="subtitles"）；三段=小写无 ticks（sa=="subtitles"）。
	subIndex := ""
	switch {
	case params["sd"] != "":
		if params["sb"] != "Subtitles" {
			fallback()
			return
		}
		subIndex = params["sc"]
	case params["sc"] != "":
		if params["sb"] == "Subtitles" {
			subIndex = params["sc"]
		} else if params["sa"] == "subtitles" {
			subIndex = params["sb"]
		} else {
			fallback()
			return
		}
	default:
		if params["sa"] != "subtitles" {
			fallback()
			return
		}
		subIndex = params["sb"]
	}
	params["fmt"] = streamfile[len("Stream."):]
	params["sub_index"] = subIndex
	user, it, ok := s.s7AuthItem(w, r, params["item_id"])
	if !ok {
		return
	}
	ctx := r.Context()
	// DV-2：字幕只过付费墙第一层，不过资格门第二层。
	if ge := s.ensurePlaybackAllowedReq(ctx, r, user); ge != nil {
		writeS7Error(w, gateToS7(ge))
		return
	}
	streams := s.itemStreams(ctx, it.ID)
	stream, herr := findSubtitleStream(streams, params["sub_index"])
	if herr != nil {
		writeS7Error(w, herr)
		return
	}
	ordinal := subtitleOrdinal(streams, stream)
	if herr := s.renderSubtitle(ctx, w, s5ItemOf(it), stream,
		params["fmt"], ordinal); herr != nil {
		writeS7Error(w, herr)
	}
}

// ---- File / Download -----------------------------------------------------------

// fileDownloadCommon 是 File 与 Download 的共同链：转存门禁 →
// _play_target → url 302/410、local FileResponse。
func (s *Server) fileDownloadCommon(w http.ResponseWriter, r *http.Request,
	user *readapi.User, it *readapi.Item, isDownload bool) {
	ctx := r.Context()
	s5it := s5ItemOf(it)
	// 转存门禁（play_sign 豁免与主路同口径）。
	playSignConsume := s.requestUsesIssuedPlaySign(ctx, queryMap(r), it.GUID)
	var userID *int64
	if user != nil {
		userID = &user.ID
	}
	verdict := s.ensureUserCopyGate(ctx, s5it, userID, playSignConsume)
	if ge := raiseForTransferGate(verdict.Verdict, verdict.Detail); ge != nil {
		writeS7Error(w, gateToS7(ge))
		return
	}
	target, ge := s.playTargetFor(ctx, userID, it, "")
	if ge != nil {
		writeS7Error(w, gateToS7(ge))
		return
	}
	if target.Kind == "url" {
		if fid := strings.TrimSpace(derefStr(it.DriveFileID)); fid != "" {
			// DV-1：Drive 条目 File/Download 302 谷歌直链，原样保留。
			// Python 侧是裸 RedirectResponse：不带 video_stream
			// 直链出口的 DIRECT_REDIRECT_HEADERS（夹具实测）。
			w.Header().Set("Location", driveUsercontentDownloadURL(fid))
			w.WriteHeader(http.StatusFound)
			return
		}
		writeDetail(w, http.StatusGone, "relay removed")
		return
	}
	// kind=local。
	if !isDownload {
		if !isFile(target.Value) {
			writeDetail(w, http.StatusNotFound, "File not found")
			return
		}
	}
	starletteFileResponse(w, r, target.Value, filepathBase(target.Value))
}

func (s *Server) handleItemFile(w http.ResponseWriter, r *http.Request,
	params map[string]string) {
	user, it, ok := s.s7AuthItem(w, r, params["item_id"])
	if !ok {
		return
	}
	ctx := r.Context()
	if ge := s.ensurePlaybackAllowedReq(ctx, r, user); ge != nil {
		writeS7Error(w, gateToS7(ge))
		return
	}
	if ge := s.ensureBindingPlaybackAllowed(ctx, user, queryMap(r), it.GUID); ge != nil {
		writeS7Error(w, gateToS7(ge))
		return
	}
	s.fileDownloadCommon(w, r, user, it, false)
}

func (s *Server) handleItemDownload(w http.ResponseWriter, r *http.Request,
	params map[string]string) {
	user, it, ok := s.s7AuthItem(w, r, params["item_id"])
	if !ok {
		return
	}
	ctx := r.Context()
	if ge := s.ensurePlaybackAllowedReq(ctx, r, user); ge != nil {
		writeS7Error(w, gateToS7(ge))
		return
	}
	if herr := s.ensureDownloadAllowed(ctx, user); herr != nil {
		writeS7Error(w, herr)
		return
	}
	s.fileDownloadCommon(w, r, user, it, true)
}

func filepathBase(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}
