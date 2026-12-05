package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fastgateway/internal/store"
)

func TestWeightedKeyRecovery(t *testing.T) {
	h := newHarness(t)
	up, calls := stubOpenAI(t, map[string]int{"primary": 429})
	p := h.addProvider("provider", up.URL, "openai", "primary", "reserve")
	keys, err := h.st.ListProviderKeys(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.st.UpdateProviderKeyLimits(keys[0].ID, 100, 0, 0); err != nil {
		t.Fatal(err)
	}
	m := h.addModel("chat", p.ID)
	h.addCombo("combo", "chat", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("client", 0, 0, 0)
	srv := h.serve()
	r, b := h.post(srv, "/v1/chat/completions", key, `{"model":"chat","messages":[]}`)
	if r.StatusCode != 200 {
		t.Fatalf("%d %s", r.StatusCode, b)
	}
	if _, ok := calls.Load("Bearer reserve"); !ok || h.agg.Recent()[0].Attempts != 2 {
		t.Fatal("second key was skipped")
	}
	if !h.mgr.Load().Keys[keys[0].ID].Health.Cooled(time.Now().UnixMilli()) {
		t.Fatal("cooldown not visible after response")
	}
}

func TestNativeInferenceRoutes(t *testing.T) {
	for _, tc := range []struct{ path, proto, body, response string }{
		{"/v1/responses", "openai", `{"model":"public","input":[{"role":"user","content":"test"}],"reasoning":{"effort":"high"},"tools":[{"type":"web_search"}]}`, `{"object":"response","output":[],"usage":{"input_tokens":12,"output_tokens":7}}`},
		{"/v1/embeddings", "openai", `{"model":"public","input":["hi"],"encoding_format":"float"}`, `{"data":[{"embedding":[1]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`},
		{"/v1/messages/count_tokens", "anthropic", `{"model":"public","messages":[{"role":"user","content":"hi"}]}`, `{"input_tokens":9}`},
		{"/v1/messages", "anthropic", `{"model":"public","max_tokens":10000,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`, `{"type":"message","content":[{"type":"thinking","thinking":"test","signature":"abc"}],"usage":{"input_tokens":3,"cache_read_input_tokens":9,"output_tokens":7}}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			h := newHarness(t)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path || r.URL.Query().Get("beta") != "true" {
					t.Errorf("upstream URL %s", r.URL)
				}
				if tc.proto == "anthropic" && (r.Header.Get("anthropic-beta") != "test-beta" || r.Header.Get("anthropic-version") != "test-version" || r.Header.Get("x-api-key") != "test") {
					t.Error("lost native headers")
				}
				b, _ := io.ReadAll(r.Body)
				if string(b) != strings.Replace(tc.body, `"public"`, `"actual"`, 1) {
					t.Errorf("upstream body %s", b)
				}
				w.Header().Set("Request-Id", "rid")
				io.WriteString(w, tc.response)
			}))
			defer up.Close()
			opposite := "anthropic"
			if tc.proto == "anthropic" {
				opposite = "openai"
			}
			wrong := h.addProvider("other", up.URL, opposite, "wrong")
			right := h.addProvider("native", up.URL+"/v1", tc.proto, "test")
			a, b := h.addModel("wrong", wrong.ID), h.addModel("actual", right.ID)
			h.addCombo("combo", "public", "failover", store.ComboStep{ProviderID: wrong.ID, ModelID: a.ID}, store.ComboStep{ProviderID: right.ID, ModelID: b.ID})
			key := h.addEndpoint("user", 0, 0, 0)
			srv := h.serve()
			req, _ := http.NewRequest("POST", srv.URL+tc.path+"?beta=true", strings.NewReader(tc.body))
			req.Header.Set("x-api-key", key)
			req.Header.Set("anthropic-version", "test-version")
			req.Header.Set("anthropic-beta", "test-beta")
			r, err := h.client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Body.Close()
			out, _ := io.ReadAll(r.Body)
			if r.StatusCode != 200 || string(out) != tc.response || r.Header.Get("Request-Id") != "rid" {
				t.Fatalf("%d %s", r.StatusCode, out)
			}
			recent := h.agg.Recent()[0]
			if recent.Attempts != 1 {
				t.Fatalf("incompatible step charged: %+v", recent)
			}
			if tc.path == "/v1/responses" || tc.path == "/v1/messages" {
				if recent.InTokens != 12 || recent.OutTokens != 7 {
					t.Fatalf("usage %+v", recent)
				}
			}
		})
	}
}

func TestStreamingFailoverCommitBoundary(t *testing.T) {
	for _, afterContent := range []bool{false, true} {
		t.Run(fmt.Sprint(afterContent), func(t *testing.T) {
			h := newHarness(t)
			h.gw.FirstTokenTimeout = 150 * time.Millisecond
			var reserve atomic.Int64
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"id\":\"primary\",\"choices\":[{\"delta\":{\"role\":\"assistant\",\"tool_calls\":null}}]}\r\n\r\n")
				if afterContent {
					io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{}},{\"index\":1,\"delta\":{\"content\":\"partial\"}}]}\r\n\r\n")
				}
				w.(http.Flusher).Flush()
				if !afterContent {
					<-r.Context().Done()
				}
			}))
			defer primary.Close()
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reserve.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data:{\"choices\":[{\"delta\":{\"content\":\"backup\"}}]}\r\n\r\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2}}\r\n\r\ndata: [DONE]\r\n\r\n")
			}))
			defer backup.Close()
			p := h.addProvider("primary", primary.URL, "openai", "a")
			q := h.addProvider("backup", backup.URL, "openai", "b")
			a, b := h.addModel("a", p.ID), h.addModel("b", q.ID)
			h.addCombo("combo", "public", "failover", store.ComboStep{ProviderID: p.ID, ModelID: a.ID}, store.ComboStep{ProviderID: q.ID, ModelID: b.ID})
			key := h.addEndpoint("user", 0, 0, 0)
			srv := h.serve()
			r, body := h.post(srv, "/v1/chat/completions", key, `{"model":"public","stream":true,"messages":[]}`)
			if r.StatusCode != 200 {
				t.Fatalf("%d %s", r.StatusCode, body)
			}
			if afterContent {
				if reserve.Load() != 0 || !strings.Contains(body, "partial") || !strings.Contains(body, `"error"`) || strings.Contains(body, "[DONE]") {
					t.Fatal(body)
				}
			} else if reserve.Load() != 1 || strings.Contains(body, "primary") || !strings.Contains(body, "backup") || h.agg.Recent()[0].OutTokens != 2 {
				t.Fatal(body)
			}
		})
	}
}
func TestResponsesStreamNative(t *testing.T) {
	h := newHarness(t)
	frames := "event: response.created\ndata: {\"type\":\"response.created\"}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":4,\"output_tokens\":2}}}\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, frames)
	}))
	defer up.Close()
	p := h.addProvider("p", up.URL, "openai", "k")
	m := h.addModel("model", p.ID)
	h.addCombo("c", "model", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	srv := h.serve()
	r, out := h.post(srv, "/v1/responses", key, `{"model":"model","stream":true,"input":"hi"}`)
	if r.StatusCode != 200 || out != frames || h.agg.Recent()[0].InTokens != 4 {
		t.Fatal(out)
	}
}
func TestRoutingFields(t *testing.T) {
	for _, body := range []string{`{"model":"a","model":"b"}`, `{"model":"a","stream":true,"stream":false}`, `{"model":""}`} {
		if _, ok := parseRouting([]byte(body)); ok {
			t.Fatal(body)
		}
	}
	body := []byte(`{"model":"\uD83D\uDE80","extra":{"model":"keep"}}`)
	f, ok := parseRouting(body)
	if !ok || f.model != "🚀" {
		t.Fatal(f)
	}
	patched := patchModel(body, f.start, f.end, "a\"b\\c")
	if !json.Valid(patched) {
		t.Fatal(string(patched))
	}
}
