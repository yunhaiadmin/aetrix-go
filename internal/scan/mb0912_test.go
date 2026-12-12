package scan

// MB-09 / MB-12 回归（深挖报告 go-port-missed-behaviors-20261202）：
//   - MB-09：Python models 的 before_insert/before_update 钩子对
//     MediaStream 全部字符串列按列宽截断（sanitize_stream_strings），
//     Go 侧只有 probe 写路径复刻了；scan InsertStreams 与
//     subtitlescan 插入未截断，超长 ffprobe 派生串会撞列宽报错、
//     拖垮整批。本文件钉住 scan 末道闸：写前经全仓唯一截断口径
//     （probe.SanitizeStreamText）截到列宽，并补 created_at
//     （Python ORM 默认 now，probe 写路径已显式写）。
//   - MB-12：emby_nfo_caches upsert 漏回写 updated_at（Python
//     onupdate=datetime.now），且写错误被 `_, _ =` 吞掉。本文件
//     钉住 putNfoCache 的 SQL 形态与错误上抛（调用方记日志）。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type mbRecQuerier struct {
	execs []struct {
		sql  string
		args []any
	}
	execErr error
}

func (q *mbRecQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return nil, errors.New("unused")
}
func (q *mbRecQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return nil
}
func (q *mbRecQuerier) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	q.execs = append(q.execs, struct {
		sql  string
		args []any
	}{sql, args})
	if q.execErr != nil {
		return pgconn.CommandTag{}, q.execErr
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func mbStrPtr(s string) *string { return &s }

func TestMB09InsertStreamsTruncatesToColumnWidths(t *testing.T) {
	long := func(n int) string { return strings.Repeat("x", n) }
	row := StreamRow{
		StreamIndex:   0,
		StreamType:    long(15),             // 列宽 10
		Codec:         mbStrPtr(long(40)),   // 30
		Language:      mbStrPtr(long(30)),   // 20
		DisplayTitle:  mbStrPtr(long(600)),  // 500
		Title:         mbStrPtr(long(600)),  // 500
		ExternalPath:  mbStrPtr(long(1200)), // 1024
		FrameRate:     mbStrPtr(long(30)),   // 20
		VideoRange:    mbStrPtr(long(30)),   // 20
		Profile:       mbStrPtr(long(40)),   // 30
		Level:         mbStrPtr(long(40)),   // 30
		PixelFormat:   mbStrPtr(long(40)),   // 30
		AspectRatio:   mbStrPtr(long(30)),   // 20
		ChannelLayout: mbStrPtr(long(40)),   // 30
		SampleFormat:  mbStrPtr(long(30)),   // 20
	}
	q := &mbRecQuerier{}
	s := &Store{}
	if err := s.InsertStreams(context.Background(), q, 7, []StreamRow{row}); err != nil {
		t.Fatalf("InsertStreams: %v", err)
	}
	if len(q.execs) != 1 {
		t.Fatalf("execs = %d, want 1", len(q.execs))
	}
	e := q.execs[0]
	if !strings.Contains(e.sql, "created_at") {
		t.Fatalf("INSERT 缺 created_at（Python ORM 默认 now）: %s", e.sql)
	}
	// 列序：item_id, stream_index, stream_type, codec, language,
	// display_title, title, is_default, is_forced, is_external,
	// external_path, channels, bit_rate, frame_rate, video_range,
	// profile, level, pixel_format, aspect_ratio, bit_depth,
	// sample_rate, channel_layout, sample_format, codec_tag,
	// color_primaries, color_space, color_transfer, dv_* 八列,
	// hdr10plus, created_at（2026-12-12 杜比参数全链加列）
	wantRunes := map[int]int{
		2: 10, 3: 30, 4: 20, 5: 500, 6: 500, 10: 1024,
		13: 20, 14: 20, 15: 30, 16: 30, 17: 30, 18: 20,
		21: 30, 22: 20,
	}
	for idx, want := range wantRunes {
		var got string
		switch v := e.args[idx].(type) {
		case string:
			got = v
		case *string:
			got = *v
		default:
			t.Fatalf("args[%d] 类型 %T，非字符串", idx, e.args[idx])
		}
		if n := len([]rune(got)); n != want {
			t.Fatalf("args[%d] 截断后 %d runes, want %d（列宽）", idx, n, want)
		}
	}
	if _, ok := e.args[36].(time.Time); !ok {
		t.Fatalf("args[36]（created_at）应为 time.Time，实得 %T", e.args[36])
	}
}

func TestMB12NfoCacheUpsertBumpsUpdatedAtAndReturnsError(t *testing.T) {
	q := &mbRecQuerier{}
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	payload := "{}"
	if err := putNfoCache(context.Background(), q, "k", "fp", &payload, now); err != nil {
		t.Fatalf("putNfoCache: %v", err)
	}
	if len(q.execs) != 1 {
		t.Fatalf("execs = %d, want 1", len(q.execs))
	}
	sql := q.execs[0].sql
	if !strings.Contains(sql, "updated_at") ||
		!strings.Contains(sql, "updated_at=EXCLUDED.updated_at") {
		t.Fatalf("upsert 未回写 updated_at（MB-12）: %s", sql)
	}
	if got := q.execs[0].args[3]; got != now {
		t.Fatalf("updated_at 参数 = %v, want %v", got, now)
	}
	// 写错误必须上抛（调用方记日志），不许再吞。
	q2 := &mbRecQuerier{execErr: errors.New("boom")}
	if err := putNfoCache(context.Background(), q2, "k", "fp", &payload, now); err == nil {
		t.Fatalf("putNfoCache 应上抛写错误")
	}
}
