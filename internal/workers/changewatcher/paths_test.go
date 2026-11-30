package changewatcher

import "testing"

func TestParentPrefix(t *testing.T) {
	cases := map[string]string{
		"mount://1/剧集/新剧集/E01.mkv": "mount://1/剧集/新剧集",
		"mount://1/剧集/E01.mkv":       "mount://1/剧集",
		"mount://2/E01.mkv":           "mount://2/",
		"/media/libA/new1.mkv":        "/media/libA",
		"/new1.mkv":                   "/",
	}
	for in, want := range cases {
		if got := parentPrefix(in); got != want {
			t.Errorf("parentPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseModTS(t *testing.T) {
	if got := parseModTS("2024-01-01T00:00:00.000Z"); got <= 0 {
		t.Errorf("iso zulu: %v", got)
	}
	if got := parseModTS(float64(123)); got != 123 {
		t.Errorf("numeric: %v", got)
	}
	if got := parseModTS(""); got != 0 {
		t.Errorf("empty: %v", got)
	}
	if got := parseModTS("not-a-date"); got != 0 {
		t.Errorf("garbage: %v", got)
	}
}
