package proto

// S7 · 网页播放器音频转码兜底（2026-12-08 用户亲点“开”）。
//
// 问题：浏览器解不了的音频（EAC3/DTS/TrueHD/AC3）+ 能解的画面
// （H264 等）时，网页播放器此前只能走 wasm 软解；1080p 软解吞吐
// 不足导致半速播放（2026-12-08 诊断定案），且 MKV 在 iOS Safari
// 上原生根本放不了。
//
// 打法（与 Emby/Jellyfin/Plex 的主流做法一致）：服务端只转音频
// （ffmpeg → AAC 立体声）、视频流原样复制、不重编码，重封装成
// HLS 给浏览器原生硬解。直放仍是默认，兜底才走这里；视频永不
// 重编码；不碰 4K/MSE 分流、不碰软解字幕接线。
//
// 落点：
//   - PlaybackInfo 里追加一个 MediaSource（Id = {guid}:audio_transcode，
//     DirectStreamUrl = HLS 播放列表地址），只在网页端请求
//     （X-Aetrix-Client: web-player）且开关开时出现；第三方播放器
//     （Emby 协议）看不到它，申报保持诚实（SupportsTranscoding=true
//     只属于这个转码源，其余源仍为 false）。
//   - HLS 由本文件在 proto 内服务：/Videos/{guid}/audio-transcode.m3u8
//    （播放列表）与 /Videos/{guid}/audio-transcode/seg-XXXXX.ts（H.264
//     的 MPEG-TS 分片）或 seg-XXXXX.m4s + init.mp4（HEVC 的 fMP4 分片；
//     HEVC 按 Apple HLS 制作规范规则 1.5 必须装 fMP4，装进 TS 后
//     Safari 只出音频、不出画面）。
//     ffmpeg 边转边写分片、播放列表随之生长；同一音频只转一次，
//     转完落磁盘缓存（指纹命中直接复用），缓存超 5GiB 时淘汰最旧
//     的已完成项。转码会话记日志（触发原因、音频编解码 in/out、耗时）。
//     同时运行的 ffmpeg 任务数有界（web_audio_transcode_max_concurrent
//     配置、缺省按核数夹 2–4），超限排队、播放列表回既有 503
//     「转码准备中」重试。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// audioTranscodeClientHeader 是网页端在 fetchPlaybackInfo 上带的
// 标记头（见 user_frontend/src/api/webPlayer.ts）。只有带它的请求
// 才追加转码源——第三方播放器不带，行为零变化。
const audioTranscodeClientHeader = "X-Aetrix-Client"
const audioTranscodeClientWeb = "web-player"

// audioTranscodeVariant 是转码源的 MediaSourceId 后缀（与现行变体
// 的 guid:variant 同形，前端以此识别转码源）。
const audioTranscodeVariant = "audio_transcode"

// audioTranscodeCacheMaxBytes 是转码缓存总上限（5GiB）。视频是原样
// 复制，单个转码产物与原片视频流同量级，必须有界；超限时在新任务
// 启动时淘汰最旧的已完成项。
const audioTranscodeCacheMaxBytes = int64(5) << 30

// audioTranscodeJobTimeout 是单次 ffmpeg 转码的最长时限（整部电影
// 的音频转码 + 远端读也在分钟级；30 分钟只防挂死，不参与正常流程）。
const audioTranscodeJobTimeout = 30 * time.Minute

// audioTranscodeFirstSegmentWait 是播放列表请求等首分片的最长时
// 间：ffmpeg 读到文件头 + 前几秒媒体后即出首分片，正常几秒内；
// 4K 25Mbps 远端 MKV + DTS 等高码率慢源上，探测输入 + 写完首分片
// （hls_time=6s）可能超过 20 秒（2026-12-30 查漏补缺 P1-3），故提到
// 60 秒——iOS Safari 原生 <video> 路径没有 503 重试，过早 503 即
// 起播失败。等待上限到仍不出才返回 503，由前端重试（此时任务已在
// 跑、缓存正在变热）。
// 用 var 而非 const：单测可临时缩短等待上限，不真等 60 秒。
var audioTranscodeFirstSegmentWait = 60 * time.Second

// ---- 开关 -----------------------------------------------------------------

// audioTranscodeEnabled 是总开关（system_configs.web_audio_transcode_enabled，
// 默认开、空值也开；关掉即恢复到本单之前：网页端看不到转码源）。
func (s *Server) audioTranscodeEnabled(ctx context.Context) bool {
	return s.shared.StoreBoolConfig(ctx, "web_audio_transcode_enabled", true, false)
}

// ---- 编解码归一化（与前端 decodeSupport.ts 同口径） -----------------------

func normTranscodeVideoCodec(raw string) string {
	c := strings.ToLower(raw)
	var b strings.Builder
	for _, ch := range c {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			b.WriteRune(ch)
		}
	}
	c = b.String()
	switch c {
	case "h265", "x265", "hvc1", "hev1":
		return "hevc"
	case "avc", "avc1", "x264":
		return "h264"
	case "vp09":
		return "vp9"
	}
	return c
}

func normTranscodeAudioCodec(raw string) string {
	c := strings.ToLower(raw)
	var b strings.Builder
	for _, ch := range c {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			b.WriteRune(ch)
		}
	}
	c = b.String()
	switch c {
	case "dca", "dtshd", "dtsma":
		return "dts"
	case "ddp", "ac3plus":
		return "eac3"
	case "mp4a":
		return "aac"
	}
	return c
}

// browserUndecodableAudio 是浏览器（MSE / 原生 <video>）解不了、
// 值得服务端转 AAC 的音频编码。AAC/MP3/Opus/FLAC/Vorbis 不在内——
// 浏览器自己能解，不必转。
func browserUndecodableAudio(codec string) bool {
	switch normTranscodeAudioCodec(codec) {
	case "eac3", "ac3", "dts", "truehd":
		return true
	}
	return false
}

// browserDecodableVideo 是 HLS 只转音频的前提：画面原样复制进 HLS
// 分片，浏览器必须能在分片容器里解出画面。H.264 在 TS 与 fMP4 两种
// 容器里 Safari 都有硬解；HEVC 按 Apple HLS 制作规范规则 1.5 必须
// 装 fMP4（本文件的 fMP4 分支），装进 TS 后 Safari 原生 HLS 只出
// 音频、不出画面（2026-12-08《古乐风华录》S01E01 黑屏事故：4K
// HEVC＋EAC3 走只转音频 HLS-TS，声音在播、画面全黑）；AV1/VP9 在
// Safari HLS 里同样无解。AV1/VP9 不再进这条路，改走软解/MSE
// （4K 第一顺位本就是 MSE）。
func browserDecodableVideo(codec string) bool {
	switch normTranscodeVideoCodec(codec) {
	case "h264", "hevc":
		return true
	}
	return false
}

// audioTranscodeUseFMP4 是分片容器决策（纯函数）：HEVC 必须装 fMP4，
// 其余（H.264）沿用 MPEG-TS。TS 分支仍禁 HEVC——本函数是唯一分流点，
// runAudioTranscodeJob 按它选 ffmpeg 参数与分片后缀。
func audioTranscodeUseFMP4(videoCodec string) bool {
	return normTranscodeVideoCodec(videoCodec) == "hevc"
}

// ---- 资格判定（纯函数） ----------------------------------------------------

// audioTranscodeEligible 判断一个 MediaSource 是否值得追加转码源：
// 默认音频轨浏览器解不了、且视频轨能在 HLS 分片（H.264 走 MPEG-TS、
// HEVC 走 fMP4）里被浏览器解出。返回被选中音频流的绝对流序号（Index，ffmpeg -map 0:N 用）
// 与是否符合。默认音频轨取 DefaultAudioStreamIndex，缺失时取第一
// 条音频轨。
// 注意：返回的是绝对流序号 Index，不是音频流中的序号——DTO 按
// ORDER BY id 写入、今天与文件顺序一致，但无强制约束；-map 0:a:N
// 按文件顺序消费，静默错轨的风险由绝对序号杜绝（见 runAudioTranscodeJob）。
func audioTranscodeEligible(source map[string]any) (audioStreamIndex int, ok bool) {
	streams, _ := source["MediaStreams"].([]any)
	var videoCodec string
	audioIdx := -1
	defAudioIdx := streamIndexVal(source["DefaultAudioStreamIndex"])
	for _, raw := range streams {
		st, _ := raw.(map[string]any)
		if st == nil {
			continue
		}
		typ, _ := st["Type"].(string)
		codec, _ := st["Codec"].(string)
		idx := streamIndexVal(st["Index"])
		switch strings.ToLower(typ) {
		case "video":
			if videoCodec == "" {
				videoCodec = codec
			}
		case "audio":
			if audioIdx < 0 || idx == defAudioIdx {
				audioIdx = idx
			}
		}
	}
	if audioIdx < 0 || !browserUndecodableAudio(audioCodecOf(streams, audioIdx)) {
		return 0, false
	}
	if videoCodec == "" || !browserDecodableVideo(videoCodec) {
		return 0, false
	}
	return audioIdx, true
}

func audioCodecOf(streams []any, idx int) string {
	for _, raw := range streams {
		st, _ := raw.(map[string]any)
		if st == nil {
			continue
		}
		if t, _ := st["Type"].(string); !strings.EqualFold(t, "audio") {
			continue
		}
		if streamIndexVal(st["Index"]) == idx {
			c, _ := st["Codec"].(string)
			return c
		}
	}
	return ""
}

// streamIndexVal 把 MediaStreams 里 Index（JSON 解码后为 float64，
// 直构时为 int）统一成 int；读不到返回 -1。
func streamIndexVal(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case string:
		if i, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			return i
		}
	}
	return -1
}

// ---- 转码源拼装（纯函数） --------------------------------------------------

// audioTranscodePlaylistURL 从主源的 DirectStreamUrl 派生 HLS 播放
// 列表地址：只换路径段、保留其余查询串（api_key / play_sign 鉴权
// 与加速改写都在里面），并把 MediaSourceId 换成转码源 Id、追加
// audio_index（被选中音频流的绝对流序号 Index，ffmpeg -map 0:N 用）。
func audioTranscodePlaylistURL(streamURL, guid string, audioStreamIndex int) (string, bool) {
	u, err := url.Parse(streamURL)
	if err != nil || u.Path == "" {
		return "", false
	}
	// 路径只换最后一段（/emby/Videos/{guid}/stream.mkv →
	// /emby/Videos/{guid}/audio-transcode.m3u8），保留前缀（含 /emby
	// 与可能的多级前缀），加速域名/线路入口原样继承。
	slash := strings.LastIndex(u.Path, "/")
	if slash < 0 {
		return "", false
	}
	u.Path = u.Path[:slash+1] + "audio-transcode.m3u8"
	q := u.Query()
	q.Set("MediaSourceId", guid+":"+audioTranscodeVariant)
	q.Set("audio_index", strconv.Itoa(audioStreamIndex))
	u.RawQuery = q.Encode()
	return u.String(), true
}

// buildAudioTranscodeSource 从主源深拷贝出转码源：Id/名/容器/音频
// 轨改写为转码后形态，字幕轨与 DeliveryUrl 原样保留（原生 <track>
// 与主源同口径出字幕）；地址指向 HLS 播放列表。
func buildAudioTranscodeSource(base map[string]any, guid, playlistURL string, audioStreamIndex int) map[string]any {
	src := deepCopyMap(base)
	src["Id"] = guid + ":" + audioTranscodeVariant
	if name, _ := base["Name"].(string); name != "" {
		src["Name"] = name + " · 音频转码"
	} else {
		src["Name"] = "音频转码"
	}
	// Container 是给前端探测用的口径：实际交付是 HLS（看 URL 的
	// .m3u8），但探测问的是容器内编码——mp4 + H264 + AAC 在各浏览
	// 器上都有明确答复；HLS 能否原生播由前端另用
	// canPlayType('application/vnd.apple.mpegurl') 单独裁决。
	src["Container"] = "mp4"
	src["Protocol"] = "Http"
	src["IsRemote"] = false
	src["DirectPlayUrl"] = playlistURL
	src["DirectStreamUrl"] = playlistURL
	src["TranscodingUrl"] = playlistURL
	src["SupportsDirectPlay"] = true
	src["SupportsDirectStream"] = true
	src["SupportsTranscoding"] = true
	src["Readiness"] = "ready"
	delete(src, "Path")
	// 音频轨改写为转码后形态：只改被选中的那条音频流（按绝对流序号
	// Index 匹配——audioTranscodeEligible 选中的本就是默认音频轨的
	// Index，或缺失时的第一条音频轨的 Index）。其余音频轨保留原样——
	// 播放器只认默认轨，探测也只看默认轨，不误导。
	if streams, _ := src["MediaStreams"].([]any); len(streams) > 0 {
		for _, raw := range streams {
			st, _ := raw.(map[string]any)
			if st == nil {
				continue
			}
			if t, _ := st["Type"].(string); !strings.EqualFold(t, "audio") {
				continue
			}
			if streamIndexVal(st["Index"]) != audioStreamIndex {
				continue
			}
			st["Codec"] = "aac"
			st["Channels"] = 2
			st["BitRate"] = 192000
			break
		}
		src["MediaStreams"] = streams
	}
	src["AudioCodec"] = "aac"
	return src
}

// audioTranscodeSource 是 PlaybackInfo 里的追加点：网页端请求、
// 开关开、主源符合条件时返回转码源，否则返回 nil（调用方原样跳过）。
// 只看 sources[0]（主源）；副本源各有自己的 PlaybackInfo 往返，
// 不在此处展开。
func (s *Server) audioTranscodeSource(ctx context.Context, r *http.Request, item *readapi.Item, sources []map[string]any) map[string]any {
	if r.Header.Get(audioTranscodeClientHeader) != audioTranscodeClientWeb {
		return nil
	}
	if !s.audioTranscodeEnabled(ctx) {
		return nil
	}
	if len(sources) == 0 || item == nil {
		return nil
	}
	base := sources[0]
	streamURL, _ := base["DirectStreamUrl"].(string)
	if strings.TrimSpace(streamURL) == "" {
		return nil
	}
	audioStreamIndex, ok := audioTranscodeEligible(base)
	if !ok {
		return nil
	}
	playlistURL, ok := audioTranscodePlaylistURL(streamURL, item.GUID, audioStreamIndex)
	if !ok {
		return nil
	}
	return buildAudioTranscodeSource(base, item.GUID, playlistURL, audioStreamIndex)
}

// ---- 缓存与任务 ------------------------------------------------------------

// audioTranscodeCacheDir 与字幕缓存（subCacheDir）同根：
// $EMBY_CACHE_DIR/transcode，缺省 /tmp/aetrix_cache/transcode。
func audioTranscodeCacheDir() string {
	base := os.Getenv("EMBY_CACHE_DIR")
	if base == "" {
		base = "/tmp/aetrix_cache"
	}
	return filepath.Join(base, "transcode")
}

// audioTranscodeSourceID 是源文件身份：Drive 条目用 drive_file_id，
// 其余用路径 + 大小——文件被替换即指纹变，下次重转。
func audioTranscodeSourceID(it *readapi.Item) string {
	if it == nil {
		return ""
	}
	if fid := strings.TrimSpace(derefStr(it.DriveFileID)); fid != "" {
		return "drive:" + fid
	}
	size := int64(0)
	if it.Size != nil {
		size = *it.Size
	}
	return "path:" + derefStr(it.FilePath) + "|" + strconv.FormatInt(size, 10)
}

// audioTranscodeFingerprint 是缓存/任务的键：条目 + 音频流绝对序号
// + 源文件身份。指纹文件落盘，进程重启后仍可复用已完成缓存。
// 注意：2026-12-09 前键里是音频流中的序号，改绝对序号后旧指纹
// 对应的缓存目录成孤儿，由 5GiB 淘汰兜底清理，不手动删。
func audioTranscodeFingerprint(guid string, audioStreamIndex int, sourceID string) string {
	sum := sha256.Sum256([]byte(guid + "|" + strconv.Itoa(audioStreamIndex) + "|" + sourceID))
	return guid + "-a" + strconv.Itoa(audioStreamIndex) + "-" + hex.EncodeToString(sum[:])[:12]
}

type audioTranscodeJob struct {
	fingerprint string
	dir         string
	done        bool
	err         error
	startedAt   time.Time
	finishedMs  int64
	// fmp4 是分片容器决策（ensureAudioTranscodeJob 启动时定死）：
	// true = HEVC 走 fMP4（seg-*.m4s + init.mp4），false = H.264
	// 走 MPEG-TS（seg-*.ts）。任务一旦启动不再改，播放列表等待
	// 与改写按磁盘上实际出现的分片后缀识别，不依赖本字段。
	fmp4 bool
	// audioIn 是被选中音频流的实际编码（日志用）：启动任务时从
	// emby_media_streams 按绝对流序号取到，不用条目级 AudioCodec
	// 摘要字段（见 audioTranscodeAudioIn）。
	audioIn string
}

// state 加锁读任务终态（写侧在 finishAudioTranscodeJob 与任务收尾
// 处持同一把锁；等待循环不许裸读 done/err，-race 会报）。
func (j *audioTranscodeJob) state() (done bool, err error) {
	audioTranscodeJobsMu.Lock()
	defer audioTranscodeJobsMu.Unlock()
	return j.done, j.err
}

var (
	audioTranscodeJobsMu sync.Mutex
	audioTranscodeJobs   = map[string]*audioTranscodeJob{}
	// audioTranscodeNoted 记最近一次转码播放打点（userID|guid → 时间），
	// 播放列表在播放中会周期性重取，打点 60 秒内只记一次。
	// 审计 M-2：插入时清理 1 分钟前过期键并封顶条目数，防长期增长。
	audioTranscodeNotedMu sync.Mutex
	audioTranscodeNoted   = map[string]time.Time{}
)

const (
	audioTranscodeNotedWindow     = time.Minute
	audioTranscodeNotedMaxEntries = 4096
)

// audioTranscodeNotedShouldRecord 在打点窗口内判重、顺带清理过期键并
// 维持条目上限；需要记入时写入当前时间并返回 true。
func audioTranscodeNotedShouldRecord(key string, now time.Time) bool {
	audioTranscodeNotedMu.Lock()
	defer audioTranscodeNotedMu.Unlock()
	if last, ok := audioTranscodeNoted[key]; ok && now.Sub(last) < audioTranscodeNotedWindow {
		return false
	}
	for k, ts := range audioTranscodeNoted {
		if now.Sub(ts) >= audioTranscodeNotedWindow {
			delete(audioTranscodeNoted, k)
		}
	}
	if _, exists := audioTranscodeNoted[key]; !exists && len(audioTranscodeNoted) >= audioTranscodeNotedMaxEntries {
		var oldestKey string
		var oldest time.Time
		first := true
		for k, ts := range audioTranscodeNoted {
			if first || ts.Before(oldest) {
				oldestKey, oldest, first = k, ts, false
			}
		}
		if oldestKey != "" {
			delete(audioTranscodeNoted, oldestKey)
		}
	}
	audioTranscodeNoted[key] = now
	return true
}

func audioTranscodeJobDir(fingerprint string) string {
	return filepath.Join(audioTranscodeCacheDir(), fingerprint)
}

func audioTranscodePlaylistPath(dir string) string {
	return filepath.Join(dir, "playlist.m3u8")
}

// audioTranscodePlaylistReady 判定播放列表是否已经可供播放：文件可读、
// 以 #EXTM3U 开头，且至少含一条 .ts / .m4s 分片行。
//
// 不能拿「分片文件存在」当就绪信号：ffmpeg 的 HLS 封装在首包到来时就
// 建出 seg-00000.*（fMP4 还有 init.mp4），但 playlist.m3u8 要等首分片
// （hls_time=6s）写完后由 playlist.m3u8.tmp 原子改名才出现。慢源（4K
// 高码率远端 MKV）上 ffmpeg 探测/读首分片耗时超过 500ms 轮询间隔，只
// 盯分片会在播放列表落地前读到空盘、误回 502「转码播放列表暂不可用」
// （2026-12-30《捕风追影》4K 案：6.5s 时 seg-00000.m4s 刚建、playlist
// 尚未写，iOS Safari 直接报错）。就绪即代表首分片已完整落盘，放行不会
// 让播放器拿到半截分片。
func audioTranscodePlaylistReady(dir string) bool {
	raw, err := os.ReadFile(audioTranscodePlaylistPath(dir))
	if err != nil {
		return false
	}
	return audioTranscodePlaylistBodyReady(raw)
}

// audioTranscodePlaylistBodyReady 是 audioTranscodePlaylistReady 的纯
// 字节版（也用于已读出内容后的二次确认）。
func audioTranscodePlaylistBodyReady(raw []byte) bool {
	text := string(raw)
	if !strings.HasPrefix(text, "#EXTM3U") {
		return false
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasSuffix(line, ".ts") || strings.HasSuffix(line, ".m4s") {
			return true
		}
	}
	return false
}

func audioTranscodeFingerprintPath(dir string) string {
	return filepath.Join(dir, ".fingerprint")
}

// audioTranscodeCacheComplete 判定磁盘缓存是否可直接复用：指纹文件
// 一致、且播放列表带 #EXT-X-ENDLIST（ffmpeg 正常收尾才会写）。
func audioTranscodeCacheComplete(dir, fingerprint string) bool {
	raw, err := os.ReadFile(audioTranscodeFingerprintPath(dir))
	if err != nil || strings.TrimSpace(string(raw)) != fingerprint {
		return false
	}
	pl, err := os.ReadFile(audioTranscodePlaylistPath(dir))
	if err != nil {
		return false
	}
	return bytes.Contains(pl, []byte("#EXT-X-ENDLIST"))
}

// ensureAudioTranscodeJob 取到或启动转码任务：内存里有活任务直接
// 复用；磁盘有完整缓存则不启动；否则起一个 ffmpeg 后台任务。
// 调用方只读任务状态，不阻塞等转码完成。
func (s *Server) ensureAudioTranscodeJob(ctx context.Context, it *readapi.Item, audioStreamIndex int) (*audioTranscodeJob, string, error) {
	fingerprint := audioTranscodeFingerprint(it.GUID, audioStreamIndex, audioTranscodeSourceID(it))
	dir := audioTranscodeJobDir(fingerprint)
	audioTranscodeJobsMu.Lock()
	if job, ok := audioTranscodeJobs[fingerprint]; ok {
		audioTranscodeJobsMu.Unlock()
		return job, dir, nil
	}
	if audioTranscodeCacheComplete(dir, fingerprint) {
		audioTranscodeJobsMu.Unlock()
		return nil, dir, nil
	}
	job := &audioTranscodeJob{fingerprint: fingerprint, dir: dir, startedAt: time.Now()}
	audioTranscodeJobs[fingerprint] = job
	audioTranscodeJobsMu.Unlock()

	// 被选中音频流的实际编码随任务带上（日志用）：此时请求上下文
	// 仍在，直接从库里按绝对流序号取；查不到留空，不编造。
	// 写在 go 启动前——go 语句是 happens-before 边，任务内读安全；
	// 除转码任务收尾外无人读该字段。
	job.audioIn = s.audioTranscodeAudioIn(ctx, it, audioStreamIndex)
	// 分片容器决策随任务带上（HEVC→fMP4、其余→TS）：同样在请求
	// 上下文仍在时从流表取第一条视频轨的实际编码；流表查不到时
	// 回落条目级 VideoCodec 摘要，再查不到默认 TS（旧行为）。
	job.fmp4 = audioTranscodeUseFMP4(s.audioTranscodeVideoCodec(ctx, it))

	// 启动前先腾空间：超 5GiB 时淘汰最旧的已完成项（不含本任务）。
	audioTranscodeEvictIfNeeded(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		s.finishAudioTranscodeJob(job, err, "mkdir")
		return job, dir, err
	}
	// 残留的未完成产物（上次异常退出/旧进程）先清，避免 ffmpeg
	// 续写半截分片；完整缓存已在上一步排除，不会误删。fMP4 的
	// init.mp4 与 .m4s 分片与 TS 的 .ts 分片同属残留，一并清。
	_ = os.Remove(audioTranscodePlaylistPath(dir))
	_ = os.Remove(filepath.Join(dir, "init.mp4"))
	entries, _ := filepath.Glob(filepath.Join(dir, "seg-*.ts"))
	for _, e := range entries {
		_ = os.Remove(e)
	}
	entries, _ = filepath.Glob(filepath.Join(dir, "seg-*.m4s"))
	for _, e := range entries {
		_ = os.Remove(e)
	}
	_ = os.Remove(audioTranscodeFingerprintPath(dir))

	go s.runAudioTranscodeJob(ctx, it, audioStreamIndex, job)
	return job, dir, nil
}

// ---- 并发闸 -----------------------------------------------------------------
//
// audioTranscodeGate 是 ffmpeg 并发闸（工程攻坚批 7）：同时运行的
// 转码任务数有界，超限任务排队等待。排队期间播放列表请求走既有
// 口径——等首分片 60 秒、超时 503「转码准备中，请稍后重试」前端
// 重试，不新增用户可见错误。limit 可热调：每个任务启动时现读
// 配置（web_audio_transcode_max_concurrent），调大立即放行排队者，
// 调小不打断在跑任务、只收紧后续放行。队列本身也有界，满了新
// 任务直接失败（与 ffmpeg 失败同形 502，前端走既有回落），不无
// 限堆积等待 goroutine。
type audioTranscodeGate struct {
	mu      sync.Mutex
	cond    *sync.Cond
	running int
	waiting int
	limit   int
}

func newAudioTranscodeGate(limit int) *audioTranscodeGate {
	g := &audioTranscodeGate{limit: limit}
	g.cond = sync.NewCond(&g.mu)
	return g
}

// acquire 取得一个运行名额：未满立即返回 true；已满排队等待，
// 等待者数达到 maxWaiting 时立即返回 false（队列满）。
func (g *audioTranscodeGate) acquire(maxWaiting int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running < g.limit {
		g.running++
		return true
	}
	if g.waiting >= maxWaiting {
		return false
	}
	g.waiting++
	for g.running >= g.limit {
		g.cond.Wait()
	}
	g.waiting--
	g.running++
	return true
}

func (g *audioTranscodeGate) release() {
	g.mu.Lock()
	g.running--
	g.cond.Broadcast()
	g.mu.Unlock()
}

func (g *audioTranscodeGate) setLimit(limit int) {
	g.mu.Lock()
	g.limit = limit
	g.cond.Broadcast()
	g.mu.Unlock()
}

func (g *audioTranscodeGate) waitingCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.waiting
}

// audioTranscodeMaxWaiting 是排队等待的任务数上限（distinct 条目
// 才各占一席，同条目在 ensureAudioTranscodeJob 已去重）。
const audioTranscodeMaxWaiting = 64

// audioTranscodeMaxConcurrentCap 是配置并发数的硬上限，防误填
// 大数把闸架空。
const audioTranscodeMaxConcurrentCap = 32

// audioTranscodeDefaultMaxConcurrent 是未配置时的缺省并发：核数
// 一半、夹在 2–4（计划口径）。ffmpeg 只转音频＋视频复制，CPU
// 不重，主要成本是上游读带宽，4 路足够覆盖正常并发点播。
func audioTranscodeDefaultMaxConcurrent() int {
	n := runtime.NumCPU() / 2
	if n < 2 {
		n = 2
	}
	if n > 4 {
		n = 4
	}
	return n
}

// parseAudioTranscodeMaxConcurrent 解析配置值：缺失/空/非法/非正
// 回缺省，合法值夹到硬上限。
func parseAudioTranscodeMaxConcurrent(raw string, found bool) int {
	if !found {
		return audioTranscodeDefaultMaxConcurrent()
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return audioTranscodeDefaultMaxConcurrent()
	}
	if n > audioTranscodeMaxConcurrentCap {
		n = audioTranscodeMaxConcurrentCap
	}
	return n
}

// audioTranscodeGateInst 是全进程唯一的转码并发闸（proto 单进程
// 服务全部转码请求）。
var audioTranscodeGateInst = newAudioTranscodeGate(audioTranscodeDefaultMaxConcurrent())

// audioTranscodeMaxConcurrent 现读配置的并发上限（热读，与
// web_audio_transcode_enabled 同族；无库连接时回缺省）。
func (s *Server) audioTranscodeMaxConcurrent(ctx context.Context) int {
	if s == nil || s.pool == nil {
		return audioTranscodeDefaultMaxConcurrent()
	}
	raw, found := s.gateConfigValue(ctx, "web_audio_transcode_max_concurrent")
	return parseAudioTranscodeMaxConcurrent(raw, found)
}

func (s *Server) finishAudioTranscodeJob(job *audioTranscodeJob, err error, stage string) {
	audioTranscodeJobsMu.Lock()
	job.done = true
	job.err = err
	job.finishedMs = time.Since(job.startedAt).Milliseconds()
	delete(audioTranscodeJobs, job.fingerprint)
	audioTranscodeJobsMu.Unlock()
	if err != nil {
		s.log.Error("audio_transcode failed", "fingerprint", job.fingerprint, "stage", stage, "ms", job.finishedMs, "error", err.Error())
	}
}

// runAudioTranscodeJob 在后台跑 ffmpeg：视频原样复制、只转被选中音频
// 轨为 AAC 立体声，写 HLS（6 秒分片、全量列表）。分片容器按 job.fmp4
// 分流：HEVC 走 fMP4（seg-*.m4s + init.mp4），其余走 MPEG-TS
// （seg-*.ts）。输入与直放同源：
// resolvePlayTarget 的解析结果（挂载 rc 地址或本地路径）；带鉴权
// 头的远端地址经 -headers 传入。
// 音频映射用绝对流序号 -map 0:N（N 是 emby_media_streams 的
// stream_index）：-map 0:a:M 按文件顺序消费，DTO 顺序与文件顺序
// 今天一致只因写入按 ORDER BY id、无强制约束，绝对序号杜绝静默错轨。
func (s *Server) runAudioTranscodeJob(ctx context.Context, it *readapi.Item, audioStreamIndex int, job *audioTranscodeJob) {
	start := time.Now()
	ffmpeg, err := audioTranscodeFFmpegPath()
	if err != nil {
		s.finishAudioTranscodeJob(job, err, "ffmpeg-missing")
		return
	}
	// 并发闸：超限排队（播放列表侧走既有 503「转码准备中」重试），
	// 队列满才失败。名额在解析输入前取得，上游解析与 ffmpeg 一并
	// 有界；排队时长不吃 30 分钟任务时限（runCtx 在取得名额后建）。
	audioTranscodeGateInst.setLimit(s.audioTranscodeMaxConcurrent(ctx))
	queueStart := time.Now()
	if !audioTranscodeGateInst.acquire(audioTranscodeMaxWaiting) {
		s.finishAudioTranscodeJob(job, fmt.Errorf("转码排队已满，请稍后重试"), "queue-full")
		return
	}
	defer audioTranscodeGateInst.release()
	queueMs := time.Since(queueStart).Milliseconds()
	// 输入解析与直放同源（playTargetFor：锚挂载 + 解析缓存 + 打点）。
	var userID *int64
	target, ge := s.playTargetFor(ctx, userID, it, "")
	if ge != nil {
		s.finishAudioTranscodeJob(job, fmt.Errorf("resolve input: %s", ge.Detail), "resolve")
		return
	}
	input := strings.TrimSpace(target.Value)
	if input == "" {
		s.finishAudioTranscodeJob(job, fmt.Errorf("empty input target"), "resolve")
		return
	}
	runCtx, cancel := context.WithTimeout(context.Background(), audioTranscodeJobTimeout)
	defer cancel()
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	if target.Kind == "url" {
		if h := audioTranscodeFFmpegHeaders(target.Headers); h != "" {
			args = append(args, "-headers", h)
		}
		// 远端读超时 30 秒：挂载抖动不让 ffmpeg 无限挂住。
		args = append(args, "-rw_timeout", "30000000")
	}
	args = append(args,
		"-i", input,
		"-map", "0:v:0", "-c:v", "copy",
		"-map", fmt.Sprintf("0:%d", audioStreamIndex), "-c:a", "aac", "-b:a", "192k", "-ac", "2",
	)
	if job.fmp4 {
		// HEVC 必须装 fMP4（Apple HLS 制作规范规则 1.5）：分片为
		// seg-*.m4s + init.mp4（播放列表 #EXT-X-MAP 引用）；视频
		// tag 定死 hvc1——ffmpeg 默认写 hev1，Apple HLS 要求 HEVC
		// 用 hvc1，hev1 在 Safari 原生 HLS 里解不出（本地 ffmpeg
		// 8.1.2 实测：不加 -tag:v hvc1 时 init.mp4 里视频 tag 为
		// hev1；加后为 hvc1、播放列表可完整解码）。
		args = append(args,
			"-tag:v", "hvc1",
			"-f", "hls", "-hls_time", "6", "-hls_list_size", "0",
			"-hls_flags", "+independent_segments",
			"-hls_segment_type", "fmp4",
			"-hls_fmp4_init_filename", "init.mp4",
			"-hls_segment_filename", filepath.Join(job.dir, "seg-%05d.m4s"),
			audioTranscodePlaylistPath(job.dir),
		)
	} else {
		args = append(args,
			"-f", "hls", "-hls_time", "6", "-hls_list_size", "0",
			"-hls_flags", "+independent_segments",
			"-hls_segment_filename", filepath.Join(job.dir, "seg-%05d.ts"),
			audioTranscodePlaylistPath(job.dir),
		)
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(runCtx, ffmpeg, args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		s.finishAudioTranscodeJob(job, fmt.Errorf("ffmpeg: %w: %s", err, truncateTail(stderr.String(), 500)), "ffmpeg")
		return
	}
	// 收尾：指纹落盘（下次直接复用），日志记 in/out 与耗时。
	_ = os.WriteFile(audioTranscodeFingerprintPath(job.dir), []byte(job.fingerprint), 0o644)
	ms := time.Since(start).Milliseconds()
	audioTranscodeJobsMu.Lock()
	job.done = true
	job.finishedMs = ms
	delete(audioTranscodeJobs, job.fingerprint)
	audioTranscodeJobsMu.Unlock()
	s.log.Info("audio_transcode done", "guid", it.GUID, "audio_stream_index", audioStreamIndex,
		"audio_in", job.audioIn, "audio_out", "aac", "ms", ms, "queue_ms", queueMs)
}

// audioTranscodeVideoCodec 取第一条视频轨的实际编码（分片容器决策
// 用）：与 audioTranscodeAudioIn 同口径，先从 emby_media_streams
// 取；流表查不到时回落条目级 VideoCodec 摘要（单视频轨文件里与流
// 表一致），再查不到返回 ""（调用方默认 TS，不编造）。
func (s *Server) audioTranscodeVideoCodec(ctx context.Context, it *readapi.Item) string {
	if s == nil || it == nil {
		return ""
	}
	if s.pool != nil {
		for _, st := range s.itemStreams(ctx, it.ID) {
			if strings.EqualFold(st.StreamType, "video") {
				if c := strings.TrimSpace(st.Codec); c != "" {
					return c
				}
			}
		}
	}
	return strings.TrimSpace(derefStr(it.VideoCodec))
}

// audioTranscodeAudioIn 取被选中音频流的实际编码（日志用）：按绝对
// 流序号从 emby_media_streams 里取。不再用条目级 AudioCodec 摘要
// 字段——多轨文件里摘要只取了其中一条轨，2026-12-08《古乐风华录》
// S01E01 一案即因此把真实 EAC3→AAC 转码误读为 AAC→AAC 白转。
// 无库连接（测试 Server）或查不到时返回 ""（日志留空，不编造）。
func (s *Server) audioTranscodeAudioIn(ctx context.Context, it *readapi.Item, audioStreamIndex int) string {
	if s == nil || s.pool == nil || it == nil {
		return ""
	}
	for _, st := range s.itemStreams(ctx, it.ID) {
		if strings.EqualFold(st.StreamType, "audio") && st.StreamIndex == int64(audioStreamIndex) {
			return strings.TrimSpace(st.Codec)
		}
	}
	return ""
}

// audioTranscodeFFmpegPath 取 ffmpeg 可执行路径（与字幕抽取同口径：
// EMBY_FFMPEG_PATH 优先，否则 PATH 里的 ffmpeg；缺了恒 503）。
func audioTranscodeFFmpegPath() (string, error) {
	ffmpeg := ffmpegPath()
	if _, err := exec.LookPath(ffmpeg); err != nil {
		return "", fmt.Errorf("服务器未安装 ffmpeg，无法转码音频")
	}
	return ffmpeg, nil
}

// audioTranscodeFFmpegHeaders 把 playTarget 的鉴权头拼成 ffmpeg
// -headers 串（CRLF 分隔、键排序定序）；空则不传。
func audioTranscodeFFmpegHeaders(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		v := strings.TrimSpace(headers[k])
		if v == "" {
			continue
		}
		b.WriteString(k)
		b.WriteString(": ")
		b.WriteString(v)
		b.WriteString("\r\n")
	}
	return b.String()
}

func truncateTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// audioTranscodeEvictIfNeeded 在新任务启动前把缓存总量压回 5GiB
// 以内：只动已完成（带 ENDLIST）或 1 小时以上未动的残项，且绝不
// 动本次任务自己的目录。
func audioTranscodeEvictIfNeeded(exceptDir string) {
	root := audioTranscodeCacheDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	type dirInfo struct {
		path  string
		size  int64
		mtime time.Time
	}
	var dirs []dirInfo
	var total int64
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(root, e.Name())
		var size int64
		_ = filepath.Walk(p, func(_ string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() {
				size += info.Size()
			}
			return nil
		})
		mt := time.Now()
		if info, err := os.Stat(p); err == nil {
			mt = info.ModTime()
		}
		dirs = append(dirs, dirInfo{path: p, size: size, mtime: mt})
		total += size
	}
	if total <= audioTranscodeCacheMaxBytes {
		return
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mtime.Before(dirs[j].mtime) })
	for _, d := range dirs {
		if total <= audioTranscodeCacheMaxBytes {
			break
		}
		if d.path == exceptDir {
			continue
		}
		pl, err := os.ReadFile(audioTranscodePlaylistPath(d.path))
		complete := err == nil && bytes.Contains(pl, []byte("#EXT-X-ENDLIST"))
		stale := time.Since(d.mtime) > time.Hour
		if !complete && !stale {
			continue
		}
		if err := os.RemoveAll(d.path); err == nil {
			total -= d.size
		}
	}
}

// ---- HLS 服务 -----------------------------------------------------------------

// audioTranscodeCountWriter 只数实际写出字节（Range 只取一段时只
// 计该段），供转码 HLS 流量计量用；Header/WriteHeader 直透内层。
// 注意不实现 io.ReaderFrom：http.ServeContent 的 io.CopyN 才走
// Write，字节不会绕过计数。
type audioTranscodeCountWriter struct {
	inner http.ResponseWriter
	bytes int64
}

func (c *audioTranscodeCountWriter) Header() http.Header { return c.inner.Header() }

func (c *audioTranscodeCountWriter) WriteHeader(status int) { c.inner.WriteHeader(status) }

func (c *audioTranscodeCountWriter) Write(p []byte) (int, error) {
	n, err := c.inner.Write(p)
	c.bytes += int64(n)
	return n, err
}

func (c *audioTranscodeCountWriter) Flush() {
	if f, ok := c.inner.(http.Flusher); ok {
		f.Flush()
	}
}

// noteAudioTranscodeBytes 把一次转码 HLS 出流记进流量日账（"local"
// 桶：分片与播放列表均由本地转码缓存目录落盘提供，与本地直供
// 路径同义；配额门 relay+local 合计，用户侧无差别）。只计实际
// 写出字节；0 字节（HEAD、未写出、错误响应）不记。ffmpeg 任务
// 的上游读取（服务器→网盘）不是用户流量，不在这里计。
func (s *Server) noteAudioTranscodeBytes(user *readapi.User, r *http.Request, n int64) {
	if user == nil || n <= 0 {
		return
	}
	s.trafficNoteBytes(user.ID, r.Host, n, "local")
}

// handleAudioTranscodeHLS 分发 HLS 播放列表与分片请求（handleVideoHLS
// 在鉴权后调入）。路径形：
//
//	audio-transcode.m3u8            → 播放列表
//	audio-transcode/seg-00000.ts    → 分片（H.264，MPEG-TS）
//	audio-transcode/seg-00000.m4s   → 分片（HEVC，fMP4）
//	audio-transcode/init.mp4        → 初始化段（HEVC，fMP4）
func (s *Server) handleAudioTranscodeHLS(w http.ResponseWriter, r *http.Request, params map[string]string, user *readapi.User, it *readapi.Item) {
	tp := params["transcode_path"]
	ctx := r.Context()
	// 订阅门（与直放同级）：过期订阅不许继续用转码流；play_sign
	// 的 TTL 另在 s7AuthItem 的签名校验里兜底。
	if ge := s.ensurePlaybackAllowedReq(ctx, r, user); ge != nil {
		writeS7Error(w, gateToS7(ge))
		return
	}
	audioStreamIndex, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("audio_index")))
	if err != nil || audioStreamIndex < 0 {
		writeDetail(w, http.StatusBadRequest, "缺少音频流序号")
		return
	}
	if tp == "audio-transcode.m3u8" {
		s.serveAudioTranscodePlaylist(w, r, user, it, audioStreamIndex)
		return
	}
	if strings.HasPrefix(tp, "audio-transcode/") {
		seg := strings.TrimPrefix(tp, "audio-transcode/")
		if seg == "" || strings.Contains(seg, "/") || strings.Contains(seg, "..") {
			writeDetail(w, http.StatusBadRequest, "分片路径不合法")
			return
		}
		// 分片与 fMP4 初始化段：.ts（H.264）、.m4s 与 init.mp4
		// （HEVC fMP4）；其余后缀一律 404。
		if strings.HasSuffix(seg, ".ts") || strings.HasSuffix(seg, ".m4s") || seg == "init.mp4" {
			s.serveAudioTranscodeSegment(w, r, user, it, audioStreamIndex, seg)
			return
		}
	}
	writeDetail(w, http.StatusNotFound, "转码流不存在")
}

// serveAudioTranscodePlaylist  serve 播放列表：任务未起则起任务；
// 首分片未出时最多等 60 秒；分片行改写为带鉴权查询串的绝对地址
// （相对引用会丢查询串，鉴权随之丢失）。
func (s *Server) serveAudioTranscodePlaylist(w http.ResponseWriter, r *http.Request, user *readapi.User, it *readapi.Item, audioStreamIndex int) {
	ctx := r.Context()
	job, dir, err := s.ensureAudioTranscodeJob(ctx, it, audioStreamIndex)
	if err != nil {
		writeDetail(w, http.StatusBadGateway, "转码启动失败："+err.Error())
		return
	}
	// 等播放列表就绪（不能只等分片文件出现：ffmpeg 会先建出
	// seg-00000.*，首分片写完才写出 playlist.m3u8，见
	// audioTranscodePlaylistReady 注释）：ffmpeg 读到文件头 + 前几秒
	// 即出首分片；等待上限到了还不出，任务大概率卡在远端读上，先回
	// 503 让播放器重试（任务继续跑）。
	deadline := time.Now().Add(audioTranscodeFirstSegmentWait)
	for !audioTranscodePlaylistReady(dir) {
		if job == nil {
			// 磁盘缓存路径（audioTranscodeCacheComplete 已校验 ENDLIST）：
			// 没有在跑的任务会再写文件，别空等到超时。
			break
		}
		// 任务已结束（成功应已有播放列表；失败则下方按 jobErr 回
		// 502，不在这里空等满等待上限）。
		if done, _ := job.state(); done {
			break
		}
		if time.Now().After(deadline) {
			w.Header().Set("Retry-After", "3")
			writeDetail(w, http.StatusServiceUnavailable, "转码准备中，请稍后重试")
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	raw, err := os.ReadFile(audioTranscodePlaylistPath(dir))
	if err != nil || !audioTranscodePlaylistBodyReady(raw) {
		if job != nil {
			if done, jobErr := job.state(); done && jobErr != nil {
				writeDetail(w, http.StatusBadGateway, "转码失败："+jobErr.Error())
				return
			}
		}
		writeDetail(w, http.StatusBadGateway, "转码播放列表暂不可用")
		return
	}
	// 播放列表就绪但任务已失败：ffmpeg 写出首分片（playlist.m3u8 原子
	// 改名落地）后中途异常退出时，盘上留下的是无 #EXT-X-ENDLIST 的半截
	// 播放列表，不会再生长。不能按 200 发出去（播放器会当作直播列表
	// 一直等后续分片），与上面的失败分支同口径回 502「转码失败」。
	// 任务仍在跑（未 done）或正常转完（ENDLIST 已写）不受影响。
	if job != nil {
		if done, jobErr := job.state(); done && jobErr != nil && !bytes.Contains(raw, []byte("#EXT-X-ENDLIST")) {
			writeDetail(w, http.StatusBadGateway, "转码失败："+jobErr.Error())
			return
		}
	}
	s.noteAudioTranscodePlay(it, user)
	body := rewriteAudioTranscodePlaylist(raw, s.audioTranscodeSegmentBase(r, it), r.URL.Query().Encode())
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-cache")
	cw := &audioTranscodeCountWriter{inner: w}
	_, _ = cw.Write(body)
	s.noteAudioTranscodeBytes(user, r, cw.bytes)
}

// audioTranscodeSegmentBase 是分片绝对地址的前缀（与播放列表同一
// 入口：线路/加速域名与 PlaybackInfo 下发的流地址同源）。
func (s *Server) audioTranscodeSegmentBase(r *http.Request, it *readapi.Item) string {
	base := strings.TrimSuffix(s.shared.ClientBaseURL(r), "/")
	return base + "/emby/Videos/" + it.GUID + "/audio-transcode"
}

// rewriteAudioTranscodePlaylist 把 ffmpeg 写的相对分片行改成绝对
// 地址（带鉴权查询串）；非分片行原样保留；末行不完整（ffmpeg 正
// 在重写、读到半截）时丢弃该行。fMP4 播放列表另有
// #EXT-X-MAP:URI="init.mp4" 行：相对引用会按播放列表地址解析到
// /Videos/{guid}/init.mp4（不存在），同样改写为绝对地址。
func rewriteAudioTranscodePlaylist(raw []byte, segBase, query string) []byte {
	text := string(raw)
	if !strings.HasSuffix(text, "\n") {
		if idx := strings.LastIndex(text, "\n"); idx >= 0 {
			text = text[:idx+1]
		} else {
			text = ""
		}
	}
	absURL := func(ref string) string {
		abs := segBase + "/" + strings.TrimPrefix(ref, "./")
		if query != "" {
			abs += "?" + query
		}
		return abs
	}
	var out strings.Builder
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-MAP:URI=\"") && strings.HasSuffix(line, "\"") {
			uri := line[len("#EXT-X-MAP:URI=\"") : len(line)-1]
			if !strings.Contains(uri, "://") {
				out.WriteString("#EXT-X-MAP:URI=\"" + absURL(uri) + "\"\n")
				continue
			}
		}
		if (strings.HasSuffix(line, ".ts") || strings.HasSuffix(line, ".m4s")) && !strings.Contains(line, "://") {
			out.WriteString(absURL(line))
			out.WriteString("\n")
			continue
		}
		out.WriteString(line)
		out.WriteString("\n")
	}
	return []byte(out.String())
}

// serveAudioTranscodeSegment serve 单个分片（已落盘的静态文件；
// 未生成返回 404，播放器按 HLS 语义重试）。也 serve fMP4 的初始
// 化段 init.mp4。Content-Type 按后缀：.ts → video/MP2T，.m4s →
// video/iso.segment，init.mp4 → video/mp4。
func (s *Server) serveAudioTranscodeSegment(w http.ResponseWriter, r *http.Request, user *readapi.User, it *readapi.Item, audioStreamIndex int, seg string) {
	fingerprint := audioTranscodeFingerprint(it.GUID, audioStreamIndex, audioTranscodeSourceID(it))
	path := filepath.Join(audioTranscodeJobDir(fingerprint), seg)
	f, err := os.Open(path)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "分片尚未生成")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		writeDetail(w, http.StatusNotFound, "分片尚未生成")
		return
	}
	switch {
	case strings.HasSuffix(seg, ".m4s"):
		w.Header().Set("Content-Type", "video/iso.segment")
	case seg == "init.mp4":
		w.Header().Set("Content-Type", "video/mp4")
	default:
		w.Header().Set("Content-Type", "video/MP2T")
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	cw := &audioTranscodeCountWriter{inner: w}
	http.ServeContent(cw, r, seg, st.ModTime(), f)
	s.noteAudioTranscodeBytes(user, r, cw.bytes)
}

// noteAudioTranscodePlay 把转码播放记进起播事件（与直放同表，
// method=audio_transcode）；同一用户同一条目 60 秒内只记一次，
// 播放中周期性重取播放列表不刷屏。
func (s *Server) noteAudioTranscodePlay(it *readapi.Item, user *readapi.User) {
	if it == nil || user == nil {
		return
	}
	key := strconv.FormatInt(user.ID, 10) + "|" + it.GUID
	if !audioTranscodeNotedShouldRecord(key, time.Now()) {
		return
	}
	uid := user.ID
	s.notePlayStartSafe(it, playStartEvent{
		UserID: &uid, Method: "audio_transcode", Variant: audioTranscodeVariant,
		Result: "ok",
	})
}
