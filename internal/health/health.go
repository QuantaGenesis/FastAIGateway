// Package health tracks key cooldowns and step latency using atomic updates.
package health

import (
	"math"
	"sync"
	"sync/atomic"
)

// Outcome is one upstream attempt result, pushed to the ring after a request.
type Outcome struct {
	KeyID    int64
	MemberID int64
	TTFBMS   int64 // time to first byte of upstream response; 0 if connect failed
	OK       bool
	// Status is the upstream HTTP status (0 for connect/timeout errors).
	Status int
	// RetryAfterMS comes from a 429 Retry-After header; 0 = absent.
	RetryAfterMS int64
}

// KeyHealth is shared by all attempts using a key. Routing reads the deadline lock-free.
type KeyHealth struct {
	CooldownUntilMS atomic.Int64 // unix ms
	authMu          sync.Mutex   // orders auth failures and their deadlines with manual resets
	authFails       atomic.Uint64
	// process-lifetime attempt counters (read by the admin health view)
	totalCalls  atomic.Int64
	totalErrors atomic.Int64
	lastStatus  atomic.Int64 // upstream status of the last failed attempt
	lastErrMS   atomic.Int64 // unix ms of the last failed attempt
}

func (k *KeyHealth) Cooled(nowMS int64) bool {
	return k.CooldownUntilMS.Load() > nowMS
}

func (k *KeyHealth) Cooldown(ms int64, nowMS int64) {
	for {
		cur := k.CooldownUntilMS.Load()
		until := nowMS + ms
		if cur >= until {
			return
		}
		if k.CooldownUntilMS.CompareAndSwap(cur, until) {
			return
		}
	}
}

func (k *KeyHealth) Clear() {
	k.authMu.Lock()
	defer k.authMu.Unlock()
	k.CooldownUntilMS.Store(0)
	k.authFails.Store(0)
}

const (
	authCooldown int64 = 30_000
	rateCooldown       = 30_000
)

// Apply mutates key health for one outcome. Concurrent requests share the same health state.
func (k *KeyHealth) Apply(o Outcome, nowMS int64) {
	k.totalCalls.Add(1)
	if !o.OK {
		k.totalErrors.Add(1)
		k.lastStatus.Store(int64(o.Status))
		k.lastErrMS.Store(nowMS)
	}
	switch {
	case o.Status == 401 || o.Status == 403:
		k.authMu.Lock()
		doublings := k.authFails.Add(1) - 1
		delay := math.MaxInt64 - nowMS
		// Double until the deadline reaches the largest representable Unix millisecond.
		if authCooldown <= delay>>doublings {
			delay = authCooldown << doublings
		}
		k.Cooldown(delay, nowMS)
		k.authMu.Unlock()
	case o.Status == 429:
		if o.RetryAfterMS > 0 {
			k.Cooldown(o.RetryAfterMS, nowMS)
		} else {
			k.Cooldown(rateCooldown, nowMS)
		}
	case o.OK:
		k.authFails.Store(0)
	}
}

// MemberLatency is an EWMA of upstream TTFB, stored as atomic bits.
type MemberLatency struct{ bits atomic.Uint64 }

const ewmaAlpha = 0.2

func (m *MemberLatency) Update(ttfbMS float64) {
	for {
		old := m.bits.Load()
		var nv float64
		if old == 0 {
			nv = ttfbMS
		} else {
			nv = ewmaAlpha*ttfbMS + (1-ewmaAlpha)*math.Float64frombits(old)
		}
		if m.bits.CompareAndSwap(old, math.Float64bits(nv)) {
			return
		}
	}
}

func (m *MemberLatency) Get() float64 {
	b := m.bits.Load()
	if b == 0 {
		return 0 // no samples yet; treat as neutral (callers pick by other means)
	}
	return math.Float64frombits(b)
}

func (k *KeyHealth) CooldownRemaining(nowMS int64) int64 {
	r := k.CooldownUntilMS.Load() - nowMS
	if r < 0 {
		return 0
	}
	return r
}

// CallStats returns the process-lifetime attempt counters for the admin
// health view: total calls, failed calls, the upstream status of the last
// failure, and when it happened (unix ms, 0 = never).
func (k *KeyHealth) CallStats() (calls, errors int64, lastStatus, lastErrMS int64) {
	return k.totalCalls.Load(), k.totalErrors.Load(), k.lastStatus.Load(), k.lastErrMS.Load()
}
