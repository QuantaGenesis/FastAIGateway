package usage

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"fastgateway/internal/store"
)

func TestRecentLogLimits(t *testing.T) {
	huge := strings.Repeat("界", 10000)
	a := NewAggregator(maxRecentEntries + 1)
	for i := 0; i <= maxRecentEntries; i++ {
		a.AddRecent(RecentEntry{TimeMS: int64(i), Endpoint: "client", Model: "model"})
	}
	a.AddRecent(RecentEntry{TimeMS: maxRecentEntries + 1, Endpoint: huge, Model: huge})
	rows := a.Recent()
	if len(rows) != maxRecentEntries || rows[0].TimeMS != maxRecentEntries+1 || rows[len(rows)-1].TimeMS != 2 {
		t.Fatal("expected the newest entries in reverse arrival order")
	}
	for _, label := range []string{rows[0].Endpoint, rows[0].Model} {
		if len(label) > recentLabelBytes || !utf8.ValidString(label) || !strings.HasSuffix(label, "…") {
			t.Fatalf("unexpected truncated label %q", label)
		}
	}
	if rows[1].Endpoint != "client" || rows[1].Model != "model" {
		t.Fatal("short labels changed")
	}
	off := NewAggregator(0)
	off.AddRecent(rows[0])
	if len(off.Recent()) != 0 {
		t.Fatal("recent logging is enabled at size zero")
	}
}

func TestConcurrentCountsSurviveFlushRetryAndRetention(t *testing.T) {
	a := NewAggregator(0)
	var workers sync.WaitGroup
	for range 24 {
		workers.Go(func() {
			for range 2000 {
				a.Push(Record{EndpointID: 1, ComboID: 1, ModelID: 1, InTokens: 2, OutTokens: 3, CacheReadTokens: 1, CacheWriteTokens: 1})
			}
		})
	}
	workers.Wait()
	before := time.Now().Unix()/60 + 1
	if err := a.Flush(before, func([]store.UsageMinute) error { return errors.New("busy") }); err == nil {
		t.Fatal("missing flush failure")
	}
	db := filepath.Join(t.TempDir(), "store.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.Flush(before, st.UpsertUsage); err != nil {
		t.Fatal(err)
	}
	rows, err := st.QueryUsage(0, before)
	if err != nil {
		t.Fatal(err)
	}
	var requests, read, write int64
	for _, r := range rows {
		requests += r.Requests
		read += r.CacheReadTokens
		write += r.CacheWriteTokens
	}
	if requests != 48000 || read != 48000 || write != 48000 {
		t.Fatalf("%d requests, %d cache reads, %d cache writes", requests, read, write)
	}
	if err = st.PruneUsage(before); err != nil {
		t.Fatal(err)
	}
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	totals, err := st.TokensUsedByEndpoint()
	if err != nil || totals[1] != 240000 {
		t.Fatalf("quota %v %v", totals, err)
	}
}
