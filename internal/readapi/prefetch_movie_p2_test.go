package readapi

import (
	"context"
	"testing"
)

// TestPrefetchFullMovieSiblingsAlternatesDB：电影页批量预取必须覆盖
// versionSiblings（同目录同基名、tmdb 不同）与 alternateVersions
// （merged_into 链、tmdb 为空）两来源的副本流，否则列表页逐电影
// 单查 siblings/alternates + 逐副本单查流（N+1），且副本流未预取。
func TestPrefetchFullMovieSiblingsAlternatesDB(t *testing.T) {
	s, pool := fillVersionsDB(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `
		INSERT INTO emby_libraries (id, guid, name, is_enabled, merge_same)
		VALUES (10, 'lib-10', '电影', true, true);
		INSERT INTO emby_items (id, guid, library_id, item_type, name, file_path, container,
			duration_ticks, bitrate, width, height, video_codec, tmdb_id, merged_into_id, deleted_at)
		VALUES
		 (8001, 'g-movie-main', 10, 'movie', '同名电影',
		  '/mnt/movies/同名电影/同名电影 - 1080p.mkv', 'mkv',
		  72000000000, 8000000, 1920, 1080, 'h264', NULL, NULL, NULL),
		 (8002, 'g-movie-sibling', 10, 'movie', '同名电影',
		  '/mnt/movies/同名电影/同名电影 - 4K.mkv', 'mkv',
		  72000000000, 20000000, 3840, 2160, 'hevc', '888002', NULL, NULL),
		 (8003, 'g-movie-alternate', 10, 'movie', '同名电影',
		  '/mnt/other/同名电影-alt.mkv', 'mkv',
		  72000000000, 12000000, 3840, 2160, 'hevc', NULL, 8001, NULL);
		INSERT INTO emby_media_streams (id, item_id, stream_index, stream_type, codec,
			is_default, video_range, color_primaries, color_space, color_transfer)
		VALUES
		 (21, 8001, 0, 'Video', 'h264', true, 'SDR', 'bt709', 'bt709', 'bt709'),
		 (22, 8002, 0, 'Video', 'hevc', true, 'HDR10', 'bt2020', 'bt2020nc', 'smpte2084'),
		 (23, 8003, 0, 'Video', 'hevc', true, 'HDR10', 'bt2020', 'bt2020nc', 'smpte2084');
	`)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	items, err := s.store.queryItems(ctx,
		`SELECT `+itemCols+` FROM emby_items WHERE id = $1`, int64(8001))
	if err != nil || len(items) != 1 {
		t.Fatalf("query main: items=%d err=%v", len(items), err)
	}
	dc := s.newDtoCtx(ctx, nil)
	if err := dc.prefetchFull(items); err != nil {
		t.Fatalf("prefetchFull: %v", err)
	}
	if _, ok := dc.streams[8002]; !ok {
		t.Fatal("siblings 副本 8002 的流未纳入批量预取")
	}
	if _, ok := dc.streams[8003]; !ok {
		t.Fatal("alternate 副本 8003 的流未纳入批量预取")
	}
	if len(dc.movieSiblings[8001]) == 0 {
		t.Fatal("movieSiblings 未预取")
	}
	if len(dc.movieAlternates[8001]) == 0 {
		t.Fatal("movieAlternates 未预取")
	}
	dto := M{}
	dc.fillFullDTO(dto, items[0], "https://aetrix.love", "", "")
	sources := mediaSourceList(t, dto)
	if len(sources) != 3 {
		t.Fatalf("MediaSources 条数 = %d, want 3（主源+sibling+alternate）", len(sources))
	}
	if sources[0]["Id"] != "g-movie-main" {
		t.Fatalf("主源应在前，got %v", sources[0]["Id"])
	}
}
