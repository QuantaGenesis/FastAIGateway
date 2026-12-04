package usage

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"fastgateway/internal/store"
)

func TestConcurrentCountsSurviveFlushRetryAndRetention(t *testing.T) {
	a := NewAggregator(0)
	var workers sync.WaitGroup
	for range 24 {
		workers.Go(func() {
			for range 2000 {
				a.Push(Record{EndpointID: 1, ComboID: 1, ModelID: 1, InTokens: 2, OutTokens: 3})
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
	var requests int64
	for _, r := range rows {
		requests += r.Requests
	}
	if requests != 48000 {
		t.Fatalf("%d requests", requests)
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
