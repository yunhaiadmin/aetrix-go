package thumbname

import "testing"

func TestDigestVariantsDifferOnDotted(t *testing.T) {
	// 带点摘要：新口径认、旧口径不认——差异是保留项，钉死防误合。
	if d, ok := Digest("abcdef01.1234abcd_w600.jpg"); !ok || d != "abcdef01.1234abcd" {
		t.Errorf("Digest dotted = %q,%v", d, ok)
	}
	if d := DigestLegacy("abcdef01.1234abcd_w600.jpg"); d != "" {
		t.Errorf("DigestLegacy dotted = %q, want empty", d)
	}
	if d, ok := Digest("abcdef0123456789_w320.jpg"); !ok || d != "abcdef0123456789" {
		t.Errorf("Digest plain = %q,%v", d, ok)
	}
	if d := DigestLegacy("abcdef0123456789_w320.jpg"); d != "abcdef0123456789" {
		t.Errorf("DigestLegacy plain = %q", d)
	}
	if _, ok := Digest("poster.jpg"); ok {
		t.Error("Digest poster should miss")
	}
	if _, ok := Digest("abcdef01_w320"); ok {
		t.Error("Digest no ext should miss")
	}
}
