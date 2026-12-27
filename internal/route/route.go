// Package route implements combo strategies and the failover execution
// loop. Strategies produce an ordered candidate plan over the combo's steps;
// the loop walks it, escalating on key-level vs step-level failures.
package route

import (
	"context"
	"math/rand/v2"
	"sort"
	"sync"
	"time"

	"fastgateway/internal/state"
)

// ---- strategy ordering ----

// ReqCtx carries request-scoped routing inputs.
type ReqCtx struct {
	TokenEstimate int64
	SessionID     string // X-Session-ID header value; "" if absent
	Eligible      func(*state.Step) bool
	Prepare       func(*state.Step) bool // lazy protocol check, before consuming key limits
	Context       context.Context
	Preview       bool
	EndKeyID      int64 // endpoint key id; sticky fallback when no session
	KeyPin        int64 // when non-zero, restrict attempts to this provider key (admin playground)
}

// pinsTo reports whether key id is usable under the request's key pin.
func (r *ReqCtx) pinsTo(id int64) bool {
	return r == nil || r.KeyPin == 0 || r.KeyPin == id
}

// Order returns the initial step ordering for a combo. steps arrive sorted
// by position from the snapshot build. Exported for the admin combo-test
// endpoint.
func Order(combo *state.Combo, steps []*state.Step, rctx *ReqCtx, sticky *StickyCache) []*state.Step {
	n := len(steps)
	if n <= 1 {
		return steps
	}
	var cursor uint64
	if combo.Strategy == "round_robin" {
		cursor = combo.Cursor.Load()
		if !rctx.Preview {
			cursor = combo.Cursor.Add(1) - 1
		}
	}
	// Apply the strategy independently inside each priority tier.
	for i := 1; i < n; i++ {
		if steps[i].Tier != steps[0].Tier {
			ordered := append([]*state.Step(nil), steps...)
			sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Tier < ordered[j].Tier })
			for start := 0; start < n; {
				end := start + 1
				for end < n && ordered[end].Tier == ordered[start].Tier {
					end++
				}
				copy(ordered[start:end], orderTier(combo, ordered[start:end], rctx, sticky, cursor))
				start = end
			}
			return ordered
		}
	}
	return orderTier(combo, steps, rctx, sticky, cursor)
}

func orderTier(combo *state.Combo, steps []*state.Step, rctx *ReqCtx, sticky *StickyCache, cursor uint64) []*state.Step {
	n := len(steps)
	if n <= 1 {
		return steps
	}
	switch combo.Strategy {
	case "round_robin":
		i := int(cursor % uint64(n))
		out := make([]*state.Step, 0, n)
		out = append(out, steps[i:]...)
		out = append(out, steps[:i]...)
		return out
	case "weighted":
		return weightedShuffle(steps)
	case "random":
		out := append([]*state.Step(nil), steps...)
		rand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
		return out
	case "least_used":
		out := append([]*state.Step(nil), steps...)
		sort.SliceStable(out, func(i, j int) bool {
			return out[i].UseCount.Load() < out[j].UseCount.Load()
		})
		return out
	case "latency":
		// power of two choices: sample two steps at random, prefer the one
		// with the lower EWMA TTFB. Sorting the whole herd by latency would
		// stampede every request onto whichever step got lucky last.
		a, b := rand.IntN(n), rand.IntN(n)
		if a == b {
			b = (b + 1) % n
		}
		winner, other := out2(a, b, steps)
		rest := make([]*state.Step, 0, n-1)
		for _, s := range steps {
			if s != winner && s != other {
				rest = append(rest, s)
			}
		}
		rest = append(rest, other)
		return append([]*state.Step{winner}, rest...)
	case "cost":
		out := append([]*state.Step(nil), steps...)
		sort.SliceStable(out, func(i, j int) bool {
			left := out[i].Model.InputPrice + out[i].Model.OutputPrice
			right := out[j].Model.InputPrice + out[j].Model.OutputPrice
			if left == 0 || right == 0 {
				return left > 0 && right == 0
			}
			return left < right
		})
		return out
	case "sticky":
		if s := sticky.Get(combo, rctx.SessionID, rctx.EndKeyID); s != nil {
			// preferred step first, rest in weighted-random order as fallback
			idx := indexOfStep(steps, s)
			if idx < 0 {
				return weightedShuffle(steps)
			}
			rest := make([]*state.Step, 0, n-1)
			rest = append(rest, steps[:idx]...)
			rest = append(rest, steps[idx+1:]...)
			return append([]*state.Step{s}, weightedShuffle(rest)...)
		}
		return weightedShuffle(steps)
	default: // failover, fill_first: static position order
		return steps
	}
}

// out2 returns the two sampled steps ordered winner-first by EWMA latency.
// A step with no samples yet (EWMA 0) is treated as untested and preferred,
// so new steps get traffic instead of being starved.
func out2(a, b int, steps []*state.Step) (winner, other *state.Step) {
	x, y := steps[a], steps[b]
	xl, yl := x.Latency.Get(), y.Latency.Get()
	if xl == yl {
		if a < b {
			return x, y
		}
		return y, x
	}
	if xl < yl {
		return x, y
	}
	return y, x
}

func indexOfStep(ss []*state.Step, s *state.Step) int {
	for i, x := range ss {
		if x == s {
			return i
		}
	}
	return -1
}

// weightedShuffle samples steps without replacement, proportionally to weight.
func weightedShuffle(steps []*state.Step) []*state.Step {
	// Independent exponential draws give a weighted ordering without
	// replacement. No sum of integer weights can overflow.
	type draw struct {
		step  *state.Step
		score float64
	}
	draws := make([]draw, len(steps))
	for i, step := range steps {
		draws[i] = draw{step, rand.ExpFloat64() / float64(max(1, step.Weight))}
	}
	sort.Slice(draws, func(i, j int) bool { return draws[i].score < draws[j].score })
	out := make([]*state.Step, len(draws))
	for i, d := range draws {
		out[i] = d.step
	}
	return out
}

// ---- sticky cache: sharded, TTL-bucketed step affinity ----

const stickyShards = 64

type stickyEntry struct {
	stepID  int64
	expires int64 // unix ms
}

type stickyID struct {
	combo   int64
	session string
}

type stickyShard struct {
	mu sync.Mutex
	m  map[stickyID]stickyEntry
}

type StickyCache struct {
	shards [stickyShards]stickyShard
}

func NewStickyCache() *StickyCache {
	c := &StickyCache{}
	for i := range stickyShards {
		c.shards[i].m = map[stickyID]stickyEntry{}
	}
	return c
}

func (c *StickyCache) shard(comboID int64, key string) *stickyShard {
	h := uint64(comboID)
	for i := range key {
		h = h*31 + uint64(key[i])
	}
	return &c.shards[h%stickyShards]
}

// Get returns the pinned step if present, still fresh, and still a step of
// the given combo (pointer identity within the current snapshot).
func (c *StickyCache) Get(combo *state.Combo, session string, endKeyID int64) *state.Step {
	if session == "" {
		if endKeyID == 0 {
			return nil
		}
		session = "ep:" + itoa(endKeyID)
	}
	sh := c.shard(combo.ID, session)
	now := time.Now().UnixMilli()
	sh.mu.Lock()
	defer sh.mu.Unlock()
	e, ok := sh.m[stickyID{combo.ID, session}]
	if !ok || e.expires <= now {
		return nil
	}
	for _, s := range combo.Steps {
		if s.ID == e.stepID {
			return s
		}
	}
	return nil
}

func (c *StickyCache) Set(comboID int64, session string, s *state.Step, ttl time.Duration) {
	if session == "" {
		return
	}
	sh := c.shard(comboID, session)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.m[stickyID{comboID, session}] = stickyEntry{stepID: s.ID, expires: time.Now().Add(ttl).UnixMilli()}
	if len(sh.m) > 4096 {
		// cheap opportunistic sweep: drop expired entries
		now := time.Now().UnixMilli()
		for k, e := range sh.m {
			if e.expires <= now {
				delete(sh.m, k)
			}
		}
	}
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// ---- error classification ----

type errClass int

const (
	classOK errClass = iota
	classFatal
	classKeyErr
	classStepErr
)

// classify maps one upstream result to an escalation class:
// fatal → return to client; key → next key, same step; step → next step.
func classify(ok bool, status int, midStream bool) errClass {
	if ok {
		return classOK
	}
	if midStream {
		return classFatal // response already partially delivered
	}
	switch {
	case status == 401 || status == 403 || status == 429:
		return classKeyErr
	case status == 0 || status >= 500 || status == 408 || status == 425:
		return classStepErr
	default: // 4xx the upstream understood and rejected: not retryable
		return classFatal
	}
}

// ---- execution loop ----

// AttemptLog records one attempt for the combo test endpoint.
type AttemptLog struct {
	StepModel string `json:"model"`
	Provider  string `json:"provider"`
	KeyID     int64  `json:"key_id"`
	Status    int    `json:"status"`
	OK        bool   `json:"ok"`
	TTFBMS    int64  `json:"ttfb_ms"`
	Err       string `json:"err,omitempty"`
}

// AttemptResult is what one upstream execution reports back to the loop.
type AttemptResult struct {
	Tokens          int64
	ProviderFailure bool
	NativeError     []byte
	OK              bool
	Status          int
	TTFBMS          int64
	Err             string
	MidStream       bool
	RetryAfterMS    int64
}

// Executor performs one upstream attempt for (step, key).
type Executor func(step *state.Step, key *state.Key) AttemptResult

// Run executes the failover loop for one request.
// exec must never be called twice with the same (step,key) pair.
// Returns the attempt log and the terminal result: success, fatal error
// already delivered to the client, or exhaustion (caller reports 502).
func Run(combo *state.Combo, rctx *ReqCtx, sticky *StickyCache, exec Executor) (logs []AttemptLog, result AttemptResult, exhausted bool) {
	steps := combo.Steps
	if rctx.Eligible != nil {
		steps = make([]*state.Step, 0, len(steps))
		for _, s := range combo.Steps {
			if rctx.Eligible(s) {
				steps = append(steps, s)
			}
		}
	}
	plan := Order(combo, steps, rctx, sticky)
	exclStep := map[*state.Step]bool{}
	exclKey := map[int64]bool{}     // keys that failed auth/ratelimit this request
	exclPair := map[[2]int64]bool{} // (step id, key id): fill_first step-level retries

	sessionSticky := combo.Strategy == "sticky" && (rctx.SessionID != "" || rctx.EndKeyID != 0)
	stickyTTL := time.Duration(combo.StickyTTL) * time.Second
	if combo.StickyTTL <= 0 {
		stickyTTL = 600 * time.Second
	}

	var lastRes AttemptResult
	attempt := 0
	for attempt < combo.MaxAttempts {
		if rctx.Context != nil && rctx.Context.Err() != nil {
			return logs, AttemptResult{Status: 504, Err: rctx.Context.Err().Error()}, true
		}
		nowMS := time.Now().UnixMilli()
		step := nextStep(plan, exclStep, exclKey, exclPair, nowMS, rctx.KeyPin)
		if step == nil {
			break
		}
		allowed, probe := step.Provider.Runtime.Acquire(step.Provider.MaxInflight, nowMS)
		if !allowed {
			exclStep[step] = true
			continue
		}
		if rctx.Prepare != nil && !rctx.Prepare(step) {
			step.Provider.Runtime.Release(probe, false, false, nowMS)
			exclStep[step] = true
			continue
		}
		key := step.PickKey(func(id int64) bool {
			return exclKey[id] || exclPair[[2]int64{step.ID, id}] || !rctx.pinsTo(id)
		}, nowMS, rctx.TokenEstimate)
		if key == nil {
			step.Provider.Runtime.Release(probe, false, false, nowMS)
			exclStep[step] = true
			continue
		}
		attempt++
		res := exec(step, key)
		key.TPM.Settle(rctx.TokenEstimate, res.Tokens)
		step.Provider.Runtime.Release(probe, rctx.Context == nil || rctx.Context.Err() == nil, res.ProviderFailure, time.Now().UnixMilli())
		lastRes = res
		logs = append(logs, AttemptLog{
			StepModel: step.Model.Name, Provider: step.Provider.Name, KeyID: key.ID,
			Status: res.Status, OK: res.OK, TTFBMS: res.TTFBMS, Err: res.Err,
		})
		step.UseCount.Add(1)
		if res.OK {
			if sessionSticky {
				session := rctx.SessionID
				if session == "" {
					session = "ep:" + itoa(rctx.EndKeyID)
				}
				sticky.Set(combo.ID, session, step, stickyTTL)
			}
			return logs, res, false
		}
		switch classify(res.OK, res.Status, res.MidStream) {
		case classKeyErr:
			exclKey[key.ID] = true
		case classStepErr:
			if combo.Strategy == "fill_first" {
				// stay on this step with a different key until the pool is out
				exclPair[[2]int64{step.ID, key.ID}] = true
			} else {
				exclStep[step] = true
			}
		case classFatal:
			return logs, res, false
		}
	}
	// exhausted or no candidates
	if len(logs) > 0 {
		return logs, lastRes, true
	}
	return logs, AttemptResult{Status: 503, Err: "no available upstream",
		RetryAfterMS: rateLimitWait(plan, rctx, time.Now().UnixMilli())}, true
}

// Only report a rate limit when every candidate key is waiting on a 429.
// A busy provider or an authentication failure has no such retry time.
func rateLimitWait(plan []*state.Step, rctx *ReqCtx, now int64) int64 {
	var earliest int64
	for _, step := range plan {
		if step.Provider.EgressUnavailable() {
			continue
		}
		for _, key := range step.Keys {
			if key.Status != "active" || !rctx.pinsTo(key.ID) {
				continue
			}
			wait := key.Health.CooldownRemaining(now)
			_, _, status, _ := key.Health.CallStats()
			if wait == 0 || status != 429 {
				return 0
			}
			if earliest == 0 || wait < earliest {
				earliest = wait
			}
		}
	}
	return earliest
}

// nextStep picks the first step from the plan that has a usable key.
func nextStep(plan []*state.Step, exclStep map[*state.Step]bool,
	exclKey map[int64]bool, exclPair map[[2]int64]bool, nowMS int64, pin int64) *state.Step {
	for _, s := range plan {
		if exclStep[s] || s.Provider.EgressUnavailable() {
			continue
		}
		if s.HasKey(func(id int64) bool {
			return exclKey[id] || exclPair[[2]int64{s.ID, id}] || (pin != 0 && pin != id)
		}, nowMS) {
			return s
		}
	}
	return nil
}
