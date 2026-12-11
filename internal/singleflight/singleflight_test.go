package singleflight

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDoSuppressesDuplicates(t *testing.T) {
	var g Group
	var calls atomic.Int64
	const n = 8
	var wg sync.WaitGroup
	results := make([]any, n)
	shared := make([]bool, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			v, err, s := g.Do("k", func() (any, error) {
				calls.Add(1)
				time.Sleep(30 * time.Millisecond)
				return "v", nil
			})
			if err != nil {
				t.Error(err)
			}
			results[i] = v
			shared[i] = s
		}(i)
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("fn ran %d times, want 1", calls.Load())
	}
	sharedCount := 0
	for i := 0; i < n; i++ {
		if results[i] != "v" {
			t.Fatalf("result[%d] = %v", i, results[i])
		}
		if shared[i] {
			sharedCount++
		}
	}
	if sharedCount != n {
		t.Fatalf("shared count = %d, want %d (all callers shared one execution)", sharedCount, n)
	}
	// After completion a new Do re-executes and is not shared.
	_, _, s := g.Do("k", func() (any, error) { calls.Add(1); return "v2", nil })
	if s {
		t.Fatal("solo Do after completion should not be shared")
	}
	if calls.Load() != 2 {
		t.Fatalf("fn ran %d times, want 2", calls.Load())
	}
}

func TestDoDifferentKeysIndependent(t *testing.T) {
	var g Group
	var calls atomic.Int64
	var wg sync.WaitGroup
	for _, k := range []string{"a", "b"} {
		wg.Add(1)
		go func(k string) {
			defer wg.Done()
			_, _, _ = g.Do(k, func() (any, error) {
				calls.Add(1)
				time.Sleep(20 * time.Millisecond)
				return k, nil
			})
		}(k)
	}
	wg.Wait()
	if calls.Load() != 2 {
		t.Fatalf("fn ran %d times, want 2", calls.Load())
	}
}

func TestDoErrorShared(t *testing.T) {
	var g Group
	boom := errors.New("boom")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err, _ := g.Do("k", func() (any, error) {
				time.Sleep(20 * time.Millisecond)
				return nil, boom
			})
			if !errors.Is(err, boom) {
				t.Errorf("err = %v, want boom", err)
			}
		}()
	}
	wg.Wait()
}

func TestDoPanicPropagatesToAllWaiters(t *testing.T) {
	var g Group
	const n = 4
	var wg sync.WaitGroup
	var panics atomic.Int64
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if recover() != nil {
					panics.Add(1)
				}
			}()
			_, _, _ = g.Do("k", func() (any, error) {
				time.Sleep(20 * time.Millisecond)
				panic("kaboom")
			})
		}()
	}
	wg.Wait()
	if panics.Load() != n {
		t.Fatalf("%d callers panicked, want %d", panics.Load(), n)
	}
	// Group stays usable after a panic.
	v, err, _ := g.Do("k", func() (any, error) { return 1, nil })
	if err != nil || v != 1 {
		t.Fatalf("after panic Do = %v, %v", v, err)
	}
}
