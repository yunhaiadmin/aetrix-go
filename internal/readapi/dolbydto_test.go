package readapi

// 杜比 DTO 回归（2026-12-12）：streamDTO 发 Emby
// ExtendedVideoType/SubType/Description、DolbyVisionLevel、
// CodecTag、Color* 与 Jellyfin VideoRangeType/Dv* 原始字段；
// 存量未重探行只派生粗粒度；非视频流不发。

import "testing"

func dvI64p(v int64) *int64 { return &v }

func TestDolbyDTO(t *testing.T) {
	dc := &dtoCtx{}
	it := &Item{}
	cases := []struct {
		name   string
		stream *Stream
		want   map[string]any
		absent []string
	}{
		{
			name: "P8.1",
			stream: &Stream{
				StreamType: "Video", VideoRange: strPtr("DolbyVision"),
				CodecTag: strPtr("dvh1"), ColorPrimaries: strPtr("bt2020"),
				ColorSpace: strPtr("bt2020nc"), ColorTransfer: strPtr("smpte2084"),
				DvVersionMajor: dvI64p(1), DvVersionMinor: dvI64p(0),
				DvProfile: dvI64p(8), DvLevel: dvI64p(6),
				DvRpuPresent: dvI64p(1), DvElPresent: dvI64p(0),
				DvBlPresent: dvI64p(1), DvBlCompatID: dvI64p(1),
			},
			want: map[string]any{
				"ExtendedVideoType":               "DolbyVision",
				"ExtendedVideoSubType":            "DoviProfile81",
				"ExtendedVideoSubTypeDescription": "Profile 8.1 (HDR10 compatible)",
				"DolbyVisionLevel":                int64(6),
				"VideoRangeType":                  "DOVIWithHDR10",
				"CodecTag":                        "dvh1",
				"ColorPrimaries":                  "bt2020",
				"ColorSpace":                      "bt2020nc",
				"ColorTransfer":                   "smpte2084",
				"DvProfile":                       int64(8),
				"DvLevel":                         int64(6),
				"DvBlSignalCompatibilityId":       int64(1),
				"RpuPresentFlag":                  int64(1),
				"ElPresentFlag":                   int64(0),
				"BlPresentFlag":                   int64(1),
			},
		},
		{
			name: "P7",
			stream: &Stream{
				StreamType: "Video", VideoRange: strPtr("DolbyVision"),
				DvProfile: dvI64p(7), DvLevel: dvI64p(6),
				DvElPresent: dvI64p(1), DvBlCompatID: dvI64p(6),
			},
			want: map[string]any{
				"ExtendedVideoSubType":            "DoviProfile76",
				"ExtendedVideoSubTypeDescription": "Profile 7.6 (Bluray)",
				"VideoRangeType":                  "DOVIWithEL",
				"DolbyVisionLevel":                int64(6),
			},
		},
		{
			name: "P5",
			stream: &Stream{
				StreamType: "Video", VideoRange: strPtr("DolbyVision"),
				DvProfile: dvI64p(5), DvLevel: dvI64p(6), DvBlCompatID: dvI64p(0),
			},
			want: map[string]any{
				"ExtendedVideoSubType":            "DoviProfile50",
				"ExtendedVideoSubTypeDescription": "Profile 5.0",
				"VideoRangeType":                  "DOVI",
			},
		},
		{
			name: "P8.4",
			stream: &Stream{
				StreamType: "Video", VideoRange: strPtr("DolbyVision"),
				DvProfile: dvI64p(8), DvLevel: dvI64p(6), DvBlCompatID: dvI64p(4),
			},
			want: map[string]any{
				"ExtendedVideoSubType": "DoviProfile84",
				"VideoRangeType":       "DOVIWithHLG",
			},
		},
		{
			name: "HDR10",
			stream: &Stream{
				StreamType: "Video", VideoRange: strPtr("HDR10"),
				ColorPrimaries: strPtr("bt2020"), ColorTransfer: strPtr("smpte2084"),
			},
			want: map[string]any{
				"ExtendedVideoType":    "Hdr10",
				"ExtendedVideoSubType": "Hdr10",
				"VideoRangeType":       "HDR10",
				"ColorPrimaries":       "bt2020",
			},
			absent: []string{"DolbyVisionLevel", "DvProfile"},
		},
		{
			name: "HDR10Plus",
			stream: &Stream{
				StreamType: "Video", VideoRange: strPtr("HDR10"),
				Hdr10Plus: func() *bool { b := true; return &b }(),
			},
			want: map[string]any{
				"ExtendedVideoType":    "Hdr10Plus",
				"ExtendedVideoSubType": "Hdr10Plus0",
				"VideoRangeType":       "HDR10Plus",
			},
		},
		{
			name:   "SDR",
			stream: &Stream{StreamType: "Video", VideoRange: strPtr("SDR")},
			want: map[string]any{
				"ExtendedVideoType":    "None",
				"ExtendedVideoSubType": "None",
				"VideoRangeType":       "SDR",
			},
			absent: []string{"DolbyVisionLevel", "CodecTag"},
		},
		{
			// 存量未重探：只有 video_range，粗粒度派生、无具体参数。
			name:   "legacy DolbyVision",
			stream: &Stream{StreamType: "Video", VideoRange: strPtr("DolbyVision")},
			want: map[string]any{
				"ExtendedVideoType": "DolbyVision",
				"VideoRangeType":    "DOVI",
			},
			absent: []string{"ExtendedVideoSubType", "DolbyVisionLevel", "DvProfile"},
		},
		{
			name:   "unknown range",
			stream: &Stream{StreamType: "Video"},
			want:   map[string]any{},
			absent: []string{"ExtendedVideoType", "VideoRangeType"},
		},
		{
			name: "audio untouched",
			stream: &Stream{
				StreamType: "Audio", VideoRange: strPtr("DolbyVision"),
				DvProfile: dvI64p(8),
			},
			want:   map[string]any{},
			absent: []string{"ExtendedVideoType", "VideoRangeType", "DvProfile"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dto := dc.streamDTO(c.stream, "", it, "", "")
			for k, want := range c.want {
				if got := dto[k]; got != want {
					t.Errorf("dto[%q] = %#v, want %#v", k, got, want)
				}
			}
			for _, k := range c.absent {
				if _, ok := dto[k]; ok {
					t.Errorf("dto[%q] present (%#v), want absent", k, dto[k])
				}
			}
		})
	}
}
