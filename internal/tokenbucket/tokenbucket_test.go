package tokenbucket

import (
	"context"
	"testing"
	"time"
)

func TestAllowBurstThenRefill(t *testing.T) {
	l := New(100, 2) // 100/s, burst 2, starts full
	if !l.Allow() || !l.Allow() {
		t.Fatal("initial burst should allow 2")
	}
	if l.Allow() {
		t.Fatal("third immediate Allow should fail")
	}
	time.Sleep(25 * time.Millisecond) // >=2 tokens refilled (capped at burst)
	if !l.Allow() || !l.Allow() {
		t.Fatal("after refill burst should allow 2 again")
	}
	if l.Allow() {
		t.Fatal("refill must cap at burst")
	}
}

func TestWaitBlocksUntilToken(t *testing.T) {
	l := New(50, 1) // one token per 20ms
	if err := l.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := l.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 15*time.Millisecond {
		t.Fatalf("second Wait returned too early: %v", d)
	}
}

func TestWaitContextCancel(t *testing.T) {
	l := New(1, 1) // one token per second
	if err := l.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := l.Wait(ctx); err == nil {
		t.Fatal("Wait should fail on ctx cancel")
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("Wait ignored ctx cancel: %v", d)
	}
	// Cancelled reservation must not eat the next token: after ~1s a
	// token is available again via Allow.
	deadline := time.Now().Add(2 * time.Second)
	for !l.Allow() {
		if time.Now().After(deadline) {
			t.Fatal("token never refilled after cancelled Wait")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWaitAlreadyCancelledContext(t *testing.T) {
	l := New(1000, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.Wait(ctx); err == nil {
		t.Fatal("Wait with cancelled ctx should fail even with tokens available")
	}
	if !l.Allow() {
		t.Fatal("cancelled Wait must not consume the token")
	}
}
