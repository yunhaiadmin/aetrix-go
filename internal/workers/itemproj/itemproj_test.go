package itemproj

import (
	"context"
	"errors"
	"testing"
)

type fakeStore struct {
	stats Stats
	err   error
	calls int

	fingerprint    string
	fingerprintErr error
	fpCalls        int

	touchErr   error
	touchCalls int
}

func (f *fakeStore) Rebuild(ctx context.Context, shelfGate bool) (Stats, error) {
	f.calls++
	return f.stats, f.err
}

func (f *fakeStore) ChangeFingerprint(ctx context.Context) (string, error) {
	f.fpCalls++
	if f.fingerprintErr != nil {
		return "", f.fingerprintErr
	}
	return f.fingerprint, nil
}

func (f *fakeStore) TouchFreshness(ctx context.Context) error {
	f.touchCalls++
	return f.touchErr
}

func TestRunnerDisabled(t *testing.T) {
	s := &fakeStore{stats: Stats{Libraries: 3}}
	r := New(Config{Enabled: false, RefreshSec: 300}, s, nil)
	res, err := r.RunBatch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res.Libraries != 0 || s.calls != 0 || s.fpCalls != 0 {
		t.Fatalf("disabled should not probe/rebuild: %+v calls=%d fpCalls=%d", res, s.calls, s.fpCalls)
	}
}

func TestRunnerSuccess(t *testing.T) {
	s := &fakeStore{stats: Stats{Libraries: 2, Updated: 5, Deleted: 1}}
	r := New(Config{Enabled: true, RefreshSec: 300}, s, nil)
	res, err := r.RunBatch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated != 5 || res.Deleted != 1 {
		t.Fatalf("res: %+v", res)
	}
}

func TestRunnerFailureSwallowed(t *testing.T) {
	s := &fakeStore{err: errors.New("boom")}
	r := New(Config{Enabled: true, RefreshSec: 300}, s, nil)
	if _, err := r.RunBatch(t.Context()); err != nil {
		t.Fatalf("RunBatch should swallow error: %v", err)
	}
}

func TestComputeKeys(t *testing.T) {
	y := 2024
	title, year := ComputeKeys(LiveItem{Name: "三体", ProductionYear: &y})
	if title != "santi" {
		t.Fatalf("pinyin title key: %q", title)
	}
	if year == nil || *year != 2024 {
		t.Fatalf("year key: %v", year)
	}
	title, year = ComputeKeys(LiveItem{Name: "Dune"})
	if title != "dune" {
		t.Fatalf("ascii title key: %q", title)
	}
	if year != nil {
		t.Fatalf("nil year should stay nil: %v", year)
	}
	title, _ = ComputeKeys(LiveItem{Name: ""})
	if title != "" {
		t.Fatalf("empty name should give empty key: %q", title)
	}
}

func TestIntPtrEqual(t *testing.T) {
	a, b := 1, 1
	if !intPtrEqual(&a, &b) || intPtrEqual(&a, nil) || !intPtrEqual(nil, nil) {
		t.Fatal("intPtrEqual wrong")
	}
}
