// Package ratelimit provides per-key weighted sliding-window limits.
package ratelimit

import (
	"math/bits"
	"sync"
	"time"
)

type Limiter struct {
	mu        sync.Mutex
	pending   int64
	unlimited bool
	limit     int64
	windowNS  int64
	curCount  int64
	curStart  int64
	prevCount int64
}

// New returns a limiter with `limit` units per windowSec seconds.
// limit <= 0 means unlimited.
func New(limit int, windowSec int64) *Limiter {
	l := &Limiter{unlimited: limit <= 0, limit: int64(limit), windowNS: windowSec * int64(time.Second)}
	l.curStart = time.Now().UnixNano()
	return l
}

// Allow tries to consume n units. Returns false if that would exceed the limit.
func (l *Limiter) Allow(n int64) bool {
	if l.unlimited {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now().UnixNano()
	l.roll(now)
	if n > l.limit-l.curCount-l.prevWeight(now)-l.pending {
		return false
	}
	l.curCount += n
	return true
}

func (l *Limiter) roll(now int64) {
	start := l.curStart
	windows := (now - start) / l.windowNS
	if windows < 1 {
		return
	}
	old := l.curCount
	l.curCount = 0
	if windows > 1 {
		old = 0
	}
	l.prevCount = old
	l.curStart = start + windows*l.windowNS
}

// prevWeight returns how much of the previous window's count still counts
// against the current one. The previous window ended when the current one
// started (curStart); its count decays linearly to zero over the current
// window, so a burst in one window taxes the next only in proportion to the
// overlap.
func (l *Limiter) prevWeight(now int64) int64 {
	elapsed := now - l.curStart
	if elapsed <= 0 {
		return l.prevCount
	}
	if elapsed >= l.windowNS {
		return 0
	}
	p := l.prevCount
	if p == 0 {
		return 0
	}
	rem := l.windowNS - elapsed
	hi, lo := bits.Mul64(uint64(p), uint64(rem))
	weight, _ := bits.Div64(hi, lo, uint64(l.windowNS))
	return int64(weight)
}

// Add accounts n units against the current window without enforcing the
// limit. Used to settle actual token counts once a response completes.
func (l *Limiter) Add(n int64) {
	if l.unlimited || n <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roll(time.Now().UnixNano())
	l.curCount += n
}

func (l *Limiter) CanAllow(n int64) bool {
	if l.unlimited {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now().UnixNano()
	l.roll(now)
	return n <= l.limit-l.curCount-l.prevWeight(now)-l.pending
}

// Limit returns the configured limit (0 when unlimited). Used to detect
// limit changes across snapshot rebuilds.
func (l *Limiter) Limit() int { return int(l.limit) }

// Reserve counts the estimated tokens of a request until its usage is known.
// Outstanding requests remain visible across window boundaries.
func (l *Limiter) Reserve(n int64) bool {
	if l == nil || l.unlimited {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now().UnixNano()
	l.roll(now)
	if n > l.limit-l.curCount-l.prevWeight(now)-l.pending {
		return false
	}
	l.pending += n
	return true
}
func (l *Limiter) Settle(reserved, actual int64) {
	if l == nil || l.unlimited {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roll(time.Now().UnixNano())
	l.pending -= reserved
	l.curCount += actual
}
