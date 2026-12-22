package readapi

// 详情/列表 MediaSources 多版本回归（2026-12-22）：
//   - 修复前 fillFullDTO 把 MediaSources 写死为 1 条主源、MediaSourceCount=1，
//     其他版本只进非标准字段 Versions；Emby 原生客户端（Forward/Rex/Infuse）
//     在剧集详情页与 Fields=MediaSources 列表里永远只看到 1 个版本
//     （生产实证：《凡人修仙传》S01E188 主集 6087 SDR 与合并副本 6088 HDR10）。
//   - 修复后主源恒在 MediaSources[0]，同组其他有效副本按版本组序追加，
//     MediaSourceCount == len(MediaSources)，HDR10 副本带正确的 Emby/Jellyfin
//     色彩字段（VideoRange/VideoRangeType/ColorTransfer 等）。
// 纯单测不需要数据库（把 dtoCtx 的预取缓存与 Once 定格后直接调 fillFullDTO）；
// 真库用例走 MB_TEST_DATABASE_URL（CI 的 go-ci 起 PG16），覆盖电影多版本与
// prefetchFull 对副本流的批量预取（防 N+1 回归）。

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

func versionTestStrings(s string) *string { return &s }
func versionTestInt(v int64) *int64       { return &v }

// versionTestStream 构造一条视频流（videoRange 为空则不发 VideoRange 等字段）。
func versionTestStream(id, itemID, idx int64, streamType, codec string, videoRange, colorTransfer, colorPrimaries, colorSpace *string) *Stream {
	return &Stream{
		ID: id, ItemID: itemID, StreamIndex: idx,
		StreamType: streamType, Codec: strPtr(codec),
		VideoRange: videoRange, ColorTransfer: colorTransfer,
		ColorPrimaries: colorPrimaries, ColorSpace: colorSpace,
	}
}

// episodeVersionFixture 对齐生产 6087/6088：
// 6087 主集 SDR（lib 10）与 6088 HDR10 合并副本（lib 11）。
type episodeVersionFixture struct {
	primary *Item
	copy    *Item
	dc      *dtoCtx
}

func newEpisodeVersionFixture(t *testing.T, allowed idSet) *episodeVersionFixture {
	t.Helper()
	s := testServer(t)
	primary := &Item{
		ID: 6087, GUID: "7b6d23b80d214ed5a318b52730cd5fc7",
		LibraryID: versionTestInt(10), ItemType: "episode", Name: versionTestStrings("第188集"),
		FilePath: versionTestStrings("/mnt/media/凡人修仙传/Season 1/凡人修仙传 - S01E188.mkv"),
		SeriesID: versionTestInt(500), SeasonNumber: versionTestInt(1), EpisodeNumber: versionTestInt(188),
		Container: versionTestStrings("mkv"), DurationTicks: versionTestInt(3600 * 10000000),
		Bitrate: versionTestInt(6000000), Width: versionTestInt(3840), Height: versionTestInt(2160),
		Size: versionTestInt(2900000000), VideoCodec: versionTestStrings("hevc"),
		ChaptersJSON: versionTestStrings(`[{"name":"正片","start_ticks":0}]`),
	}
	copy := &Item{
		ID: 6088, GUID: "76d817f29ce5ac4c1c393ae4ccc908cd",
		LibraryID: versionTestInt(11), ItemType: "episode", Name: versionTestStrings("第188集"),
		FilePath: versionTestStrings("/mnt/media/凡人修仙传/Season 1/凡人修仙传 - S01E188 - HDR10.mkv"),
		SeriesID: versionTestInt(500), SeasonNumber: versionTestInt(1), EpisodeNumber: versionTestInt(188),
		MergedIntoID: versionTestInt(6087), Container: versionTestStrings("mkv"),
		DurationTicks: versionTestInt(3600 * 10000000), Bitrate: versionTestInt(12000000),
		Width: versionTestInt(3840), Height: versionTestInt(2160),
		Size: versionTestInt(1600000000), VideoCodec: versionTestStrings("hevc"),
	}
	sdrVR, sdrCT := "SDR", "bt709"
	sdrPrim, sdrSpace := "bt709", "bt709"
	hdrVR, hdrCT := "HDR10", "smpte2084"
	hdrPrim, hdrSpace := "bt2020", "bt2020nc"
	dc := &dtoCtx{s: s, ctx: context.Background(), user: &User{ID: 7, Username: "vip", IsActive: true}}
	// 无播放授权签名与片段开关、库范围不出网：把 Once 定格。
	dc.signOnce.Do(func() { dc.signVal = false })
	dc.segOnce.Do(func() { dc.segVal = false })
	dc.allowedOnce.Do(func() { dc.allowedIDs = allowed })
	dc.streams = map[int64][]*Stream{
		6087: {
			versionTestStream(1, 6087, 0, "Video", "hevc", &sdrVR, &sdrCT, &sdrPrim, &sdrSpace),
			versionTestStream(2, 6087, 1, "Audio", "aac", nil, nil, nil, nil),
		},
		6088: {
			versionTestStream(3, 6088, 0, "Video", "hevc", &hdrVR, &hdrCT, &hdrPrim, &hdrSpace),
			versionTestStream(4, 6088, 1, "Audio", "eac3", nil, nil, nil, nil),
			versionTestStream(5, 6088, 2, "Subtitle", "subrip", nil, nil, nil, nil),
		},
	}
	dc.segments = map[int64][]*Segment{6087: nil, 6088: nil}
	dc.versionGroups = map[int64][]*Item{6087: {primary, copy}}
	return &episodeVersionFixture{primary: primary, copy: copy, dc: dc}
}

// mediaSourceList 取 MediaSources 的强类型视图。
func mediaSourceList(t *testing.T, dto M) []M {
	t.Helper()
	raw, ok := dto["MediaSources"].([]any)
	if !ok {
		t.Fatalf("MediaSources 类型 = %T, want []any", dto["MediaSources"])
	}
	out := make([]M, len(raw))
	for i, e := range raw {
		m, ok := e.(M)
		if !ok {
			t.Fatalf("MediaSources[%d] 类型 = %T", i, e)
		}
		out[i] = m
	}
	return out
}

// videoStream 取源里第一条视频流。
func videoStream(t *testing.T, src M) M {
	t.Helper()
	streams, _ := src["MediaStreams"].([]any)
	for _, raw := range streams {
		st, _ := raw.(M)
		if ty, _ := st["Type"].(string); strings.EqualFold(ty, "video") {
			return st
		}
	}
	t.Fatalf("源 %v 无视频流", src["Id"])
	return nil
}

func subtitleStream(t *testing.T, src M) M {
	t.Helper()
	streams, _ := src["MediaStreams"].([]any)
	for _, raw := range streams {
		st, _ := raw.(M)
		if ty, _ := st["Type"].(string); strings.EqualFold(ty, "subtitle") {
			return st
		}
	}
	t.Fatalf("源 %v 无字幕流", src["Id"])
	return nil
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json: %v", err)
	}
	return string(raw)
}

// TestFillFullDTOEpisodeMultiVersionHDR10：剧集主集 + HDR10 合并副本返回
// 2 条 MediaSources、MediaSourceCount==2，主源恒在 [0]，副本字段正确。
func TestFillFullDTOEpisodeMultiVersionHDR10(t *testing.T) {
	f := newEpisodeVersionFixture(t, nil)
	dto := M{}
	const base = "https://aetrix.love"
	f.dc.fillFullDTO(dto, f.primary, base, "KEY123", "api_key=KEY123")

	sources := mediaSourceList(t, dto)
	if len(sources) != 2 {
		t.Fatalf("MediaSources 条数 = %d, want 2", len(sources))
	}
	if got, _ := dto["MediaSourceCount"].(int); got != 2 {
		t.Fatalf("MediaSourceCount = %v, want 2", dto["MediaSourceCount"])
	}
	// [0] 必须还是主条目 6087，Id/Name 不变。
	if sources[0]["Id"] != f.primary.GUID {
		t.Fatalf("MediaSources[0].Id = %v, want %s", sources[0]["Id"], f.primary.GUID)
	}
	if sources[0]["Name"] != "第188集" {
		t.Fatalf("主源 Name = %v, want 第188集（主源 Name 不变）", sources[0]["Name"])
	}
	// [1] 是 HDR10 副本 6088：Id 用副本 GUID，Name 带版本标签。
	if sources[1]["Id"] != f.copy.GUID {
		t.Fatalf("MediaSources[1].Id = %v, want %s", sources[1]["Id"], f.copy.GUID)
	}
	name1, _ := sources[1]["Name"].(string)
	if !strings.HasPrefix(name1, "第188集 · ") || !strings.Contains(name1, "HDR10") {
		t.Fatalf("副本 Name = %q, want 第188集 · …HDR10", name1)
	}

	// HDR10 副本视频流的 Emby/Jellyfin 色彩字段。
	v1 := videoStream(t, sources[1])
	for key, want := range map[string]any{
		"VideoRange":           "HDR10",
		"VideoRangeType":       "HDR10",
		"ColorTransfer":        "smpte2084",
		"ColorPrimaries":       "bt2020",
		"ColorSpace":           "bt2020nc",
		"ExtendedVideoType":    "Hdr10",
		"ExtendedVideoSubType": "Hdr10",
		"Width":                int64(3840),
		"Height":               int64(2160),
	} {
		if got := v1[key]; got != want {
			t.Errorf("副本视频流 %s = %v, want %v", key, got, want)
		}
	}
	// 主源保持 SDR。
	v0 := videoStream(t, sources[0])
	if v0["VideoRange"] != "SDR" || v0["VideoRangeType"] != "SDR" {
		t.Errorf("主源视频流 VideoRange/VideoRangeType = %v/%v, want SDR/SDR", v0["VideoRange"], v0["VideoRangeType"])
	}

	// 直链各自带自己的 GUID 与 MediaSourceId。
	wantPrimary := base + "/emby/Videos/" + f.primary.GUID + "/stream.mkv?static=true&MediaSourceId=" + f.primary.GUID + "&api_key=KEY123"
	if sources[0]["DirectPlayUrl"] != wantPrimary || sources[0]["DirectStreamUrl"] != wantPrimary {
		t.Errorf("主源直链 = %v / %v, want %s", sources[0]["DirectPlayUrl"], sources[0]["DirectStreamUrl"], wantPrimary)
	}
	wantCopy := base + "/emby/Videos/" + f.copy.GUID + "/stream.mkv?static=true&MediaSourceId=" + f.copy.GUID + "&api_key=KEY123"
	if sources[1]["DirectPlayUrl"] != wantCopy || sources[1]["DirectStreamUrl"] != wantCopy {
		t.Errorf("副本直链 = %v / %v, want %s", sources[1]["DirectPlayUrl"], sources[1]["DirectStreamUrl"], wantCopy)
	}

	// 副本字幕 DeliveryUrl 指向副本自己的 GUID（不是主源 GUID）。
	sub1 := subtitleStream(t, sources[1])
	du1, _ := sub1["DeliveryUrl"].(string)
	wantSub := base + "/emby/Videos/" + f.copy.GUID + "/" + f.copy.GUID + "/Subtitles/2/Stream.vtt?api_key=KEY123"
	if du1 != wantSub {
		t.Errorf("副本字幕 DeliveryUrl = %q, want %q", du1, wantSub)
	}

	// Chapters 复用 MediaSources[0]，且主源章节来自 6087。
	chapters, _ := dto["Chapters"].([]any)
	if len(chapters) != 1 {
		t.Fatalf("Chapters 条数 = %d, want 1", len(chapters))
	}
	if got := jsonOf(t, chapters); got != jsonOf(t, sources[0]["Chapters"]) {
		t.Errorf("Chapters 未复用 MediaSources[0]: %s vs %s", got, jsonOf(t, sources[0]["Chapters"]))
	}
	if !strings.Contains(jsonOf(t, chapters), "正片") {
		t.Errorf("Chapters 缺主源章节: %s", jsonOf(t, chapters))
	}

	// Versions 契约原样保留（2 条，副本 IsPrimary=false）。
	vers, _ := dto["Versions"].([]any)
	if len(vers) != 2 {
		t.Fatalf("Versions 条数 = %d, want 2", len(vers))
	}
	seenPrimaryFlag := false
	for _, raw := range vers {
		e, _ := raw.(M)
		if e["Id"] == f.copy.GUID {
			if e["IsPrimary"] != false {
				t.Errorf("副本 Versions[].IsPrimary = %v, want false", e["IsPrimary"])
			}
		}
		if e["Id"] == f.primary.GUID && e["IsPrimary"] == true {
			seenPrimaryFlag = true
		}
	}
	if !seenPrimaryFlag {
		t.Errorf("Versions 缺主源 IsPrimary=true 条目: %s", jsonOf(t, vers))
	}
}

// TestFillFullDTOFiltersUnauthorizedLibraryVersion：无权限库的副本既不入
// MediaSources 也不入 Versions（不泄露 GUID/文件信息）。
func TestFillFullDTOFiltersUnauthorizedLibraryVersion(t *testing.T) {
	f := newEpisodeVersionFixture(t, idSet{10: true})
	dto := M{}
	f.dc.fillFullDTO(dto, f.primary, "https://aetrix.love", "", "")

	sources := mediaSourceList(t, dto)
	if len(sources) != 1 {
		t.Fatalf("MediaSources 条数 = %d, want 1（lib 11 副本应被过滤）", len(sources))
	}
	if got, _ := dto["MediaSourceCount"].(int); got != 1 {
		t.Fatalf("MediaSourceCount = %v, want 1", dto["MediaSourceCount"])
	}
	if sources[0]["Id"] != f.primary.GUID {
		t.Fatalf("MediaSources[0].Id = %v, want primary", sources[0]["Id"])
	}
	if body := jsonOf(t, dto); strings.Contains(body, f.copy.GUID) {
		t.Errorf("响应泄露了无权限库副本 GUID: %s", body)
	}
	if vers, _ := dto["Versions"].([]any); len(vers) != 0 {
		t.Errorf("Versions 条数 = %d, want 0（副本不可见）", len(vers))
	}

	// 有权限时正常出现 2 条。
	f2 := newEpisodeVersionFixture(t, idSet{10: true, 11: true})
	dto2 := M{}
	f2.dc.fillFullDTO(dto2, f2.primary, "https://aetrix.love", "", "")
	if n := len(mediaSourceList(t, dto2)); n != 2 {
		t.Fatalf("有权限时 MediaSources 条数 = %d, want 2", n)
	}

	// 副本 LibraryID 为 NULL 且开启库范围限制时同样不可见。
	f3 := newEpisodeVersionFixture(t, idSet{10: true})
	f3.copy.LibraryID = nil
	f3.dc.versionGroups[6087] = []*Item{f3.primary, f3.copy}
	dto3 := M{}
	f3.dc.fillFullDTO(dto3, f3.primary, "https://aetrix.love", "", "")
	if n := len(mediaSourceList(t, dto3)); n != 1 {
		t.Fatalf("副本无 library_id 时 MediaSources 条数 = %d, want 1", n)
	}
}

// TestFillFullDTOSkipsEmptyFilePathVersion：空/纯空白 FilePath 的副本跳过，
// 不生成 MediaSource。
func TestFillFullDTOSkipsEmptyFilePathVersion(t *testing.T) {
	for _, path := range []*string{nil, versionTestStrings(""), versionTestStrings("   \t")} {
		f := newEpisodeVersionFixture(t, nil)
		f.copy.FilePath = path
		f.dc.versionGroups[6087] = []*Item{f.primary, f.copy}
		dto := M{}
		f.dc.fillFullDTO(dto, f.primary, "https://aetrix.love", "", "")
		sources := mediaSourceList(t, dto)
		if len(sources) != 1 {
			t.Fatalf("FilePath=%v 时 MediaSources 条数 = %d, want 1", path, len(sources))
		}
		if got, _ := dto["MediaSourceCount"].(int); got != 1 {
			t.Fatalf("FilePath=%v 时 MediaSourceCount = %v, want 1", path, dto["MediaSourceCount"])
		}
		if body := jsonOf(t, sources); strings.Contains(body, f.copy.GUID) {
			t.Errorf("FilePath=%v 时空路径副本仍进了 MediaSources: %s", path, body)
		}
	}
}

// TestFillFullDTOSingleVersionUnchanged：单版本保持 1 条 MediaSources、
// MediaSourceCount==1、Versions 为空数组。
func TestFillFullDTOSingleVersionUnchanged(t *testing.T) {
	f := newEpisodeVersionFixture(t, nil)
	f.dc.versionGroups[6087] = []*Item{f.primary}
	dto := M{}
	f.dc.fillFullDTO(dto, f.primary, "https://aetrix.love", "", "")
	sources := mediaSourceList(t, dto)
	if len(sources) != 1 {
		t.Fatalf("MediaSources 条数 = %d, want 1", len(sources))
	}
	if got, _ := dto["MediaSourceCount"].(int); got != 1 {
		t.Fatalf("MediaSourceCount = %v, want 1", dto["MediaSourceCount"])
	}
	if sources[0]["Id"] != f.primary.GUID {
		t.Fatalf("MediaSources[0].Id = %v, want primary", sources[0]["Id"])
	}
	vers, ok := dto["Versions"].([]any)
	if !ok || len(vers) != 0 {
		t.Fatalf("Versions = %v, want 空数组", dto["Versions"])
	}
	if chs, _ := dto["Chapters"].([]any); len(chs) != 1 {
		t.Fatalf("Chapters 条数 = %d, want 1", len(chs))
	}
}

// ---- 真库用例（MB_TEST_DATABASE_URL，CI 的 go-ci 起 PG16） ----

const fillVersionsTestDDL = `
DROP TABLE IF EXISTS emby_items, emby_media_streams, emby_media_segments,
	emby_libraries, system_configs CASCADE;
CREATE TABLE system_configs (key text PRIMARY KEY, value text);
CREATE TABLE emby_libraries (
	id bigint PRIMARY KEY, guid text, name text, collection_type text,
	is_enabled boolean, is_virtual boolean DEFAULT false, platform text,
	kind text DEFAULT 'normal', cover_path text, cover_template text,
	cover_title text, cover_subtitle text, item_count bigint,
	sort_order bigint DEFAULT 0, merge_same boolean, enable_merge boolean DEFAULT false,
	created_at timestamptz);
CREATE TABLE emby_media_streams (
	id bigint PRIMARY KEY, item_id bigint, stream_index bigint, stream_type text,
	codec text, language text, display_title text, title text,
	is_default boolean DEFAULT false, is_forced boolean DEFAULT false,
	is_external boolean DEFAULT false, external_path text,
	channels bigint, bit_rate bigint, frame_rate text, video_range text,
	profile text, level text, pixel_format text, aspect_ratio text,
	bit_depth bigint, sample_rate bigint, channel_layout text, sample_format text,
	codec_tag text, color_primaries text, color_space text, color_transfer text,
	dv_version_major bigint, dv_version_minor bigint, dv_profile bigint,
	dv_level bigint, dv_rpu_present bigint, dv_el_present bigint,
	dv_bl_present bigint, dv_bl_compat_id bigint, hdr10plus boolean);
CREATE TABLE emby_media_segments (
	id bigserial PRIMARY KEY, item_id bigint, segment_type text,
	start_ticks bigint, end_ticks bigint, source text, is_suppressed boolean);
` + latestTestItemsDDL + `;`

func fillVersionsDB(t *testing.T) (*Server, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, fillVersionsTestDDL); err != nil {
		t.Fatalf("setup ddl: %v", err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return New(pool, cfg), pool
}

// TestPrefetchFullMultiVersionStreamsDB：prefetchFull 把版本组副本的流一并
// 批量预取（dc.streams 含副本条目 → fillFullDTO 不再逐副本单查 = 无 N+1），
// 剧集详情据此返回 2 条正确 MediaSources（HDR10 字段来自流表真行）。
func TestPrefetchFullMultiVersionStreamsDB(t *testing.T) {
	s, pool := fillVersionsDB(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, guid, library_id, item_type, name, file_path, container,
			duration_ticks, bitrate, width, height, video_codec, series_id, season_number,
			episode_number, merged_into_id, deleted_at)
		VALUES
		 (6087, '7b6d23b80d214ed5a318b52730cd5fc7', 10, 'episode', '第188集',
		  '/mnt/media/凡人修仙传/Season 1/凡人修仙传 - S01E188.mkv', 'mkv',
		  36000000000, 6000000, 3840, 2160, 'hevc', 500, 1, 188, NULL, NULL),
		 (6088, '76d817f29ce5ac4c1c393ae4ccc908cd', 10, 'episode', '第188集',
		  '/mnt/media/凡人修仙传/Season 1/凡人修仙传 - S01E188 - HDR10.mkv', 'mkv',
		  36000000000, 12000000, 3840, 2160, 'hevc', 500, 1, 188, 6087, NULL);
		INSERT INTO emby_media_streams (id, item_id, stream_index, stream_type, codec,
			is_default, video_range, color_primaries, color_space, color_transfer)
		VALUES
		 (1, 6087, 0, 'Video', 'hevc', true, 'SDR', 'bt709', 'bt709', 'bt709'),
		 (2, 6087, 1, 'Audio', 'aac', true, NULL, NULL, NULL, NULL),
		 (3, 6088, 0, 'Video', 'hevc', true, 'HDR10', 'bt2020', 'bt2020nc', 'smpte2084'),
		 (4, 6088, 1, 'Audio', 'eac3', true, NULL, NULL, NULL, NULL);
	`)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	items, err := s.store.queryItems(ctx, `SELECT `+itemCols+` FROM emby_items WHERE id = ANY($1) ORDER BY id`, []int64{6087, 6088})
	if err != nil {
		t.Fatalf("query items: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	dc := s.newDtoCtx(ctx, nil)
	if err := dc.prefetchFull(items[:1]); err != nil {
		t.Fatalf("prefetchFull: %v", err)
	}
	if len(dc.streams[6088]) == 0 {
		t.Fatalf("prefetchFull 未把副本 6088 的流纳入批量预取（dc.streams[6088] 空）")
	}
	if len(dc.streams[6087]) == 0 {
		t.Fatalf("prefetchFull 主集 6087 流为空")
	}
	dto := M{}
	dc.fillFullDTO(dto, items[0], "https://aetrix.love", "", "")
	sources := mediaSourceList(t, dto)
	if len(sources) != 2 {
		t.Fatalf("MediaSources 条数 = %d, want 2", len(sources))
	}
	if sources[0]["Id"] != items[0].GUID || sources[1]["Id"] != "76d817f29ce5ac4c1c393ae4ccc908cd" {
		t.Fatalf("源顺序 = %v, %v；want 主源在前", sources[0]["Id"], sources[1]["Id"])
	}
	v1 := videoStream(t, sources[1])
	if v1["VideoRange"] != "HDR10" || v1["VideoRangeType"] != "HDR10" || v1["ColorTransfer"] != "smpte2084" {
		t.Fatalf("副本 6088 HDR 字段 = %v/%v/%v", v1["VideoRange"], v1["VideoRangeType"], v1["ColorTransfer"])
	}
	if n, _ := dto["MediaSourceCount"].(int); n != 2 {
		t.Fatalf("MediaSourceCount = %v, want 2", dto["MediaSourceCount"])
	}
}

// TestFillFullDTOMovieMultiVersionDB：电影多版本同样生效（versionGroupItems /
// versionSiblings / alternateVersions 真库路径），主源在前、副本 HDR10 字段正确。
func TestFillFullDTOMovieMultiVersionDB(t *testing.T) {
	s, pool := fillVersionsDB(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `
		INSERT INTO emby_libraries (id, guid, name, is_enabled, merge_same)
		VALUES (10, 'lib-10', '电影', true, true);
		INSERT INTO emby_items (id, guid, library_id, item_type, name, file_path, container,
			duration_ticks, bitrate, width, height, video_codec, tmdb_id, merged_into_id, deleted_at)
		VALUES
		 (7001, 'g-movie-sdr', 10, 'movie', '测试电影',
		  '/mnt/movies/测试电影 (2020)/测试电影 - 1080p.mkv', 'mkv',
		  72000000000, 8000000, 1920, 1080, 'h264', '999001', NULL, NULL),
		 (7002, 'g-movie-hdr', 10, 'movie', '测试电影',
		  '/mnt/movies/测试电影 (2020)/测试电影 - 4K HDR.mkv', 'mkv',
		  72000000000, 20000000, 3840, 2160, 'hevc', '999001', 7001, NULL);
		INSERT INTO emby_media_streams (id, item_id, stream_index, stream_type, codec,
			is_default, video_range, color_primaries, color_space, color_transfer)
		VALUES
		 (11, 7001, 0, 'Video', 'h264', true, 'SDR', 'bt709', 'bt709', 'bt709'),
		 (12, 7001, 1, 'Audio', 'aac', true, NULL, NULL, NULL, NULL),
		 (13, 7002, 0, 'Video', 'hevc', true, 'HDR10', 'bt2020', 'bt2020nc', 'smpte2084'),
		 (14, 7002, 1, 'Audio', 'eac3', true, NULL, NULL, NULL, NULL);
	`)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	items, err := s.store.queryItems(ctx, `SELECT `+itemCols+` FROM emby_items WHERE id = ANY($1) ORDER BY id`, []int64{7001, 7002})
	if err != nil {
		t.Fatalf("query items: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	dc := s.newDtoCtx(ctx, nil)
	if err := dc.prefetchFull(items[:1]); err != nil {
		t.Fatalf("prefetchFull: %v", err)
	}
	dto := M{}
	dc.fillFullDTO(dto, items[0], "https://aetrix.love", "", "")
	sources := mediaSourceList(t, dto)
	if len(sources) != 2 {
		t.Fatalf("MediaSources 条数 = %d, want 2", len(sources))
	}
	if sources[0]["Id"] != "g-movie-sdr" || sources[1]["Id"] != "g-movie-hdr" {
		t.Fatalf("源顺序 = %v, %v；want g-movie-sdr, g-movie-hdr", sources[0]["Id"], sources[1]["Id"])
	}
	if n, _ := dto["MediaSourceCount"].(int); n != 2 {
		t.Fatalf("MediaSourceCount = %v, want 2", dto["MediaSourceCount"])
	}
	v1 := videoStream(t, sources[1])
	if v1["VideoRange"] != "HDR10" || v1["VideoRangeType"] != "HDR10" || v1["ColorTransfer"] != "smpte2084" {
		t.Fatalf("电影副本 HDR 字段 = %v/%v/%v", v1["VideoRange"], v1["VideoRangeType"], v1["ColorTransfer"])
	}
	if sources[0]["DirectPlayUrl"] == sources[1]["DirectPlayUrl"] {
		t.Fatalf("两个版本直链相同：%v", sources[0]["DirectPlayUrl"])
	}
}
