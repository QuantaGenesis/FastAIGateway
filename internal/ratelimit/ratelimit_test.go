package ratelimit

import (
	"sync"
	"testing"
	"time"
)

func TestAllowUnderLimit(t *testing.T) {
	l := New(5, 60)
	for i := 0; i < 5; i++ {
		if !l.Allow(1) {
			t.Fatalf("request %d should be allowed", i)
		}
	}
	if l.Allow(1) {
		t.Fatal("6th request should be denied")
	}
}

func TestUnlimited(t *testing.T) {
	l := New(0, 60)
	for i := 0; i < 1000; i++ {
		if !l.Allow(1000) {
			t.Fatal("unlimited limiter must always allow")
		}
	}
}

func TestConcurrentAllowCounts(t *testing.T) {
	l := New(100, 60)
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed, denied := 0, 0
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok := l.Allow(1)
			mu.Lock()
			defer mu.Unlock()
			if ok {
				allowed++
			} else {
				denied++
			}
		}()
	}
	wg.Wait()
	if allowed != 100 || denied != 100 {
		t.Fatalf("expected exactly 100 allowed / 100 denied, got %d/%d", allowed, denied)
	}
}

func TestTokenUnits(t *testing.T) {
	l := New(1000, 60)
	for i := 0; i < 10; i++ {
		if !l.Allow(100) {
			t.Fatalf("batch %d should be allowed", i)
		}
	}
	if l.Allow(1) {
		t.Fatal("over-budget batch should be denied")
	}
}

// Regression tests for the sliding decay: a saturated window must tax the
// next window in proportion to elapsed time, never block it entirely.

func TestPrevWindowDecayCurve(t *testing.T) {
	l := New(10, 60)
	for i := 0; i < 10; i++ {
		if !l.Allow(1) {
			t.Fatalf("request %d should be allowed", i)
		}
	}
	if l.Allow(1) {
		t.Fatal("11th request in the same window should be denied")
	}
	// simulate the rollover: the saturated window becomes the previous one
	l.prevCount = 10
	l.curCount = 0
	base := time.Now().UnixNano()
	l.curStart = base

	// the previous count decays linearly over the current window
	for _, tc := range []struct {
		elapsed time.Duration
		want    int64
	}{
		{0, 10},               // full weight at the boundary
		{30 * time.Second, 5}, // half decayed halfway
		{54 * time.Second, 1}, // almost gone
		{60 * time.Second, 0}, // fully decayed at window end
	} {
		if w := l.prevWeight(base + int64(tc.elapsed)); w != tc.want {
			t.Fatalf("prevWeight at %v: want %d, got %d", tc.elapsed, tc.want, w)
		}
	}
}

func TestSaturatedWindowDoesNotBlockNextWindow(t *testing.T) {
	l := New(10, 60)
	for i := 0; i < 10; i++ {
		l.Allow(1)
	}
	// roll into the next window
	l.curStart = time.Now().UnixNano() - int64(61*time.Second)
	if !l.Allow(1) {
		t.Fatal("the next window must not be fully blocked by the previous one")
	}
	// ...but the burst still taxes it: the leftover capacity is small
	if l.Allow(1) {
		t.Fatal("leftover capacity right after a saturated window is 1, not unlimited")
	}
}

func TestAddAccountsAndCanAllow(t *testing.T) {
	l := New(10, 60)
	l.Add(8)
	if !l.CanAllow(1) {
		t.Fatal("CanAllow(1) with 8/10 used must be true")
	}
	l.Add(5) // settles actuals beyond the screen; Add does not limit
	if l.CanAllow(1) {
		t.Fatal("CanAllow must be false once the window is over budget")
	}
	if l.Allow(1) {
		t.Fatal("Allow must be false once the window is over budget")
	}
	// unlimited limiter: Add and CanAllow are no-ops
	u := New(0, 60)
	u.Add(1000)
	if !u.CanAllow(1) || !u.Allow(1) {
		t.Fatal("unlimited limiter must always allow")
	}
}

func TestReservationSurvivesWindowRollover(t *testing.T) {
	l := New(100, 60)
	if !l.Reserve(70) {
		t.Fatal("initial reservation failed")
	}
	l.curStart -= int64(2 * time.Minute)
	if l.Reserve(40) {
		t.Fatal("inflight reservation disappeared")
	}
	l.Settle(70, 20)
	if !l.Reserve(80) || l.Reserve(1) {
		t.Fatal("actual settlement incorrect")
	}
	l.Settle(80, 0)
	if !l.Reserve(80) {
		t.Fatal("failed attempt kept its reservation")
	}
}
