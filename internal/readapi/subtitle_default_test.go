package readapi

// 默认字幕选轨优先序回归（2026-12-12）：外挂轨 index 大于内嵌时，
// 旧逻辑取第一条文本轨＝内嵌错轨，挂了外挂也白挂。
// 优先序：IsExternal&&IsDefault → IsExternal → IsDefault → 第一条文本轨。

import "testing"

func subStream(idx int64, codec string, external, def bool) *Stream {
	c := codec
	return &Stream{
		StreamIndex: idx,
		StreamType:  "subtitle",
		Codec:       &c,
		IsExternal:  external,
		IsDefault:   def,
	}
}

func TestDefaultSubtitleIndexPriority(t *testing.T) {
	cases := []struct {
		name    string
		streams []*Stream
		want    *int64
	}{
		{
			name: "external beats embedded first track",
			streams: []*Stream{
				subStream(2, "mov_text", false, false),
				subStream(3, "mov_text", false, false),
				subStream(9, "subrip", true, false),
			},
			want: int64p(9),
		},
		{
			name: "external default beats plain external",
			streams: []*Stream{
				subStream(2, "mov_text", false, true),
				subStream(8, "subrip", true, false),
				subStream(9, "subrip", true, true),
			},
			want: int64p(9),
		},
		{
			name: "is_default beats first track without external",
			streams: []*Stream{
				subStream(2, "mov_text", false, false),
				subStream(3, "mov_text", false, true),
			},
			want: int64p(3),
		},
		{
			name: "no marks falls back to first text track",
			streams: []*Stream{
				subStream(2, "mov_text", false, false),
				subStream(3, "mov_text", false, false),
			},
			want: int64p(2),
		},
		{
			name: "image subtitle never selected",
			streams: []*Stream{
				subStream(2, "hdmv_pgs_subtitle", true, true),
				subStream(3, "mov_text", false, false),
			},
			want: int64p(3),
		},
		{
			name:    "no subtitle returns nil",
			streams: []*Stream{{StreamIndex: 0, StreamType: "video"}},
			want:    nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := defaultSubtitleIndex(tc.streams)
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("want nil, got %d", *got)
			case tc.want != nil && got == nil:
				t.Fatalf("want %d, got nil", *tc.want)
			case tc.want != nil && *got != *tc.want:
				t.Fatalf("want %d, got %d", *tc.want, *got)
			}
		})
	}
}

func int64p(v int64) *int64 { return &v }
