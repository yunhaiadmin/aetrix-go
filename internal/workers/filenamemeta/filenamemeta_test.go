package filenamemeta

import "testing"

func TestParseFilename(t *testing.T) {
	cases := []struct {
		name string
		want Meta
	}{
		// 注：Python 模式只有 x265|h265|hevc，"H.265"（带点）
		// 不命中——与 Python 逐字一致，不是缺陷。
		{"Movie.2024.2160p.WEB-DL.H.265.DTS-HD.mkv",
			Meta{Resolution: "2160p", AudioCodec: "DTS-HD", Source: "WEB-DL"}},
		{"Movie.2160p.WEB-DL.x265.DTS-HD.mkv",
			Meta{Resolution: "2160p", VideoCodec: "H.265", AudioCodec: "DTS-HD", Source: "WEB-DL"}},
		{"/media/Show.S01E01.1080p.BluRay.x264.AC3.mkv",
			Meta{Resolution: "1080p", VideoCodec: "H.264", AudioCodec: "AC3", Source: "BluRay"}},
		{"plain name.mkv", Meta{}},
		{"Show.720p.HDTV.x265.EAC3.mp4",
			Meta{Resolution: "720p", VideoCodec: "H.265", AudioCodec: "E-AC3", Source: "HDTV"}},
		{`C:\media\Film.480p.DVDRip.FLAC.avi`,
			Meta{Resolution: "480p", AudioCodec: "FLAC", Source: "DVDRip"}},
		{"Movie.TrueHD.WEBRip.mkv",
			Meta{AudioCodec: "TrueHD", Source: "WEBRip"}},
		{"Movie.4K.UHD.BDRemux.mkv",
			Meta{Resolution: "2160p", Source: "BluRay"}},
	}
	for _, c := range cases {
		if got := ParseFilename(c.name); got != c.want {
			t.Errorf("ParseFilename(%q) = %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestResolutionToWH(t *testing.T) {
	if w, h := ResolutionToWH("2160p"); w != 3840 || h != 2160 {
		t.Errorf("2160p -> %dx%d", w, h)
	}
	if w, h := ResolutionToWH(""); w != 0 || h != 0 {
		t.Errorf("empty -> %dx%d", w, h)
	}
}
