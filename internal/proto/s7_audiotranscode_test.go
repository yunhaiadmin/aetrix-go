package proto

// 网页播放器音频转码兜底（2026-12-08）的纯函数回归：资格判定、
// 播放列表地址派生、转码源拼装、播放列表改写、指纹、缓存淘汰。
// 不碰 DB、不启 ffmpeg、不走 HTTP，CI build-test 可直接跑。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
		{"HEVC 画面也可（只转音频）", "mkv", "hevc", "eac3", true},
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
	ord, ok := audioTranscodeEligible(src)
	if !ok {
		t.Errorf("default audio EAC3: eligible=false, want true")
	}
	if ord != 1 {
		t.Errorf("default audio EAC3: ordinal=%d, want 1 (second audio stream)", ord)
	}
}

func TestAudioTranscodePlaylistURL(t *testing.T) {
	got, ok := audioTranscodePlaylistURL(
		"/emby/Videos/guid123/stream.mkv?static=true&MediaSourceId=guid123&api_key=k&uid=1&exp=2&sign=s",
		"guid123", 0)
	if !ok {
		t.Fatalf("playlist URL build failed")
	}
	if !strings.HasPrefix(got, "/emby/Videos/guid123/audio-transcode.m3u8?") {
		t.Errorf("playlist path wrong: %s", got)
	}
	for _, want := range []string{
		"MediaSourceId=guid123%3Aaudio_transcode",
		"audio_index=0",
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
	playlist := "/emby/Videos/guid123/audio-transcode.m3u8?static=true&MediaSourceId=guid123%3Aaudio_transcode&audio_index=0&api_key=k"
	got := buildAudioTranscodeSource(base, "guid123", playlist, 0)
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

func TestAudioTranscodeFingerprint(t *testing.T) {
	a := audioTranscodeFingerprint("guid123", 0, "drive:abc")
	b := audioTranscodeFingerprint("guid123", 0, "drive:abc")
	if a != b {
		t.Errorf("fingerprint unstable: %q vs %q", a, b)
	}
	if audioTranscodeFingerprint("guid123", 1, "drive:abc") == a {
		t.Errorf("different audio ordinal: same fingerprint")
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
