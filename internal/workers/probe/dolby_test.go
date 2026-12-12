package probe

// 杜比参数全链回归（2026-12-12）：ffprobe side_data DOVI 配置
// 记录解析、杜比判定以配置记录为准、色彩三件套与 codec_tag
// 填入 StreamInfo。样本按 ffprobe JSON 真实形态构造
// （side_data_list[].side_data_type="DOVI configuration record"，
// dv_* 字段为数字）。

import (
	"context"
	"testing"
)

func doviSideData(profile, level, rpu, el, bl, compat float64) []any {
	return []any{
		map[string]any{
			"side_data_type":                "DOVI configuration record",
			"dv_version_major":              float64(1),
			"dv_version_minor":              float64(0),
			"dv_profile":                    profile,
			"dv_level":                      level,
			"rpu_present_flag":              rpu,
			"el_present_flag":               el,
			"bl_present_flag":               bl,
			"dv_bl_signal_compatibility_id": compat,
		},
	}
}

func videoStream(extra map[string]any) map[string]any {
	s := map[string]any{
		"codec_type":       "video",
		"codec_name":       "hevc",
		"codec_tag_string": "hvc1",
		"color_primaries":  "bt2020",
		"color_space":      "bt2020nc",
		"color_transfer":   "smpte2084",
	}
	for k, v := range extra {
		s[k] = v
	}
	return s
}

func TestDolbyProbeSamples(t *testing.T) {
	cases := []struct {
		name        string
		stream      map[string]any
		wantRange   string
		wantProfile int // -1 = 无杜比
		wantLevel   int
		wantCompat  int
		wantEl      int
		wantHdr10P  bool
	}{
		{
			// MKV P8.1 无 DOVI tag：改前误判 HDR10。
			name: "P8.1",
			stream: videoStream(map[string]any{
				"side_data_list": doviSideData(8, 6, 1, 0, 1, 1),
			}),
			wantRange: "DolbyVision", wantProfile: 8, wantLevel: 6, wantCompat: 1, wantEl: 0,
		},
		{
			name: "P7",
			stream: videoStream(map[string]any{
				"side_data_list": doviSideData(7, 6, 1, 1, 1, 6),
			}),
			wantRange: "DolbyVision", wantProfile: 7, wantLevel: 6, wantCompat: 6, wantEl: 1,
		},
		{
			name: "P5",
			stream: videoStream(map[string]any{
				"codec_tag_string": "dvh1",
				"side_data_list":   doviSideData(5, 6, 1, 0, 1, 0),
			}),
			wantRange: "DolbyVision", wantProfile: 5, wantLevel: 6, wantCompat: 0, wantEl: 0,
		},
		{
			name:        "HDR10",
			stream:      videoStream(nil),
			wantRange:   "HDR10",
			wantProfile: -1,
		},
		{
			name: "HDR10Plus",
			stream: videoStream(map[string]any{
				"side_data_list": []any{
					map[string]any{"side_data_type": "HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"},
				},
			}),
			wantRange: "HDR10", wantProfile: -1, wantHdr10P: true,
		},
		{
			name: "SDR",
			stream: videoStream(map[string]any{
				"codec_tag_string": "[0][0][0][0]",
				"color_primaries":  "bt709",
				"color_space":      "bt709",
				"color_transfer":   "bt709",
			}),
			wantRange: "SDR", wantProfile: -1,
		},
		{
			name: "HLG",
			stream: videoStream(map[string]any{
				"color_transfer": "arib-std-b67",
			}),
			wantRange: "HLG", wantProfile: -1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := detectVideoRange(c.stream, map[string]any{}); got != c.wantRange {
				t.Fatalf("detectVideoRange = %q, want %q", got, c.wantRange)
			}
			var entry StreamInfo
			fillVideoMeta(&entry, c.stream)
			if c.wantProfile < 0 {
				if entry.DvProfile != nil {
					t.Fatalf("DvProfile = %v, want nil", *entry.DvProfile)
				}
			} else {
				if entry.DvProfile == nil || *entry.DvProfile != c.wantProfile {
					t.Fatalf("DvProfile = %v, want %d", entry.DvProfile, c.wantProfile)
				}
				if entry.DvLevel == nil || *entry.DvLevel != c.wantLevel {
					t.Fatalf("DvLevel = %v, want %d", entry.DvLevel, c.wantLevel)
				}
				if entry.DvBlCompatID == nil || *entry.DvBlCompatID != c.wantCompat {
					t.Fatalf("DvBlCompatID = %v, want %d", entry.DvBlCompatID, c.wantCompat)
				}
				if entry.DvElPresent == nil || *entry.DvElPresent != c.wantEl {
					t.Fatalf("DvElPresent = %v, want %d", entry.DvElPresent, c.wantEl)
				}
				if entry.DvVersionMajor == nil || *entry.DvVersionMajor != 1 {
					t.Fatalf("DvVersionMajor = %v, want 1", entry.DvVersionMajor)
				}
			}
			gotHdr10P := entry.Hdr10Plus != nil && *entry.Hdr10Plus
			if gotHdr10P != c.wantHdr10P {
				t.Fatalf("Hdr10Plus = %v, want %v", gotHdr10P, c.wantHdr10P)
			}
			// 色彩三件套恒填（unknown/占位除外，样本均为真值）。
			if entry.ColorPrimaries == nil || entry.ColorSpace == nil || entry.ColorTransfer == nil {
				t.Fatalf("color fields missing: %+v", entry)
			}
		})
	}
	// codec_tag 占位不落、真值落。
	var sdr StreamInfo
	fillVideoMeta(&sdr, videoStream(map[string]any{"codec_tag_string": "[0][0][0][0]"}))
	if sdr.CodecTag != nil {
		t.Fatalf("CodecTag placeholder = %q, want nil", *sdr.CodecTag)
	}
	var p5 StreamInfo
	fillVideoMeta(&p5, videoStream(map[string]any{"codec_tag_string": "dvh1"}))
	if p5.CodecTag == nil || *p5.CodecTag != "dvh1" {
		t.Fatalf("CodecTag = %v, want dvh1", p5.CodecTag)
	}
	// tags 兜底仍在（无配置记录、tags 带 DOVI 字样）。
	if got := detectVideoRange(videoStream(nil), map[string]any{"DOVI": "Dolby Vision"}); got != "DolbyVision" {
		t.Fatalf("tags fallback = %q, want DolbyVision", got)
	}
}

// TestDolbyStreamColumnsRoundTrip 真 PG：建列 ensure 幂等、
// replaceStreamsTx 写杜比列、ListInternalStreams 读回一致。
// 无本地真库 Skip（口径同 l080）。
func TestDolbyStreamColumnsRoundTrip(t *testing.T) {
	pool := l080pgPool(t)
	defer pool.Close()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_media_streams;
		CREATE TABLE emby_media_streams (
			id bigserial PRIMARY KEY,
			item_id bigint NOT NULL,
			stream_index integer,
			stream_type text,
			codec text,
			language text,
			display_title text,
			title text,
			channels integer,
			bit_rate bigint,
			frame_rate text,
			video_range text,
			profile text,
			level text,
			pixel_format text,
			aspect_ratio text,
			bit_depth integer,
			sample_rate integer,
			channel_layout text,
			sample_format text,
			is_default boolean,
			is_forced boolean,
			is_external boolean,
			external_path text,
			created_at timestamptz
		)`); err != nil {
		t.Fatalf("建流表失败: %v", err)
	}
	// ensure 两遍幂等。
	for i := 0; i < 2; i++ {
		if err := EnsureStreamMetaColumns(ctx, pool); err != nil {
			t.Fatalf("EnsureStreamMetaColumns 第 %d 遍: %v", i+1, err)
		}
	}
	store := NewPgStore(pool, Config{}, nil)
	profile, level, compat, el := 8, 6, 1, 0
	vr, ct := "DolbyVision", "dvh1"
	cp, cs, ctf := "bt2020", "bt2020nc", "smpte2084"
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	err = replaceStreamsTx(ctx, tx, 42, []StreamInfo{{
		StreamIndex: 0, StreamType: "Video",
		VideoRange: &vr, CodecTag: &ct,
		ColorPrimaries: &cp, ColorSpace: &cs, ColorTransfer: &ctf,
		DvProfile: &profile, DvLevel: &level,
		DvBlCompatID: &compat, DvElPresent: &el,
	}})
	if err != nil {
		tx.Rollback(ctx)
		t.Fatalf("replaceStreamsTx: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	rows, err := store.ListInternalStreams(ctx, 42)
	if err != nil {
		t.Fatalf("ListInternalStreams: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	r := rows[0]
	if r.DvProfile == nil || *r.DvProfile != 8 || r.DvLevel == nil || *r.DvLevel != 6 ||
		r.DvBlCompatID == nil || *r.DvBlCompatID != 1 ||
		r.CodecTag == nil || *r.CodecTag != "dvh1" ||
		r.ColorPrimaries == nil || *r.ColorPrimaries != "bt2020" ||
		r.ColorTransfer == nil || *r.ColorTransfer != "smpte2084" {
		t.Fatalf("round trip mismatch: %+v", r)
	}
}
