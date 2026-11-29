package variantprobe

import "testing"

func TestClassifyHTTPStatus(t *testing.T) {
	cases := []struct {
		status int
		ctype  string
		want   Outcome
	}{
		{206, "video/mp4", OutcomeOK},
		{200, "video/mp4", OutcomeOK},
		{200, "text/html; charset=utf-8", OutcomeRemoteUnavailable},
		{401, "", OutcomeCredentialError},
		{403, "", OutcomeCredentialError},
		{404, "", OutcomeUnknown},
		{500, "", OutcomeRemoteUnavailable},
		{302, "", OutcomeRemoteUnavailable},
	}
	for _, c := range cases {
		if got := ClassifyHTTPStatus(c.status, c.ctype); got != c.want {
			t.Errorf("ClassifyHTTPStatus(%d, %q) = %q, want %q", c.status, c.ctype, got, c.want)
		}
	}
}

func TestVariantKey(t *testing.T) {
	id := int64(42)
	if got := VariantKey("mount_relay", &id); got != "mount_relay:42" {
		t.Errorf("got %q", got)
	}
	if got := VariantKey("mount_relay", nil); got != "mount_relay" {
		t.Errorf("got %q", got)
	}
	if got := VariantKey("drive_relay", &id); got != "drive_relay" {
		t.Errorf("got %q", got)
	}
}

func TestOutcomeIsFailure(t *testing.T) {
	if !OutcomeCredentialError.IsFailure() || !OutcomeRemoteUnavailable.IsFailure() {
		t.Fatal("failure kinds")
	}
	if OutcomeOK.IsFailure() || OutcomeUnknown.IsFailure() || OutcomeDeferred.IsFailure() {
		t.Fatal("non-failure kinds")
	}
}
