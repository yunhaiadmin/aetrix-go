package proto

// 网页播放器音频转码兜底（2026-12-08）的纯函数回归：资格判定、
// 播放列表地址派生、转码源拼装、播放列表改写、指纹、缓存淘汰。
// 不碰 DB、不启 ffmpeg、不走 HTTP，CI build-test 可直接跑。

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/period"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

func audioTranscodeTestSource(container, video, audio string, defAudioIdx int) map[string]any {
	streams := []any{
		map[string]any{"Index": 0, "Type": "Video", "Codec": video},
		map[string]any{"Index": 1, "Type": "Audio", "Codec": audio, "Channels": 6, "BitRate": 768000},
		map[string]any{"Index": 2, "Type": "Subtitle", "Codec": "subrip", "Language": "eng", "DeliveryUrl": "/emby/Videos/g/Subtitles/2/0/Stream.vtt?api_key="},
	}
	return map[string]any{
		"Id": "guid123", "Name": "香肠派对 S01E01", "Container": container,
		"MediaStreams": streams, "DefaultAudioStreamIndex": defAudioIdx,
		"DirectStreamUrl": "/emby/Videos/guid123/stream.mkv?static=true&MediaSourceId=guid123&api_key=k&uid=1&exp=2&sign=s",
	}
}

func TestAudioTranscodeEligible(t *testing.T) {
	cases := []struct {
		name      string
		container string
		video     string
		audio     string
		want      bool
	}{
		{"参考项 MKV H264+EAC3", "mkv", "h264", "eac3", true},
		{"DTS 5.1", "mkv", "h264", "dts", true},
		{"TrueHD", "mkv", "h264", "truehd", true},
		{"AC3", "mkv", "h264", "ac3", true},
		{"DDP 归一为 EAC3", "mkv", "h264", "ddp", true},
		{"DTS-HD 归一为 DTS", "mkv", "h264", "dtshd", true},
		{"HEVC 进 HLS-fMP4（画面原样复制、只转音频）", "mkv", "hevc", "eac3", true},
		{"AV1 不进 HLS-TS", "mkv", "av1", "eac3", false},
		{"VP9 不进 HLS-TS", "mkv", "vp9", "eac3", false},
		{"AAC 不必转", "mkv", "h264", "aac", false},
		{"MP3 不必转", "mkv", "h264", "mp3", false},
		{"Opus 不必转", "mkv", "h264", "opus", false},
		{"MPEG-2 画面救不了", "mkv", "mpeg2video", "eac3", false},
		{"无视频轨", "mkv", "", "eac3", false},
	}
	for _, c := range cases {
		src := audioTranscodeTestSource(c.container, c.video, c.audio, 1)
		_, ok := audioTranscodeEligible(src)
		if ok != c.want {
			t.Errorf("%s: eligible=%v, want %v", c.name, ok, c.want)
		}
	}
	// 无音频轨 → 不符合。
	src := audioTranscodeTestSource("mkv", "h264", "eac3", 1)
	src["MediaStreams"] = []any{
		map[string]any{"Index": 0, "Type": "Video", "Codec": "h264"},
	}
	if _, ok := audioTranscodeEligible(src); ok {
		t.Errorf("no audio: eligible=true, want false")
	}
	// 多音频轨：默认轨是 EAC3（Index 2）才符合；默认轨是 AAC 时
	// 即使第二轨是 EAC3 也不转（播的是默认轨）。
	src = audioTranscodeTestSource("mkv", "h264", "aac", 1)
	src["MediaStreams"] = []any{
		map[string]any{"Index": 0, "Type": "Video", "Codec": "h264"},
		map[string]any{"Index": 1, "Type": "Audio", "Codec": "aac"},
		map[string]any{"Index": 2, "Type": "Audio", "Codec": "eac3"},
	}
	src["DefaultAudioStreamIndex"] = 1
	if _, ok := audioTranscodeEligible(src); ok {
		t.Errorf("default audio AAC: eligible=true, want false")
	}
	src["DefaultAudioStreamIndex"] = 2
	idx, ok := audioTranscodeEligible(src)
	if !ok {
		t.Errorf("default audio EAC3: eligible=false, want true")
	}
	if idx != 2 {
		t.Errorf("default audio EAC3: stream index=%d, want 2 (absolute Index of the EAC3 stream)", idx)
	}
}

func TestAudioTranscodePlaylistURL(t *testing.T) {
	got, ok := audioTranscodePlaylistURL(
		"/emby/Videos/guid123/stream.mkv?static=true&MediaSourceId=guid123&api_key=k&uid=1&exp=2&sign=s",
		"guid123", 1)
	if !ok {
		t.Fatalf("playlist URL build failed")
	}
	if !strings.HasPrefix(got, "/emby/Videos/guid123/audio-transcode.m3u8?") {
		t.Errorf("playlist path wrong: %s", got)
	}
	for _, want := range []string{
		"MediaSourceId=guid123%3Aaudio_transcode",
		"audio_index=1",
		"api_key=k",
		"sign=s",
		"static=true",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("playlist URL missing %q: %s", want, got)
		}
	}
	// 加速改写后的绝对地址：前缀与域名原样保留，只换最后一段。
	got, ok = audioTranscodePlaylistURL(
		"https://cdn.example.com/emby/Videos/guid123/stream.mkv?static=true&MediaSourceId=guid123&api_key=k",
		"guid123", 1)
	if !ok || !strings.HasPrefix(got, "https://cdn.example.com/emby/Videos/guid123/audio-transcode.m3u8?") {
		t.Errorf("absolute playlist URL wrong: %q ok=%v", got, ok)
	}
	if _, ok := audioTranscodePlaylistURL("::bad-url", "guid123", 0); ok {
		t.Errorf("bad URL: ok=true, want false")
	}
}

func TestBuildAudioTranscodeSource(t *testing.T) {
	base := audioTranscodeTestSource("mkv", "h264", "eac3", 1)
	playlist := "/emby/Videos/guid123/audio-transcode.m3u8?static=true&MediaSourceId=guid123%3Aaudio_transcode&audio_index=1&api_key=k"
	got := buildAudioTranscodeSource(base, "guid123", playlist, 1)
	if got["Id"] != "guid123:audio_transcode" {
		t.Errorf("Id=%v", got["Id"])
	}
	if got["Container"] != "mp4" {
		t.Errorf("Container=%v, want mp4 (probe-facing)", got["Container"])
	}
	if got["DirectStreamUrl"] != playlist || got["TranscodingUrl"] != playlist {
		t.Errorf("URLs not playlist: %v / %v", got["DirectStreamUrl"], got["TranscodingUrl"])
	}
	if got["SupportsTranscoding"] != true || got["SupportsDirectPlay"] != true {
		t.Errorf("flags wrong: %+v", got)
	}
	if _, ok := got["Path"]; ok {
		t.Errorf("Path leaked into transcode source")
	}
	streams, _ := got["MediaStreams"].([]any)
	if len(streams) != 3 {
		t.Fatalf("streams=%d, want 3", len(streams))
	}
	audio, _ := streams[1].(map[string]any)
	if audio["Codec"] != "aac" || audio["Channels"] != 2 || audio["BitRate"] != 192000 {
		t.Errorf("audio not rewritten to AAC stereo 192k: %+v", audio)
	}
	sub, _ := streams[2].(map[string]any)
	if sub["Codec"] != "subrip" || sub["DeliveryUrl"] == "" {
		t.Errorf("subtitle stream changed: %+v", sub)
	}
	if got["AudioCodec"] != "aac" {
		t.Errorf("AudioCodec=%v, want aac", got["AudioCodec"])
	}
	// 原主源不许被改写（深拷贝）。
	origAudio, _ := base["MediaStreams"].([]any)[1].(map[string]any)
	if origAudio["Codec"] != "eac3" {
		t.Errorf("base source mutated: audio codec=%v", origAudio["Codec"])
	}
	if base["Container"] != "mkv" {
		t.Errorf("base source mutated: container=%v", base["Container"])
	}
}

func TestRewriteAudioTranscodePlaylist(t *testing.T) {
	raw := []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n" +
		"#EXTINF:6.0,\nseg-00000.ts\n#EXTINF:6.0,\nseg-00001.ts\n")
	got := rewriteAudioTranscodePlaylist(raw,
		"https://cdn.example.com/emby/Videos/guid123/audio-transcode",
		"static=true&api_key=k&audio_index=0")
	text := string(got)
	for _, want := range []string{
		"#EXTM3U",
		"https://cdn.example.com/emby/Videos/guid123/audio-transcode/seg-00000.ts?static=true&api_key=k&audio_index=0",
		"https://cdn.example.com/emby/Videos/guid123/audio-transcode/seg-00001.ts?static=true&api_key=k&audio_index=0",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("playlist missing %q:\n%s", want, text)
		}
	}
	// 末行被 ffmpeg 写到一半（无换行）时丢弃该行，不把半截行发出去。
	// 注意 "seg-0000" 是 "seg-00000.ts" 的前缀，子串匹配会误报；
	// 只有半截行原样成行出现才算漏出。
	torn := []byte("#EXTM3U\n#EXTINF:6.0,\nseg-00000.ts\n#EXTINF:6.0,\nseg-0000")
	got = rewriteAudioTranscodePlaylist(torn, "https://x/audio-transcode", "api_key=k")
	for _, line := range strings.Split(strings.TrimRight(string(got), "\n"), "\n") {
		if line == "seg-0000" {
			t.Errorf("torn last line leaked:\n%s", string(got))
		}
	}
	if !strings.Contains(string(got), "seg-00000.ts?api_key=k") {
		t.Errorf("complete segment lost:\n%s", string(got))
	}
}

func TestAudioTranscodeUseFMP4(t *testing.T) {
	cases := []struct {
		codec string
		want  bool
	}{
		{"hevc", true},
		{"h265", true},
		{"hev1", true},
		{"hvc1", true},
		{"H.265", true},
		{"h264", false},
		{"avc1", false},
		{"av1", false},
		{"vp9", false},
		{"mpeg2video", false},
		{"", false},
	}
	for _, c := range cases {
		if got := audioTranscodeUseFMP4(c.codec); got != c.want {
			t.Errorf("useFMP4(%q)=%v, want %v", c.codec, got, c.want)
		}
	}
}

func TestRewriteAudioTranscodePlaylistFMP4(t *testing.T) {
	raw := []byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n" +
		"#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.0,\nseg-00000.m4s\n#EXTINF:6.0,\nseg-00001.m4s\n")
	got := rewriteAudioTranscodePlaylist(raw,
		"https://cdn.example.com/emby/Videos/guid123/audio-transcode",
		"static=true&api_key=k&audio_index=0")
	text := string(got)
	for _, want := range []string{
		"#EXTM3U",
		"#EXT-X-MAP:URI=\"https://cdn.example.com/emby/Videos/guid123/audio-transcode/init.mp4?static=true&api_key=k&audio_index=0\"",
		"https://cdn.example.com/emby/Videos/guid123/audio-transcode/seg-00000.m4s?static=true&api_key=k&audio_index=0",
		"https://cdn.example.com/emby/Videos/guid123/audio-transcode/seg-00001.m4s?static=true&api_key=k&audio_index=0",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("fMP4 playlist missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "URI=\"init.mp4\"") {
		t.Errorf("relative EXT-X-MAP leaked:\n%s", text)
	}
}

func TestAudioTranscodeFingerprint(t *testing.T) {
	a := audioTranscodeFingerprint("guid123", 0, "drive:abc")
	b := audioTranscodeFingerprint("guid123", 0, "drive:abc")
	if a != b {
		t.Errorf("fingerprint unstable: %q vs %q", a, b)
	}
	if audioTranscodeFingerprint("guid123", 1, "drive:abc") == a {
		t.Errorf("different audio stream index: same fingerprint")
	}
	if audioTranscodeFingerprint("guid123", 0, "drive:xyz") == a {
		t.Errorf("different source: same fingerprint")
	}
	if audioTranscodeFingerprint("guid999", 0, "drive:abc") == a {
		t.Errorf("different guid: same fingerprint")
	}
}

func TestAudioTranscodeFFmpegHeaders(t *testing.T) {
	if got := audioTranscodeFFmpegHeaders(nil); got != "" {
		t.Errorf("nil headers: %q", got)
	}
	got := audioTranscodeFFmpegHeaders(map[string]string{
		"Authorization": "Basic dXNlcjpwYXNz",
		"User-Agent":    "aetrix-mount",
	})
	if !strings.Contains(got, "Authorization: Basic dXNlcjpwYXNz\r\n") {
		t.Errorf("auth header missing: %q", got)
	}
	if !strings.Contains(got, "User-Agent: aetrix-mount\r\n") {
		t.Errorf("UA header missing: %q", got)
	}
}

func TestAudioTranscodeEvictIfNeeded(t *testing.T) {
	root := t.TempDir()
	t.Setenv("EMBY_CACHE_DIR", root)
	// 三个已完成缓存，各 2GiB（稀疏文件计大小不占磁盘）。
	mk := func(name string, size int64, age time.Duration) {
		dir := filepath.Join(root, "transcode", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(filepath.Join(dir, "seg-00000.ts"))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		_ = os.WriteFile(filepath.Join(dir, "playlist.m3u8"), []byte("#EXTM3U\n#EXT-X-ENDLIST\n"), 0o644)
		_ = os.WriteFile(filepath.Join(dir, ".fingerprint"), []byte(name), 0o644)
		mt := time.Now().Add(-age)
		_ = os.Chtimes(dir, mt, mt)
	}
	mk("old", 2<<30, 3*time.Hour)
	mk("mid", 2<<30, 2*time.Hour)
	mk("new", 2<<30, 1*time.Hour)
	// 总量 6GiB > 5GiB：淘汰最旧（old），保留 mid/new（4GiB）。
	audioTranscodeEvictIfNeeded(filepath.Join(root, "transcode", "current"))
	if _, err := os.Stat(filepath.Join(root, "transcode", "old")); !os.IsNotExist(err) {
		t.Errorf("oldest dir not evicted")
	}
	for _, keep := range []string{"mid", "new"} {
		if _, err := os.Stat(filepath.Join(root, "transcode", keep)); err != nil {
			t.Errorf("dir %s wrongly evicted: %v", keep, err)
		}
	}
	// 总量已回 4GiB：再跑一次不再删。
	audioTranscodeEvictIfNeeded(filepath.Join(root, "transcode", "current"))
	if _, err := os.Stat(filepath.Join(root, "transcode", "mid")); err != nil {
		t.Errorf("second evict removed mid: %v", err)
	}
}

// ---- 转码 HLS 流量计量 -------------------------------------------------------

// audioTranscodeTrafficServer 建一个不连库的 Server 并开流量计量：
// 起播事件关掉（不落库、不进队列），测试结束前把待刷账清掉，
// 避免迟到的 30 秒 flusher 走到 nil pool。
func audioTranscodeTrafficServer(t *testing.T) *Server {
	t.Helper()
	s := newTestServer(t)
	s.s7.trafficOn = true
	s.s7.playEventsOn = false
	t.Cleanup(func() {
		s.s7.trafficMu.Lock()
		s.s7.trafficPending = map[trafficKey]*trafficCell{}
		s.s7.trafficLinePending = map[lineTrafficKey]*trafficCell{}
		s.s7.trafficMu.Unlock()
	})
	return s
}

// audioTranscodeTrafficLocal 读某用户当日待刷账的 local 桶字节数。
// 日键必须与生产 trafficNoteBytes 同口径（上海日期）：容器 TZ=UTC 时
// 本地 time.Now().Format 会在北京时间 00:00–08:00 读到前一日键，
// 与生产写入的上海日键错开一日，local 恒为 0（#239 CI 00:00 轮实证）。
func audioTranscodeTrafficLocal(t *testing.T, s *Server, userID int64) int64 {
	t.Helper()
	day := time.Now().In(period.Location()).Format("2006-01-02")
	s.s7.trafficMu.Lock()
	defer s.s7.trafficMu.Unlock()
	cell := s.s7.trafficPending[trafficKey{UserID: userID, Day: day}]
	if cell == nil {
		return 0
	}
	return cell.Local
}

// audioTranscodeStageSegment 在转码缓存里落一个分片文件，返回其路径。
func audioTranscodeStageSegment(t *testing.T, guid string, audioOrdinal int, seg string, content []byte) {
	t.Helper()
	it := &readapi.Item{GUID: guid, DriveFileID: strPtr("drive-traffic")}
	fp := audioTranscodeFingerprint(guid, audioOrdinal, audioTranscodeSourceID(it))
	dir := audioTranscodeJobDir(fp)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, seg), content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAudioTranscodeSegmentTraffic(t *testing.T) {
	t.Setenv("EMBY_CACHE_DIR", t.TempDir())
	s := audioTranscodeTrafficServer(t)
	user := &readapi.User{ID: 7}
	it := &readapi.Item{GUID: "guid-traffic-seg", DriveFileID: strPtr("drive-traffic")}
	content := bytes.Repeat([]byte("x"), 1000)
	audioTranscodeStageSegment(t, it.GUID, 0, "seg-00000.ts", content)

	// 整段取回：记满 1000 字节。
	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/guid-traffic-seg/audio-transcode/seg-00000.ts", nil)
	rec := httptest.NewRecorder()
	s.serveAudioTranscodeSegment(rec, req, user, it, 0, "seg-00000.ts")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d, want 200", rec.Code)
	}
	if rec.Body.Len() != len(content) {
		t.Fatalf("body=%d bytes, want %d", rec.Body.Len(), len(content))
	}
	if got := audioTranscodeTrafficLocal(t, s, 7); got != int64(len(content)) {
		t.Errorf("full segment: local=%d, want %d", got, len(content))
	}

	// Range 只取 100 字节：只计这 100 字节，不计文件大小。
	req = httptest.NewRequest(http.MethodGet, "/emby/Videos/guid-traffic-seg/audio-transcode/seg-00000.ts", nil)
	req.Header.Set("Range", "bytes=100-199")
	rec = httptest.NewRecorder()
	s.serveAudioTranscodeSegment(rec, req, user, it, 0, "seg-00000.ts")
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("range code=%d, want 206", rec.Code)
	}
	if rec.Body.Len() != 100 {
		t.Fatalf("range body=%d bytes, want 100", rec.Body.Len())
	}
	if got := audioTranscodeTrafficLocal(t, s, 7); got != int64(len(content))+100 {
		t.Errorf("after range: local=%d, want %d", got, len(content)+100)
	}

	// 不存在的分片 404：不记账。
	req = httptest.NewRequest(http.MethodGet, "/emby/Videos/guid-traffic-seg/audio-transcode/seg-99999.ts", nil)
	rec = httptest.NewRecorder()
	s.serveAudioTranscodeSegment(rec, req, user, it, 0, "seg-99999.ts")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing code=%d, want 404", rec.Code)
	}
	if got := audioTranscodeTrafficLocal(t, s, 7); got != int64(len(content))+100 {
		t.Errorf("after 404: local=%d, want %d (unchanged)", got, len(content)+100)
	}
}

func TestAudioTranscodePlaylistFMP4(t *testing.T) {
	t.Setenv("EMBY_CACHE_DIR", t.TempDir())
	s := audioTranscodeTrafficServer(t)
	user := &readapi.User{ID: 7}
	it := &readapi.Item{GUID: "guid-traffic-fmp4", DriveFileID: strPtr("drive-traffic")}
	// 摆一个完整 fMP4 缓存：指纹 + 带 MAP 与 ENDLIST 的播放列表 +
	// 一个 .m4s 分片与 init.mp4，ensureAudioTranscodeJob 直接复用、
	// 不起 ffmpeg。
	fp := audioTranscodeFingerprint(it.GUID, 0, audioTranscodeSourceID(it))
	dir := audioTranscodeJobDir(fp)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.0,\nseg-00000.m4s\n#EXT-X-ENDLIST\n"
	if err := os.WriteFile(audioTranscodePlaylistPath(dir), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(audioTranscodeFingerprintPath(dir), []byte(fp), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "seg-00000.m4s"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "init.mp4"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/guid-traffic-fmp4/audio-transcode.m3u8?audio_index=0", nil)
	rec := httptest.NewRecorder()
	s.serveAudioTranscodePlaylist(rec, req, user, it, 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// 首分片等待认 .m4s（否则 60 秒后 503）；MAP 与分片行都改写
	// 为带鉴权查询串的绝对地址，相对 MAP 不许漏出。
	for _, want := range []string{
		"seg-00000.m4s?audio_index=0",
		"init.mp4?audio_index=0",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("fMP4 playlist missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "URI=\"init.mp4\"") {
		t.Errorf("relative EXT-X-MAP leaked:\n%s", body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/vnd.apple.mpegurl" {
		t.Errorf("Content-Type=%q, want application/vnd.apple.mpegurl", ct)
	}
}

func TestAudioTranscodeSegmentFMP4(t *testing.T) {
	t.Setenv("EMBY_CACHE_DIR", t.TempDir())
	s := audioTranscodeTrafficServer(t)
	user := &readapi.User{ID: 7}
	it := &readapi.Item{GUID: "guid-traffic-fmp4-seg", DriveFileID: strPtr("drive-traffic")}
	content := bytes.Repeat([]byte("x"), 1000)
	audioTranscodeStageSegment(t, it.GUID, 0, "seg-00000.m4s", content)
	audioTranscodeStageSegment(t, it.GUID, 0, "init.mp4", bytes.Repeat([]byte("y"), 100))

	// .m4s 分片：200 + video/iso.segment。
	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/guid-traffic-fmp4-seg/audio-transcode/seg-00000.m4s", nil)
	rec := httptest.NewRecorder()
	s.serveAudioTranscodeSegment(rec, req, user, it, 0, "seg-00000.m4s")
	if rec.Code != http.StatusOK {
		t.Fatalf("m4s code=%d, want 200", rec.Code)
	}
	if rec.Body.Len() != len(content) {
		t.Fatalf("m4s body=%d bytes, want %d", rec.Body.Len(), len(content))
	}
	if ct := rec.Header().Get("Content-Type"); ct != "video/iso.segment" {
		t.Errorf("m4s Content-Type=%q, want video/iso.segment", ct)
	}

	// init.mp4：200 + video/mp4。
	req = httptest.NewRequest(http.MethodGet, "/emby/Videos/guid-traffic-fmp4-seg/audio-transcode/init.mp4", nil)
	rec = httptest.NewRecorder()
	s.serveAudioTranscodeSegment(rec, req, user, it, 0, "init.mp4")
	if rec.Code != http.StatusOK {
		t.Fatalf("init.mp4 code=%d, want 200", rec.Code)
	}
	if rec.Body.Len() != 100 {
		t.Fatalf("init.mp4 body=%d bytes, want 100", rec.Body.Len())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "video/mp4" {
		t.Errorf("init.mp4 Content-Type=%q, want video/mp4", ct)
	}
}

func TestAudioTranscodePlaylistTraffic(t *testing.T) {
	t.Setenv("EMBY_CACHE_DIR", t.TempDir())
	s := audioTranscodeTrafficServer(t)
	user := &readapi.User{ID: 7}
	it := &readapi.Item{GUID: "guid-traffic-pl", DriveFileID: strPtr("drive-traffic")}
	// 摆一个完整缓存：指纹 + 带 ENDLIST 的播放列表 + 一个分片，
	// ensureAudioTranscodeJob 直接复用、不起 ffmpeg。
	fp := audioTranscodeFingerprint(it.GUID, 0, audioTranscodeSourceID(it))
	dir := audioTranscodeJobDir(fp)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg-00000.ts\n#EXT-X-ENDLIST\n"
	if err := os.WriteFile(audioTranscodePlaylistPath(dir), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(audioTranscodeFingerprintPath(dir), []byte(fp), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "seg-00000.ts"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/guid-traffic-pl/audio-transcode.m3u8?audio_index=0", nil)
	rec := httptest.NewRecorder()
	s.serveAudioTranscodePlaylist(rec, req, user, it, 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	// 计的是改写后实际写出的播放列表字节数。
	if got := audioTranscodeTrafficLocal(t, s, 7); got != int64(rec.Body.Len()) {
		t.Errorf("playlist: local=%d, want body len %d", got, rec.Body.Len())
	}
	if got := audioTranscodeTrafficLocal(t, s, 7); got <= 0 {
		t.Errorf("playlist bytes not counted, local=%d", got)
	}
}

// ---- 播放列表就绪判定与首分片竞态（2026-12-30 捕风追影 4K 案） ----------------

// audioTranscodeRaceFixture 摆一个「ffmpeg 正在跑、首分片文件已建出但
// playlist.m3u8 尚未写」的现场：内存里注册运行中任务（ensureAudioTranscodeJob
// 直接复用、不会真起 ffmpeg），磁盘上只有 seg-00000.m4s 与 init.mp4。
// 返回的任务目录与清理逻辑由调用方兜底。
func audioTranscodeRaceFixture(t *testing.T, guid, driveID string) (*Server, *readapi.User, *readapi.Item, string) {
	t.Helper()
	t.Setenv("EMBY_CACHE_DIR", t.TempDir())
	s := audioTranscodeTrafficServer(t)
	user := &readapi.User{ID: 7}
	it := &readapi.Item{GUID: guid, DriveFileID: strPtr(driveID)}
	fp := audioTranscodeFingerprint(guid, 0, audioTranscodeSourceID(it))
	dir := audioTranscodeJobDir(fp)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	job := &audioTranscodeJob{fingerprint: fp, dir: dir, startedAt: time.Now()}
	audioTranscodeJobsMu.Lock()
	audioTranscodeJobs[fp] = job
	audioTranscodeJobsMu.Unlock()
	t.Cleanup(func() {
		audioTranscodeJobsMu.Lock()
		delete(audioTranscodeJobs, fp)
		audioTranscodeJobsMu.Unlock()
	})
	if err := os.WriteFile(filepath.Join(dir, "seg-00000.m4s"), []byte("partial-segment"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "init.mp4"), []byte("init"), 0o644); err != nil {
		t.Fatal(err)
	}
	return s, user, it, dir
}

func TestAudioTranscodePlaylistReady(t *testing.T) {
	dir := t.TempDir()
	if audioTranscodePlaylistReady(dir) {
		t.Errorf("missing playlist: ready=true, want false")
	}
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(audioTranscodePlaylistPath(dir), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"空文件", "", false},
		{"只有头没有分片行", "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-MAP:URI=\"init.mp4\"\n", false},
		{"TS 分片就绪", "#EXTM3U\n#EXTINF:6.0,\nseg-00000.ts\n", true},
		{"fMP4 分片就绪", "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.0,\nseg-00000.m4s\n", true},
		{"非 m3u8 垃圾内容", "garbage\nseg-00000.m4s\n", false},
	}
	for _, c := range cases {
		write(c.body)
		if got := audioTranscodePlaylistReady(dir); got != c.want {
			t.Errorf("%s: ready=%v, want %v", c.name, got, c.want)
		}
	}
}

// TestAudioTranscodePlaylistWaitsForPlaylistNotSegment 回归 2026-12-30
// 《捕风追影》4K（HEVC 10bit 25Mbps 远端 MKV + DTS）：首分片文件先于
// 播放列表出现时，处理函数必须等到 playlist.m3u8 落地再回 200，不能
// 抢在空盘上回 502「转码播放列表暂不可用」（iOS Safari 拿到 502 直接挂掉）。
func TestAudioTranscodePlaylistWaitsForPlaylistNotSegment(t *testing.T) {
	prevWait := audioTranscodeFirstSegmentWait
	audioTranscodeFirstSegmentWait = 5 * time.Second
	t.Cleanup(func() { audioTranscodeFirstSegmentWait = prevWait })

	s, user, it, dir := audioTranscodeRaceFixture(t, "guid-race-fmp4", "drive-race")
	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/guid-race-fmp4/audio-transcode.m3u8?audio_index=0", nil)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		s.serveAudioTranscodePlaylist(rec, req, user, it, 0)
		close(done)
	}()
	// 案发瞬间：seg-00000.m4s 已在、playlist.m3u8 未写，处理函数必须继续等，
	// 不能立刻回 502。
	select {
	case <-done:
		t.Fatalf("returned before playlist existed: code=%d body=%s", rec.Code, rec.Body.String())
	case <-time.After(700 * time.Millisecond):
	}
	// ffmpeg 首分片收尾、播放列表原子改名落地。
	raw := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.0,\nseg-00000.m4s\n"
	if err := os.WriteFile(audioTranscodePlaylistPath(dir), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not return after playlist appeared")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"seg-00000.m4s?audio_index=0",
		"init.mp4?audio_index=0",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("playlist missing %q:\n%s", want, body)
		}
	}
}

// TestAudioTranscodePlaylistPreparingReturns503：首分片一直没出（慢源），
// 到等待上限回 503 + Retry-After（让播放器/前端按既有口径重试），而不是 502。
func TestAudioTranscodePlaylistPreparingReturns503(t *testing.T) {
	prevWait := audioTranscodeFirstSegmentWait
	audioTranscodeFirstSegmentWait = 150 * time.Millisecond
	t.Cleanup(func() { audioTranscodeFirstSegmentWait = prevWait })

	s, user, it, _ := audioTranscodeRaceFixture(t, "guid-race-wait", "drive-race-wait")
	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/guid-race-wait/audio-transcode.m3u8?audio_index=0", nil)
	rec := httptest.NewRecorder()
	s.serveAudioTranscodePlaylist(rec, req, user, it, 0)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code=%d, want 503, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got != "3" {
		t.Errorf("Retry-After=%q, want 3", got)
	}
}

// TestAudioTranscodeFirstSegmentWaitDefault 锁定首分片等待上限为 60 秒
// （查漏补缺 P1-3）：4K 25Mbps 远端 MKV + DTS 首分片 20 秒内未必出得来，
// 超时 503 而 iOS Safari 原生 <video> 路径不会重试，过早 503 即起播失败。
func TestAudioTranscodeFirstSegmentWaitDefault(t *testing.T) {
	if audioTranscodeFirstSegmentWait != 60*time.Second {
		t.Fatalf("audioTranscodeFirstSegmentWait=%v, want 60s", audioTranscodeFirstSegmentWait)
	}
}

// TestAudioTranscodePlaylistFailedJobPartialReturns502：ffmpeg 写出首分片
// （playlist.m3u8 已落地）后中途异常退出，盘上留下无 #EXT-X-ENDLIST 的
// 半截播放列表；持有任务指针的请求此时看任务已失败，必须回 502「转码
// 失败：…」，不能把不会再生长的半截列表当 200 发出去。
func TestAudioTranscodePlaylistFailedJobPartialReturns502(t *testing.T) {
	s, user, it, dir := audioTranscodeRaceFixture(t, "guid-race-failed", "drive-race-failed")
	fp := audioTranscodeFingerprint(it.GUID, 0, audioTranscodeSourceID(it))
	raw := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.0,\nseg-00000.m4s\n"
	if err := os.WriteFile(audioTranscodePlaylistPath(dir), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	// 模拟窗口：处理函数已从 map 拿到 job 指针，随后 ffmpeg 中途失败。
	audioTranscodeJobsMu.Lock()
	job := audioTranscodeJobs[fp]
	job.done = true
	job.err = errors.New("ffmpeg: exit status 1")
	audioTranscodeJobsMu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/guid-race-failed/audio-transcode.m3u8?audio_index=0", nil)
	rec := httptest.NewRecorder()
	s.serveAudioTranscodePlaylist(rec, req, user, it, 0)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("code=%d, want 502, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "转码失败") {
		t.Errorf("body missing 转码失败: %s", rec.Body.String())
	}
}

// TestAudioTranscodePlaylistFailedJobWithEndlistStill200：任务失败但盘上
// 播放列表已带 #EXT-X-ENDLIST（完整收尾产物）时不受上一条拦截，照常 200。
func TestAudioTranscodePlaylistFailedJobWithEndlistStill200(t *testing.T) {
	s, user, it, dir := audioTranscodeRaceFixture(t, "guid-race-endlist", "drive-race-endlist")
	fp := audioTranscodeFingerprint(it.GUID, 0, audioTranscodeSourceID(it))
	raw := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.0,\nseg-00000.m4s\n#EXT-X-ENDLIST\n"
	if err := os.WriteFile(audioTranscodePlaylistPath(dir), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	audioTranscodeJobsMu.Lock()
	job := audioTranscodeJobs[fp]
	job.done = true
	job.err = errors.New("ffmpeg: exit status 1")
	audioTranscodeJobsMu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/guid-race-endlist/audio-transcode.m3u8?audio_index=0", nil)
	rec := httptest.NewRecorder()
	s.serveAudioTranscodePlaylist(rec, req, user, it, 0)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d, want 200, body=%s", rec.Code, rec.Body.String())
	}
}
