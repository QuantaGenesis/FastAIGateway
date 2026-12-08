// Package usage aggregates completed requests in memory for batched persistence.
package usage

import (
	"sync"
	"time"
	"unicode/utf8"

	"fastgateway/internal/store"
)

// Record is one completed request, pushed by the proxy after it returns.
type Record struct {
	EndpointID       int64
	ComboID          int64
	ModelID          int64
	TokensOnly       bool // reported usage from an attempt retried before delivery
	Err              bool
	InTokens         int64
	OutTokens        int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	Cost             float64
}

// RecentEntry is one entry of the in-memory recent-request log.
type RecentEntry struct {
	TimeMS    int64  `json:"time_ms"`
	Endpoint  string `json:"endpoint"`
	Model     string `json:"model"`
	Status    int    `json:"status"`
	Attempts  int    `json:"attempts"`
	InTokens  int64  `json:"input_tokens"`
	OutTokens int64  `json:"output_tokens"`
	TTFBMS    int64  `json:"ttfb_ms"`
	Stream    bool   `json:"stream"`
	Estimated bool   `json:"estimated,omitempty"`
}

const maxRecentEntries = 10_000
const recentLabelBytes = 256

// Copy only an oversized label's prefix so the log cannot retain its backing string.
func recentLabel(s string) string {
	if len(s) <= recentLabelBytes {
		return s
	}
	end := recentLabelBytes - len("…")
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "…"
}

type Aggregator struct {
	flushMu     sync.RWMutex
	recentNext  int
	mu          sync.Mutex                         // guards buckets
	buckets     map[int64]map[bucketKey]*bucketAgg // minute -> key -> agg
	minuteOrder []int64
	recentMu    sync.Mutex
	recent      []RecentEntry
	recentMax   int
}

type bucketKey struct{ endpoint, combo, model int64 }

type bucketAgg struct {
	requests, errors, inTok, outTok int64
	cacheRead, cacheWrite           int64
	cost                            float64
}

func NewAggregator(recentMax int) *Aggregator {
	a := &Aggregator{
		buckets:   map[int64]map[bucketKey]*bucketAgg{},
		recentMax: min(recentMax, maxRecentEntries),
	}
	return a
}

// Flush persists a batch. Failed transactions return their counts to the live buckets.
func (a *Aggregator) Flush(before int64, persist func([]store.UsageMinute) error) error {
	a.flushMu.Lock()
	defer a.flushMu.Unlock()
	rows := a.takeClosedMinutes(before)
	if len(rows) == 0 {
		return nil
	}
	if err := persist(rows); err != nil {
		a.restoreMinutes(rows)
		return err
	}
	return nil
}

// restoreMinutes puts rows back if the flusher is backed up (rare; keeps
// accounting correct rather than dropping).
func (a *Aggregator) restoreMinutes(rows []store.UsageMinute) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range rows {
		m := a.buckets[r.Minute]
		if m == nil {
			m = map[bucketKey]*bucketAgg{}
			a.buckets[r.Minute] = m
			a.minuteOrder = append(a.minuteOrder, r.Minute)
		}
		k := bucketKey{r.EndpointID, r.ComboID, r.ModelID}
		b := m[k]
		if b == nil {
			b = &bucketAgg{}
			m[k] = b
		}
		b.requests += r.Requests
		b.errors += r.Errors
		b.inTok += r.InputTokens
		b.outTok += r.OutputTokens
		b.cacheRead += r.CacheReadTokens
		b.cacheWrite += r.CacheWriteTokens
		b.cost += r.Cost
	}
}

func (a *Aggregator) Push(r Record) {
	minute := time.Now().Unix() / 60
	a.mu.Lock()
	defer a.mu.Unlock()
	m := a.buckets[minute]
	if m == nil {
		m = map[bucketKey]*bucketAgg{}
		a.buckets[minute] = m
		a.minuteOrder = append(a.minuteOrder, minute)
	}
	k := bucketKey{r.EndpointID, r.ComboID, r.ModelID}
	b := m[k]
	if b == nil {
		b = &bucketAgg{}
		m[k] = b
	}
	if !r.TokensOnly {
		b.requests++
	}
	if r.Err {
		b.errors++
	}
	b.inTok += r.InTokens
	b.outTok += r.OutTokens
	b.cacheRead += r.CacheReadTokens
	b.cacheWrite += r.CacheWriteTokens
	b.cost += r.Cost
}

// takeClosedMinutes moves all fully-closed minutes' buckets into flush rows.
func (a *Aggregator) takeClosedMinutes(curMinute int64) []store.UsageMinute {
	a.mu.Lock()
	defer a.mu.Unlock()
	var rows []store.UsageMinute
	var keepOrder []int64
	for _, min := range a.minuteOrder {
		if min >= curMinute {
			keepOrder = append(keepOrder, min)
			continue
		}
		for k, b := range a.buckets[min] {
			rows = append(rows, store.UsageMinute{
				Minute: min, EndpointID: k.endpoint, ComboID: k.combo, ModelID: k.model,
				Requests: b.requests, Errors: b.errors, InputTokens: b.inTok, OutputTokens: b.outTok,
				CacheReadTokens: b.cacheRead, CacheWriteTokens: b.cacheWrite, Cost: b.cost,
			})
		}
		delete(a.buckets, min)
	}
	a.minuteOrder = keepOrder
	return rows
}

// AddRecent appends to the in-memory recent log (bounded).
func (a *Aggregator) AddRecent(e RecentEntry) {
	if a.recentMax <= 0 {
		return
	}
	e.Endpoint = recentLabel(e.Endpoint)
	e.Model = recentLabel(e.Model)
	a.recentMu.Lock()
	defer a.recentMu.Unlock()
	if len(a.recent) < a.recentMax {
		a.recent = append(a.recent, e)
	} else {
		a.recent[a.recentNext] = e
	}
	a.recentNext = (a.recentNext + 1) % a.recentMax
}

func (a *Aggregator) Recent() []RecentEntry {
	a.recentMu.Lock()
	defer a.recentMu.Unlock()
	out := make([]RecentEntry, len(a.recent))
	for i := range out {
		out[i] = a.recent[(a.recentNext-1-i+len(out))%len(out)]
	}
	return out
}

// LiveMinutes returns per-minute aggregates for in-memory minutes.
type LiveMinuteRow = store.UsageRow

func (a *Aggregator) LiveMinutes(from, to int64) []LiveMinuteRow {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []LiveMinuteRow
	for _, min := range a.minuteOrder {
		if min < from || min > to {
			continue
		}
		agg := LiveMinuteRow{Minute: min}
		for _, b := range a.buckets[min] {
			agg.Requests += b.requests
			agg.Errors += b.errors
			agg.InputTokens += b.inTok
			agg.OutputTokens += b.outTok
			agg.CacheReadTokens += b.cacheRead
			agg.CacheWriteTokens += b.cacheWrite
			agg.Cost += b.cost
		}
		out = append(out, agg)
	}
	return out
}

// DimAgg is one in-memory usage bucket keyed by endpoint/combo/model.
type DimAgg struct {
	Minute           int64
	EndpointID       int64
	ComboID          int64
	ModelID          int64
	Requests         int64
	Errors           int64
	InTokens         int64
	OutTokens        int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	Cost             float64
}

// LiveBuckets returns the still-unflushed per-dimension buckets so the admin
// stats view can merge them with the flushed SQLite rows (same invariant as
// LiveMinutes: a minute appears either in memory or in SQLite, never both).
func (a *Aggregator) LiveBuckets(from, to int64) []DimAgg {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []DimAgg
	for _, min := range a.minuteOrder {
		if min < from || min > to {
			continue
		}
		for k, b := range a.buckets[min] {
			out = append(out, DimAgg{Minute: min, EndpointID: k.endpoint, ComboID: k.combo, ModelID: k.model,
				Requests: b.requests, Errors: b.errors, InTokens: b.inTok, OutTokens: b.outTok,
				CacheReadTokens: b.cacheRead, CacheWriteTokens: b.cacheWrite, Cost: b.cost})
		}
	}
	return out
}

// ReadStats keeps a closed-minute flush from moving data between SQLite and
// memory while the dashboard reads both sources.
func (a *Aggregator) ReadStats(read func()) { a.flushMu.RLock(); defer a.flushMu.RUnlock(); read() }
