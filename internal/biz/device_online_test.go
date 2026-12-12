package biz

import (
	"testing"
	"time"
)

func TestDeviceOnline(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 30, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time {
		v := now.Add(-d)
		return &v
	}
	cases := []struct {
		name    string
		seen    *time.Time
		blocked bool
		want    bool
	}{
		{"just now", at(0), false, true},
		{"within window", at(9 * time.Minute), false, true},
		{"at window edge", at(10 * time.Minute), false, false},
		{"two hours ago", at(2 * time.Hour), false, false},
		{"three days ago", at(72 * time.Hour), false, false},
		{"never seen", nil, false, false},
		{"blocked but recent", at(time.Minute), true, false},
	}
	for _, c := range cases {
		if got := deviceOnline(c.seen, c.blocked, now); got != c.want {
			t.Errorf("%s: deviceOnline = %v, want %v", c.name, got, c.want)
		}
	}
}
