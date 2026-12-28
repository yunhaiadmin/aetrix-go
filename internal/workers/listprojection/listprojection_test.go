package listprojection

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

func (f *fakeStore) Rebuild(ctx context.Context) (Stats, error) {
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
	s := &fakeStore{stats: Stats{Libraries: 3, Updated: 3}}
	r := New(Config{Enabled: false, RefreshSec: 120}, s, nil)
	res, err := r.RunBatch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res.Libraries != 0 || s.calls != 0 || s.fpCalls != 0 {
		t.Fatalf("disabled should not probe/rebuild: %+v calls=%d fpCalls=%d", res, s.calls, s.fpCalls)
	}
}

func TestRunnerSuccess(t *testing.T) {
	s := &fakeStore{stats: Stats{Libraries: 2, Updated: 2, Deleted: 1}}
	r := New(Config{Enabled: true, RefreshSec: 120}, s, nil)
	res, err := r.RunBatch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res.Libraries != 2 || res.Updated != 2 || res.Deleted != 1 {
		t.Fatalf("res: %+v", res)
	}
	if snap := r.FailureSnapshot(); snap.ConsecutiveFailures != 0 {
		t.Fatalf("failures should be 0: %+v", snap)
	}
}

func TestRunnerFailureCounting(t *testing.T) {
	s := &fakeStore{err: errors.New("boom")}
	r := New(Config{Enabled: true, RefreshSec: 120}, s, nil)
	for i := 0; i < 3; i++ {
		if _, err := r.RunBatch(t.Context()); err != nil {
			t.Fatalf("RunBatch should swallow error: %v", err)
		}
	}
	snap := r.FailureSnapshot()
	if snap.ConsecutiveFailures != 3 {
		t.Fatalf("failures: %+v", snap)
	}
	if snap.LastError != "boom" {
		t.Fatalf("last error: %q", snap.LastError)
	}
	// 成功后清零。
	s.err = nil
	s.stats = Stats{Libraries: 1}
	if _, err := r.RunBatch(t.Context()); err != nil {
		t.Fatal(err)
	}
	if snap := r.FailureSnapshot(); snap.ConsecutiveFailures != 0 {
		t.Fatalf("failures should reset: %+v", snap)
	}
}

func TestCoverTag(t *testing.T) {
	s := NewPgStore(nil, t.TempDir())
	if s.coverTag(nil) != "1" {
		t.Fatal("nil cover should be 1")
	}
	empty := ""
	if s.coverTag(&empty) != "1" {
		t.Fatal("empty cover should be 1")
	}
	missing := "/nonexistent/cover.jpg"
	if s.coverTag(&missing) != "1" {
		t.Fatal("missing file should be 1")
	}
}
