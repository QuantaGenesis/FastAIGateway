package proxy

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fastgateway/internal/route"
	"fastgateway/internal/state"
	"fastgateway/internal/store"
)

func TestResponsesUsageAcrossRetries(t *testing.T) {
	for _, afterContent := range []bool{false, true} {
		t.Run(fmt.Sprint("afterContent=", afterContent), func(t *testing.T) {
			h := newHarness(t)
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				if r.Header.Get("Authorization") == "Bearer next" {
					io.WriteString(w, "data: "+`{"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":0}}}`+"\n\n")
					return
				}
				if afterContent {
					io.WriteString(w, "data: "+`{"type":"response.output_text.delta","delta":"hello"}`+"\n\n")
				}
				io.WriteString(w, "data: "+`{"type":"response.failed","response":{"status":"failed","error":{"code":"rate_limit_exceeded","message":"try another key"},"usage":{"input_tokens":113,"input_tokens_details":{"cached_tokens":100},"output_tokens":7}}}`+"\n\n")
			}))
			defer up.Close()
			p := h.addProvider("p", up.URL, "openai", "limited", "next")
			m := h.addModel("gpt-4o", p.ID)
			free := 0.
			m.InputPrice, m.OutputPrice, m.CacheReadPrice = 2, 4, &free
			if err := h.st.UpdateModel(m); err != nil {
				t.Fatal(err)
			}
			h.addCombo("combo", "chat", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID, KeyPolicy: "ordered"})
			key := h.addEndpoint("client", 0, 1000, 1000)
			resp, wire := h.post(h.serve(), "/v1/responses", key, `{"model":"chat","input":"hi","stream":true}`)
			wantIn, wantCalls, wantStatus, wantErrors := int64(114), 2, 200, int64(0)
			if afterContent {
				wantIn, wantCalls, wantStatus, wantErrors = 113, 1, 429, 1
			}
			if resp.StatusCode != 200 || strings.Contains(wire, "response.failed") != afterContent || strings.Contains(wire, "response.completed") == afterContent {
				t.Fatal(resp.StatusCode, wire)
			}
			rs := h.agg.Recent()
			if len(rs) != 1 || rs[0].Estimated || rs[0].Attempts != wantCalls || int(calls.Load()) != wantCalls || rs[0].Status != wantStatus || rs[0].InTokens != wantIn || rs[0].OutTokens != 7 {
				t.Fatalf("recent=%+v attempts=%d", rs, calls.Load())
			}
			ep := h.mgr.Load().Endpoints[h.epID]
			if ep.QuotaUsed.Load() != wantIn+7 || ep.TPM.CanAllow(1000-wantIn-7+1) {
				t.Fatalf("quota or TPM settlement mismatch: quota=%d", ep.QuotaUsed.Load())
			}
			buckets := h.agg.LiveBuckets(0, math.MaxInt64)
			wantCost := (float64(wantIn-100)*2 + 7*4) / 1e6
			if len(buckets) != 1 || buckets[0].Requests != 1 || buckets[0].Errors != wantErrors || buckets[0].InTokens != wantIn || buckets[0].OutTokens != 7 || math.Abs(buckets[0].Cost-wantCost) > 1e-12 {
				t.Fatalf("buckets=%+v", buckets)
			}
			if buckets[0].CacheReadTokens != 100 || buckets[0].CacheWriteTokens != 0 {
				t.Fatalf("cached input across attempts: %+v", buckets[0])
			}
		})
	}
}

func TestOutputEstimateUsesUpstreamModelAndDecodedText(t *testing.T) {
	for _, tc := range []struct {
		name      string
		chunks    []string
		usage     string
		want      int64
		estimated bool
	}{
		{"single", []string{"café 你好 👩‍💻"}, "", 9, true},
		{"fragmented", []string{"c", "af", "é ", "你", "好", " ", "👩", "‍", "💻"}, "", 9, true},
		{"reported zero", []string{"content"}, "data: " + `{"usage":{"prompt_tokens":0,"completion_tokens":0},"choices":[]}` + "\n\n", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, s := range tc.chunks {
					fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", s)
				}
				io.WriteString(w, tc.usage+"data: [DONE]\n\n")
			}))
			defer up.Close()
			p := h.addProvider("p", up.URL, "openai", "key")
			m := h.addModel("gpt-4o", p.ID)
			h.addCombo("c", "alias", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
			key := h.addEndpoint("client", 0, 0, 5000)
			res, wire := h.post(h.serve(), "/v1/chat/completions", key, `{"model":"alias","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
			if res.StatusCode != 200 {
				t.Fatal(wire)
			}
			recent := h.agg.Recent()
			if len(recent) != 1 || recent[0].OutTokens != tc.want || recent[0].Estimated != tc.estimated || (recent[0].InTokens > 0) != tc.estimated {
				t.Fatalf("recent=%+v", recent)
			}
		})
	}
}

func TestNativeFallbackPreparedOnSelection(t *testing.T) {
	native := &state.Step{Provider: &state.Provider{Protocol: "openai"}, Model: &state.Model{Name: "gpt-4o"}}
	foreign := &state.Step{Provider: &state.Provider{Protocol: "anthropic"}, Model: &state.Model{Name: "claude"}}
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"compatible", `{"model":"alias","messages":[{"role":"user","content":"hi"}]}`, true},
		{"native extension", `{"model":"alias","messages":[],"custom_field":42}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ri := &reqInfo{r: httptest.NewRequest("POST", "/v1/chat/completions", nil), combo: &state.Combo{Steps: []*state.Step{native, foreign}}, clientProto: "openai", body: []byte(tc.body)}
			var g Gateway
			var rc route.ReqCtx
			if reason := g.prepareCandidates(ri, &rc); reason != "" || !rc.Prepare(native) || ri.translated != nil {
				t.Fatal("native request triggered translation", reason)
			}
			if ok := rc.Prepare(foreign); ok != tc.valid {
				t.Fatal("foreign eligibility", ok)
			}
			if tc.valid && ri.translatedFields.model != foreign.Model.Name {
				t.Fatal(string(ri.translated))
			}
			ri.combo.Steps = []*state.Step{foreign}
			ri.translated = nil
			if reason := g.prepareCandidates(ri, &route.ReqCtx{}); (reason == "") != tc.valid {
				t.Fatal("foreign-only preflight", reason)
			}
		})
	}
}

func TestUnavailableProxyPool(t *testing.T) {
	h := newHarness(t)
	upstream, calls := stubOpenAI(t, nil)
	p := h.addProvider("p", upstream.URL, "openai", "k")
	px := store.Proxy{Name: "disabled", Scheme: "http", Host: "localhost:1", URLEncrypted: []byte("http://localhost:1"), Enabled: false}
	if err := h.st.CreateProxy(&px); err != nil {
		t.Fatal(err)
	}
	p.ProxyIDs = []int64{px.ID}
	if err := h.st.UpdateProvider(p); err != nil {
		t.Fatal(err)
	}
	m := h.addModel("m", p.ID)
	h.addCombo("c", "chat", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("client", 0, 0, 0)
	selected := h.mgr.Load().Providers[p.ID]
	if c, _ := selected.PickClient(time.Now().UnixMilli()); c != nil {
		t.Fatal("disabled pool selected a direct client")
	}
	res, wire := h.post(h.serve(), "/v1/chat/completions", key, `{"model":"chat","messages":[]}`)
	if res.StatusCode != 503 {
		t.Fatal(res.StatusCode, wire)
	}
	if _, called := calls.Load("Bearer k"); called {
		t.Fatal("contacted upstream despite a disabled pool")
	}
}

func TestHTTPErrorUsageBeforeRetry(t *testing.T) {
	for _, status := range []int{200, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h := newHarness(t)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer limited" {
					w.WriteHeader(status)
					io.WriteString(w, `{"status":"failed","error":{"code":"rate_limit_exceeded","message":"retry"},"usage":{"input_tokens":3,"output_tokens":0}}`)
					return
				}
				io.WriteString(w, `{"status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":2}}`)
			}))
			defer up.Close()
			p := h.addProvider("p", up.URL, "openai", "limited", "next")
			m := h.addModel("m", p.ID)
			h.addCombo("c", "chat", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID, KeyPolicy: "ordered"})
			key := h.addEndpoint("client", 0, 0, 1000)
			res, body := h.post(h.serve(), "/v1/responses", key, `{"model":"chat","input":"hi"}`)
			r := h.agg.Recent()
			if res.StatusCode != 200 || !strings.Contains(body, "completed") || len(r) != 1 || r[0].Estimated || r[0].Attempts != 2 || r[0].InTokens != 4 || r[0].OutTokens != 2 || h.mgr.Load().Endpoints[h.epID].QuotaUsed.Load() != 6 {
				t.Fatalf("http=%d body=%s recent=%+v", res.StatusCode, body, r)
			}
		})
	}
}

func TestRequestBodyHonorsLimitAndLengthHints(t *testing.T) {
	payload := strings.Repeat("a", 65536)
	for _, hint := range []int64{-1, 1 << 13, 65536, 256 << 10} {
		for _, limit := range []int64{32768, 65536, 131072} {
			req := httptest.NewRequest("POST", "/", strings.NewReader(payload))
			req.ContentLength = hint
			got, err := readRequestBody(req, limit)
			want := payload[:min(int64(len(payload)), limit+1)]
			if err != nil || string(got) != want {
				t.Fatalf("hint=%d limit=%d: length=%d err=%v", hint, limit, len(got), err)
			}
		}
	}
}
