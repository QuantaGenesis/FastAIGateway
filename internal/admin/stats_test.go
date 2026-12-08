package admin

import (
	"encoding/json"
	"testing"
	"time"

	"fastgateway/internal/store"
	"fastgateway/internal/usage"
)

func TestDashboardCacheTotalsAcrossFlush(t *testing.T) {
	a, st, mux := newTestAdmin(t)
	a.Usage = usage.NewAggregator(0)
	minute := time.Now().Unix() / 60
	if err := st.UpsertUsage([]store.UsageMinute{{Minute: minute, Requests: 1, InputTokens: 200,
		OutputTokens: 50, CacheReadTokens: 70, CacheWriteTokens: 20}}); err != nil {
		t.Fatal(err)
	}
	a.Usage.Push(usage.Record{InTokens: 30, OutTokens: 5, CacheReadTokens: 10, CacheWriteTokens: 3})
	check := func() {
		t.Helper()
		rec := doReq(t, mux, "GET", "/stats?range=15m", "", true, 200)
		var result struct {
			Minutes []store.UsageRow `json:"minutes"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		var input, output, read, write int64
		for _, m := range result.Minutes {
			input += m.InputTokens
			output += m.OutputTokens
			read += m.CacheReadTokens
			write += m.CacheWriteTokens
		}
		if input != 230 || output != 55 || read != 80 || write != 23 {
			t.Fatalf("unexpected dashboard counts: %+v", result.Minutes)
		}
	}
	check()
	if err := a.Usage.Flush(time.Now().Unix()/60+1, st.UpsertUsage); err != nil {
		t.Fatal(err)
	}
	check()
}
