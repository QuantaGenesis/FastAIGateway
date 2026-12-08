package proxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fastgateway/internal/route"
	"fastgateway/internal/state"
	"fastgateway/internal/store"
)

// A configured fallback should cost the same regardless of the prompt size.
func BenchmarkPrepareMixedRoute(b *testing.B) {
	body := []byte(`{"model":"chat","messages":[{"role":"user","content":"` + strings.Repeat("x", 65536) + `"}]}`)
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	native := &state.Step{Provider: &state.Provider{Protocol: "openai"}, Model: &state.Model{Name: "gpt-4o"}}
	combo := &state.Combo{Steps: []*state.Step{native, {Provider: &state.Provider{Protocol: "anthropic"}, Model: &state.Model{Name: "claude"}}}}
	g := Gateway{}
	b.ReportAllocs()
	for b.Loop() {
		ri := reqInfo{clientProto: "openai", combo: combo, r: req, body: body}
		var rc route.ReqCtx
		if reason := g.prepareCandidates(&ri, &rc); reason != "" || !rc.Prepare(native) {
			b.Fatal(reason)
		}
	}
}

type benchmarkWriter struct{ http.ResponseWriter }

// Exercise the public handler, including upstream I/O and usage accounting.
func BenchmarkGatewayCachedCompletion(b *testing.B) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1000,"prompt_tokens_details":{"cached_tokens":900},"completion_tokens":10}}`)
	}))
	b.Cleanup(up.Close)
	h := newHarness(b)
	p := h.addProvider("bench", up.URL, "openai", "upstream")
	m := h.addModel("model", p.ID)
	h.addCombo("bench", "chat", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("client", 0, 0, 0)
	mux := http.NewServeMux()
	h.gw.Register(mux)
	b.ReportAllocs()
	for b.Loop() {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"chat","messages":[]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatal(w.Code, w.Body.String())
		}
	}
}

func (w benchmarkWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w benchmarkWriter) Flush()                      {}

func BenchmarkForwardNativeStream256(b *testing.B) {
	const event = "data: " + `{"id":"chatcmpl-Bq9xK2LmNpQrStUvWxYz","object":"chat.completion.chunk","created":1742914380,"model":"gpt-4o-2024-11-20","choices":[{"index":0,"delta":{"content":" incrementally streamed token"},"finish_reason":null}]}` + "\n\n"
	wire := []byte(": keep-alive\n\n" + strings.Repeat(event, 256) + "data: " + `{"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":768}}` + "\n\ndata: [DONE]\n\n")
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	w := benchmarkWriter{httptest.NewRecorder()}
	h := http.Header{"Content-Type": {"text/event-stream"}}
	b.ReportAllocs()
	for b.Loop() {
		ri := reqInfo{clientProto: "openai", stream: true, upstreamModel: "gpt-4o", r: req, w: w}
		resp := http.Response{Body: io.NopCloser(bytes.NewReader(wire)), StatusCode: 200, Header: h}
		if _, _, err := forwardStream(&ri, "openai", &resp, time.Now(), nil, &route.AttemptResult{}); err != nil {
			b.Fatal(err)
		}
	}
}
