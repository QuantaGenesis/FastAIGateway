package admin

import (
	"encoding/json"
	"fmt"
	"testing"

	"fastgateway/internal/store"
)

func TestModelCachePriceUpdates(t *testing.T) {
	_, st, mux := newTestAdmin(t)
	p := store.Provider{Name: "p", Protocol: "openai", BaseURL: "http://example.invalid", Enabled: true}
	if err := st.CreateProvider(&p); err != nil {
		t.Fatal(err)
	}
	base := fmt.Sprintf(`"provider_id":%d,"name":"model","enabled":true,"input_price":3`, p.ID)
	res := doReq(t, mux, "POST", "/models", "{"+base+`,"cache_read_price":0,"cache_write_price":5}`, true, 200)
	var created store.Model
	if err := json.Unmarshal(res.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/models/%d", created.ID)
	for _, tc := range []struct {
		extra     string
		wantWrite *float64
	}{
		{"", created.CacheWritePrice},
		{`,"cache_write_price":null`, nil},
	} {
		doReq(t, mux, "PUT", path, "{"+base+tc.extra+"}", true, 200)
		if _, err := st.SyncProviderModels(p.ID, map[string]store.ModelMetadata{"model": {}}, false); err != nil {
			t.Fatal(err)
		}
		ms, err := st.ListProviderModels(p.ID)
		if err != nil || len(ms) != 1 || ms[0].CacheReadPrice == nil || *ms[0].CacheReadPrice != 0 || (ms[0].CacheWritePrice == nil) != (tc.wantWrite == nil) || tc.wantWrite != nil && *ms[0].CacheWritePrice != 5 {
			t.Fatalf("stored prices = %+v, err=%v", ms, err)
		}
	}
	doReq(t, mux, "PUT", path, "{"+base+`,"cache_read_price":-1}`, true, 400)
}
