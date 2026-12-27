package route

import (
	"sync/atomic"
	"testing"
	"time"

	"fastgateway/internal/health"
	"fastgateway/internal/state"
)

func mkKey(id int64) *state.Key {
	return &state.Key{
		ID: id, ProviderID: 1, Plaintext: "k", Weight: 1, Status: "active",
		Health: &health.KeyHealth{},
	}
}

func mkProvider(keys ...int64) *state.Provider {
	p := &state.Provider{ID: 1, Name: "p", BaseURL: "http://x", Protocol: "openai", Enabled: true}
	for _, id := range keys {
		p.Keys = append(p.Keys, mkKey(id))
	}
	return p
}

// mkSteps builds one step per provider; step i gets ID i+1 and its own model.
func mkSteps(providers ...*state.Provider) []*state.Step {
	var ss []*state.Step
	for i, p := range providers {
		ss = append(ss, &state.Step{
			ID:       int64(i + 1),
			Provider: p,
			Model:    &state.Model{ID: int64(i + 1), Name: "m", Provider: p, Enabled: true},
			Keys:     p.Keys,
			Weight:   1,
			Latency:  &health.MemberLatency{},
			UseCount: &atomic.Int64{},
		})
	}
	for _, s := range ss {
		s.InitPool()
	}
	return ss
}

func TestRateLimitWait(t *testing.T) {
	const now = 1000
	steps := mkSteps(mkProvider(1, 2), mkProvider(3))
	first, second := steps[0].Keys[0], steps[0].Keys[1]
	fallback := steps[1].Keys[0]
	first.Health.Apply(health.Outcome{Status: 429, RetryAfterMS: 7000}, now)
	second.Health.Apply(health.Outcome{Status: 429, RetryAfterMS: 3000}, now)
	check := func(pin, elapsed, want int64) {
		t.Helper()
		if got := rateLimitWait(steps, &ReqCtx{KeyPin: pin}, now+elapsed); got != want {
			t.Fatalf("pin %d after %dms: got %dms, want %dms", pin, elapsed, got, want)
		}
	}
	check(0, 0, 0) // fallback still available
	check(1, 500, 6500)
	fallback.Health.Apply(health.Outcome{Status: 401}, now)
	check(0, 500, 0) // mixed reasons
	fallback.Status = "disabled"
	check(0, 500, 2500)
	check(0, 3000, 0)
}

func TestFailoverStepEscalation(t *testing.T) {
	s := mkSteps(mkProvider(1), mkProvider(2))
	combo := &state.Combo{ID: 1, Strategy: "failover", MaxAttempts: 3, Steps: s}
	calls := map[int64]int{}
	logs, res, exhausted := Run(combo, &ReqCtx{}, NewStickyCache(), func(st *state.Step, k *state.Key) AttemptResult {
		calls[st.ID]++
		if st.ID == 1 {
			return AttemptResult{OK: false, Status: 500}
		}
		return AttemptResult{OK: true, Status: 200}
	})
	if exhausted || !res.OK {
		t.Fatalf("expected success, got %+v exhausted=%v", res, exhausted)
	}
	if calls[1] != 1 || calls[2] != 1 {
		t.Fatalf("expected step1 then step2, got %v", calls)
	}
	if len(logs) != 2 {
		t.Fatalf("expected 2 attempts, got %d", len(logs))
	}
}

func TestKeyErrorStaysOnStep(t *testing.T) {
	p := mkProvider(1, 2)
	s := mkSteps(p)
	combo := &state.Combo{ID: 1, Strategy: "failover", MaxAttempts: 3, Steps: s}
	keysTried := map[int64]bool{}
	_, res, exhausted := Run(combo, &ReqCtx{}, NewStickyCache(), func(st *state.Step, k *state.Key) AttemptResult {
		keysTried[k.ID] = true
		if k.ID == 1 {
			return AttemptResult{OK: false, Status: 401} // key error
		}
		return AttemptResult{OK: true, Status: 200}
	})
	if exhausted || !res.OK {
		t.Fatalf("expected success via second key, got %+v", res)
	}
	if len(keysTried) != 2 {
		t.Fatalf("expected both keys tried, got %v", keysTried)
	}
}

func TestStepKeySubsetOnlyPicksPinnedKeys(t *testing.T) {
	p := mkProvider(1, 2, 3)
	s := mkSteps(p)
	s[0].Keys = []*state.Key{p.Keys[0], p.Keys[2]} // pin keys 1 and 3 only
	s[0].InitPool()
	combo := &state.Combo{ID: 1, Strategy: "failover", MaxAttempts: 10, Steps: s}
	seen := map[int64]bool{}
	for range 20 {
		Run(combo, &ReqCtx{}, NewStickyCache(), func(st *state.Step, k *state.Key) AttemptResult {
			seen[k.ID] = true
			return AttemptResult{OK: true, Status: 200}
		})
	}
	if seen[2] {
		t.Fatal("pinned-subset step must never pick an unpinned key")
	}
	if !seen[1] || !seen[3] {
		t.Fatalf("expected both pinned keys to be used, got %v", seen)
	}
}

func TestFatalNotRetried(t *testing.T) {
	s := mkSteps(mkProvider(1, 2))
	combo := &state.Combo{ID: 1, Strategy: "failover", MaxAttempts: 3, Steps: s}
	attempts := 0
	_, res, exhausted := Run(combo, &ReqCtx{}, NewStickyCache(), func(st *state.Step, k *state.Key) AttemptResult {
		attempts++
		return AttemptResult{OK: false, Status: 400}
	})
	if exhausted {
		t.Fatal("400 must be returned as fatal, not exhaustion")
	}
	if attempts != 1 {
		t.Fatalf("fatal must not retry, attempts=%d", attempts)
	}
	if res.Status != 400 {
		t.Fatalf("expected 400 status preserved, got %d", res.Status)
	}
}

func TestMidStreamNotRetried(t *testing.T) {
	s := mkSteps(mkProvider(1))
	combo := &state.Combo{ID: 1, Strategy: "failover", MaxAttempts: 3, Steps: s}
	attempts := 0
	_, _, exhausted := Run(combo, &ReqCtx{}, NewStickyCache(), func(st *state.Step, k *state.Key) AttemptResult {
		attempts++
		return AttemptResult{OK: false, Status: 200, MidStream: true}
	})
	if exhausted {
		t.Fatal("mid-stream failure must be fatal, not exhaustion")
	}
	if attempts != 1 {
		t.Fatalf("mid-stream failure must not retry, attempts=%d", attempts)
	}
}

func TestFillFirstExhaustsKeysBeforeStep(t *testing.T) {
	s := mkSteps(mkProvider(1, 2, 3), mkProvider(4))
	combo := &state.Combo{ID: 1, Strategy: "fill_first", MaxAttempts: 10, Steps: s}
	var seq []int64
	_, res, _ := Run(combo, &ReqCtx{}, NewStickyCache(), func(st *state.Step, k *state.Key) AttemptResult {
		seq = append(seq, st.ID*100+k.ID)
		if st.ID == 1 {
			return AttemptResult{OK: false, Status: 500} // step error
		}
		return AttemptResult{OK: true, Status: 200}
	})
	if !res.OK {
		t.Fatalf("expected success, got %+v", res)
	}
	want := []int64{101, 102, 103, 204}
	if len(seq) != len(want) {
		t.Fatalf("fill_first must try all keys of step1 first, got %v want %v", seq, want)
	}
	for i := range want {
		if seq[i] != want[i] {
			t.Fatalf("fill_first order got %v want %v", seq, want)
		}
	}
}

func TestRoundRobinRotates(t *testing.T) {
	s := mkSteps(mkProvider(1), mkProvider(2), mkProvider(3))
	combo := &state.Combo{ID: 1, Strategy: "round_robin", MaxAttempts: 1, Steps: s}
	sticky := NewStickyCache()
	firsts := map[int64]bool{}
	for range 30 {
		Run(combo, &ReqCtx{}, sticky, func(st *state.Step, k *state.Key) AttemptResult {
			firsts[st.ID] = true
			return AttemptResult{OK: true, Status: 200}
		})
	}
	if len(firsts) != 3 {
		t.Fatalf("round_robin should hit all steps, hit %v", firsts)
	}
}

func TestRandomHitsAllSteps(t *testing.T) {
	s := mkSteps(mkProvider(1), mkProvider(2), mkProvider(3), mkProvider(5))
	combo := &state.Combo{ID: 1, Strategy: "random", MaxAttempts: 1, Steps: s}
	sticky := NewStickyCache()
	firsts := map[int64]bool{}
	for range 100 {
		Run(combo, &ReqCtx{}, sticky, func(st *state.Step, k *state.Key) AttemptResult {
			firsts[st.ID] = true
			return AttemptResult{OK: true, Status: 200}
		})
	}
	if len(firsts) != 4 {
		t.Fatalf("random should eventually hit all steps, hit %v", firsts)
	}
}

func TestLeastUsedPrefersLeastUsedStep(t *testing.T) {
	s := mkSteps(mkProvider(1), mkProvider(2))
	combo := &state.Combo{ID: 1, Strategy: "least_used", MaxAttempts: 1, Steps: s}
	sticky := NewStickyCache()
	s[0].UseCount.Store(100)
	picked := map[int64]int{}
	for range 50 {
		Run(combo, &ReqCtx{}, sticky, func(st *state.Step, k *state.Key) AttemptResult {
			picked[st.ID]++
			return AttemptResult{OK: true, Status: 200}
		})
	}
	if picked[1] != 0 {
		t.Fatalf("least_used must avoid the heavily-used step, got %v", picked)
	}
	if picked[2] != 50 {
		t.Fatalf("all requests should go to the fresh step, got %v", picked)
	}
}

func TestLatencyP2CAdapts(t *testing.T) {
	s := mkSteps(mkProvider(1), mkProvider(2))
	s[0].Latency.Update(2000) // slow
	s[1].Latency.Update(10)   // fast
	combo := &state.Combo{ID: 1, Strategy: "latency", MaxAttempts: 1, Steps: s}
	sticky := NewStickyCache()
	firsts := map[int64]int{}
	for range 100 {
		Run(combo, &ReqCtx{}, sticky, func(st *state.Step, k *state.Key) AttemptResult {
			firsts[st.ID]++
			return AttemptResult{OK: true, Status: 200}
		})
	}
	// p2c samples two steps per request; with one slow and one fast step the
	// fast one always wins the sample, so it must take all first-picks.
	if firsts[2] != 100 {
		t.Fatalf("latency p2c should prefer the fast step, got %v", firsts)
	}
}

func TestCostPrefersCheapModel(t *testing.T) {
	s := mkSteps(mkProvider(1), mkProvider(2))
	s[0].Model.InputPrice = 15
	s[1].Model.InputPrice = 1
	combo := &state.Combo{ID: 1, Strategy: "cost", MaxAttempts: 1, Steps: s}
	_, res, _ := Run(combo, &ReqCtx{}, NewStickyCache(), func(st *state.Step, k *state.Key) AttemptResult {
		if st.ID != 2 {
			t.Fatalf("cost should pick the cheap step, picked %d", st.ID)
		}
		return AttemptResult{OK: true, Status: 200}
	})
	if !res.OK {
		t.Fatalf("expected success, got %+v", res)
	}
}

func TestWeightedDistribution(t *testing.T) {
	// step weights 1:9 -> ~90% to step 2
	s := mkSteps(mkProvider(1), mkProvider(2))
	s[1].Weight = 9
	combo := &state.Combo{ID: 1, Strategy: "weighted", MaxAttempts: 1, Steps: s}
	sticky := NewStickyCache()
	counts := map[int64]int{}
	n := 5000
	for range n {
		Run(combo, &ReqCtx{}, sticky, func(st *state.Step, k *state.Key) AttemptResult {
			counts[st.ID]++
			return AttemptResult{OK: true, Status: 200}
		})
	}
	frac := float64(counts[2]) / float64(n)
	if frac < 0.82 || frac > 0.98 {
		t.Fatalf("weighted 9:1 expected ~0.9, got %f (%v)", frac, counts)
	}
}

func TestStickyAffinity(t *testing.T) {
	s := mkSteps(mkProvider(1), mkProvider(2))
	combo := &state.Combo{ID: 1, Strategy: "sticky", MaxAttempts: 1, StickyTTL: 600, Steps: s}
	sticky := NewStickyCache()
	var first int64
	Run(combo, &ReqCtx{SessionID: "s1"}, sticky, func(st *state.Step, k *state.Key) AttemptResult {
		first = st.ID
		return AttemptResult{OK: true, Status: 200}
	})
	for range 20 {
		var got int64
		Run(combo, &ReqCtx{SessionID: "s1"}, sticky, func(st *state.Step, k *state.Key) AttemptResult {
			got = st.ID
			return AttemptResult{OK: true, Status: 200}
		})
		if got != first {
			t.Fatalf("sticky session should pin step %d, got %d", first, got)
		}
	}
}

func TestStickyFallsBackWhenPinnedStepUnhealthy(t *testing.T) {
	s := mkSteps(mkProvider(1), mkProvider(2))
	combo := &state.Combo{ID: 1, Strategy: "sticky", MaxAttempts: 1, StickyTTL: 600, Steps: s}
	sticky := NewStickyCache()
	Run(combo, &ReqCtx{SessionID: "s1"}, sticky, func(st *state.Step, k *state.Key) AttemptResult {
		return AttemptResult{OK: true, Status: 200}
	})
	// cool the pinned step's key; Run must fall through to the next step
	s[0].Keys[0].Health.Cooldown(60_000, time.Now().UnixMilli())
	gotPinned := true
	Run(combo, &ReqCtx{SessionID: "s1"}, sticky, func(st *state.Step, k *state.Key) AttemptResult {
		gotPinned = st.ID == 1
		return AttemptResult{OK: true, Status: 200}
	})
	if gotPinned {
		t.Fatal("sticky must fall back when the pinned step has no usable keys")
	}
}

func TestCooldownSkipsStep(t *testing.T) {
	s := mkSteps(mkProvider(1), mkProvider(2))
	// cool the only key of step 1
	s[0].Keys[0].Health.Cooldown(60_000, time.Now().UnixMilli())
	combo := &state.Combo{ID: 1, Strategy: "failover", MaxAttempts: 3, Steps: s}
	_, res, _ := Run(combo, &ReqCtx{}, NewStickyCache(), func(st *state.Step, k *state.Key) AttemptResult {
		if st.ID == 1 {
			t.Fatal("cooled step must not be picked")
		}
		return AttemptResult{OK: true, Status: 200}
	})
	if !res.OK {
		t.Fatalf("expected success via step2, got %+v", res)
	}
}

func TestExhaustionReportsLast(t *testing.T) {
	s := mkSteps(mkProvider(1))
	combo := &state.Combo{ID: 1, Strategy: "failover", MaxAttempts: 2, Steps: s}
	_, res, exhausted := Run(combo, &ReqCtx{}, NewStickyCache(), func(st *state.Step, k *state.Key) AttemptResult {
		return AttemptResult{OK: false, Status: 500}
	})
	if !exhausted {
		t.Fatal("expected exhaustion")
	}
	if res.Status != 500 {
		t.Fatalf("expected last status 500, got %d", res.Status)
	}
}

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		{"gpt-4o", "gpt-4o", true},
		{"gpt-4o", "gpt-4", false},
		{"gpt-*", "gpt-4o-mini", true},
		{"gpt-*", "claude-3", false},
		{"*", "anything", true},
		{"*-mini", "gpt-4o-mini", true},
		{"*-mini", "gpt-4o", false},
		{"g-*-4*x", "g-a-4b-x", true},
		{"g-*-4*x", "g-x-5b-x", false},
		{"", "", true},
		{"", "x", false},
	}
	for _, c := range cases {
		combo := &state.Combo{Serves: c.pattern}
		if got := combo.Matches(c.name); got != c.want {
			t.Errorf("matchGlob(%q, %q) = %v, want %v", c.pattern, c.name, got, c.want)
		}
	}
}

func BenchmarkOrderFailover(b *testing.B) {
	s := mkSteps(mkProvider(1), mkProvider(2), mkProvider(3))
	combo := &state.Combo{ID: 1, Strategy: "failover", MaxAttempts: 1, Steps: s}
	rctx := &ReqCtx{}
	sticky := NewStickyCache()
	b.ReportAllocs()
	for b.Loop() {
		Order(combo, combo.Steps, rctx, sticky)
	}
}

func BenchmarkRunSingleAttempt(b *testing.B) {
	s := mkSteps(mkProvider(1))
	combo := &state.Combo{ID: 1, Strategy: "failover", MaxAttempts: 1, Steps: s}
	rctx := &ReqCtx{}
	sticky := NewStickyCache()
	b.ReportAllocs()
	for b.Loop() {
		Run(combo, rctx, sticky, func(st *state.Step, k *state.Key) AttemptResult {
			return AttemptResult{OK: true, Status: 200}
		})
	}
}

func TestTiersRotateAndOrderedPoolFailsOver(t *testing.T) {
	steps := mkSteps(mkProvider(1, 2), mkProvider(3), mkProvider(4), mkProvider(5))
	steps[0].KeyPolicy = "ordered"
	steps[2].Tier = 1
	steps[3].Tier = 1
	c := &state.Combo{Steps: steps, Strategy: "round_robin", MaxAttempts: 4}
	cache := NewStickyCache()
	for i := range 6 {
		preview := Order(c, steps, &ReqCtx{Preview: true}, cache)
		plan := Order(c, steps, &ReqCtx{}, cache)
		if plan[0] != steps[i%2] || plan[0] != preview[0] || plan[2] != steps[2+i%2] {
			t.Fatal("tier order or cursor")
		}
	}
	c.Strategy = "failover"
	logs, res, _ := Run(c, &ReqCtx{}, cache, func(st *state.Step, k *state.Key) AttemptResult {
		if k.ID == 1 {
			return AttemptResult{Status: 429}
		}
		return AttemptResult{OK: k.ID == 2, Status: 200}
	})
	if !res.OK || len(logs) != 2 || logs[0].KeyID != 1 || logs[1].KeyID != 2 {
		t.Fatal(logs)
	}
}

func TestKeyPinRestrictsAttempts(t *testing.T) {
	p := mkProvider(1, 2, 3)
	s := mkSteps(p)
	combo := &state.Combo{ID: 1, Strategy: "failover", MaxAttempts: 10, Steps: s}
	// pin key 2: every attempt must use it, and rotating cursors must not
	// leak another key even across many runs
	for range 20 {
		var got int64
		logs, res, _ := Run(combo, &ReqCtx{KeyPin: 2}, NewStickyCache(), func(st *state.Step, k *state.Key) AttemptResult {
			got = k.ID
			return AttemptResult{OK: true, Status: 200}
		})
		if !res.OK || got != 2 {
			t.Fatalf("key pin must force key 2, got %d (res %+v)", got, res)
		}
		if len(logs) != 1 || logs[0].KeyID != 2 {
			t.Fatalf("unexpected attempt log %+v", logs)
		}
	}
}

func TestKeyPinSkipsStepsWithoutTheKey(t *testing.T) {
	s := mkSteps(mkProvider(1), mkProvider(2))
	combo := &state.Combo{ID: 1, Strategy: "failover", MaxAttempts: 3, Steps: s}
	var picked *state.Step
	_, res, _ := Run(combo, &ReqCtx{KeyPin: 2}, NewStickyCache(), func(st *state.Step, k *state.Key) AttemptResult {
		picked = st
		return AttemptResult{OK: true, Status: 200}
	})
	if !res.OK {
		t.Fatalf("expected success via step 2, got %+v", res)
	}
	if picked == nil || picked.ID != 2 {
		t.Fatalf("pin to key 2 must skip step 1, picked %+v", picked)
	}
}

func TestKeyPinUnknownKeyExhausts(t *testing.T) {
	s := mkSteps(mkProvider(1, 2))
	combo := &state.Combo{ID: 1, Strategy: "failover", MaxAttempts: 3, Steps: s}
	attempts := 0
	_, res, exhausted := Run(combo, &ReqCtx{KeyPin: 99}, NewStickyCache(), func(st *state.Step, k *state.Key) AttemptResult {
		attempts++
		return AttemptResult{OK: true, Status: 200}
	})
	if !exhausted || attempts != 0 {
		t.Fatalf("pin to a key outside every pool must exhaust without attempts, got %d attempts", attempts)
	}
	if res.Status != 503 {
		t.Fatalf("expected 503 no available upstream, got %+v", res)
	}
}
