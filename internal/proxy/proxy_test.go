package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fastgateway/internal/crypto"
	"fastgateway/internal/route"
	"fastgateway/internal/state"
	"fastgateway/internal/store"
	"fastgateway/internal/usage"
)

// harness wires a full gateway against temp SQLite and lets tests register
// stub upstreams.
type harness struct {
	t           testing.TB
	st          *store.Store
	mgr         *state.Manager
	agg         *usage.Aggregator
	gw          *Gateway
	client      *http.Client
	endpointKey string
	epID        int64
}

func newHarness(t testing.TB) *harness {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	mgr := state.NewManager()
	agg := usage.NewAggregator(100)
	h := &harness{t: t, st: st, mgr: mgr, agg: agg,
		gw: &Gateway{
			State: mgr, Sticky: route.NewStickyCache(), Usage: agg,
			BodyLimit: 1 << 20, MaxInflight: 100, EpMaxInflight: 100,
		},
		client: &http.Client{Timeout: 20 * time.Second},
	}
	if err := h.rebuild(); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) rebuild() error {
	return h.mgr.Build(h.st, func(b []byte) (string, error) {
		return string(b), nil
	})
}

// addProvider registers a provider + one key per secret.
func (h *harness) addProvider(name, baseURL, protocol string, secrets ...string) *store.Provider {
	p := &store.Provider{Name: name, BaseURL: baseURL, Protocol: protocol, Enabled: true}
	if err := h.st.CreateProvider(p); err != nil {
		h.t.Fatal(err)
	}
	type e = store.KeyEntry
	entries := make([]e, 0, len(secrets))
	for _, s := range secrets {
		entries = append(entries, e{Enc: []byte(s), Weight: 1})
	}
	if _, err := h.st.CreateProviderKeys(p.ID, entries); err != nil {
		h.t.Fatal(err)
	}
	return p
}

// addModel adds a catalog entry (upstream model name) for a provider.
func (h *harness) addModel(name string, providerID int64) *store.Model {
	m := &store.Model{Name: name, ProviderID: providerID, Enabled: true}
	if err := h.st.CreateModel(m); err != nil {
		h.t.Fatal(err)
	}
	return m
}

func (h *harness) addCombo(name, serves, strategy string, steps ...store.ComboStep) *store.Combo {
	for i := range steps {
		steps[i].Position = i
		if steps[i].Weight <= 0 {
			steps[i].Weight = 1
		}
	}
	c := &store.Combo{Name: name, Serves: serves, Strategy: strategy, MaxAttempts: 3, Enabled: true, Steps: steps}
	if err := h.st.CreateCombo(c); err != nil {
		h.t.Fatal(err)
	}
	return c
}

func (h *harness) addEndpoint(name string, rpm, tpm, quota int64) string {
	raw, err := crypto.GenEndpointKey()
	if err != nil {
		h.t.Fatal(err)
	}
	e := &store.EndpointKey{Name: name, KeyHash: crypto.HashKey(raw), KeyPrefix: raw[:8],
		RPMLimit: int(rpm), TPMLimit: int(tpm), QuotaTokens: quota, Enabled: true}
	if err := h.st.CreateEndpointKey(e); err != nil {
		h.t.Fatal(err)
	}
	h.endpointKey = raw
	h.epID = e.ID
	if err := h.rebuild(); err != nil {
		h.t.Fatal(err)
	}
	return raw
}

// serve mounts the gateway on a test server.
func (h *harness) serve() *httptest.Server {
	mux := http.NewServeMux()
	h.gw.Register(mux)
	srv := httptest.NewServer(mux)
	h.t.Cleanup(srv.Close)
	return srv
}

func (h *harness) post(srv *httptest.Server, path, key, body string) (*http.Response, string) {
	req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

// ---------- stub upstreams ----------

// stubOpenAI answers like an OpenAI-compatible server; records the
// Authorization header of each request. perKey maps key -> status override.
func stubOpenAI(t *testing.T, perKey map[string]int) (*httptest.Server, *sync.Map) {
	var calls sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		calls.Store(auth, time.Now())
		var body struct{ Model string }
		json.NewDecoder(r.Body).Decode(&body)
		if status, ok := perKey[strings.TrimPrefix(auth, "Bearer ")]; ok {
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"error":{"message":"stub rejection"}}`)
			return
		}
		resp := map[string]any{
			"id": "chatcmpl-stub", "object": "chat.completion", "model": body.Model,
			"choices": []any{map[string]any{"index": 0,
				"message":       map[string]any{"role": "assistant", "content": "hello from " + body.Model},
				"finish_reason": "stop"}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func stubOpenAIStream(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprintf(w, "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"%s\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n", body.Model)
		fl.Flush()
		fmt.Fprintf(w, "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"%s\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"world\"}}]}\n\n", body.Model)
		fl.Flush()
		fmt.Fprintf(w, "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"%s\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":2,\"total_tokens\":9}}\n\n", body.Model)
		fl.Flush()
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

func stubAnthropic(t *testing.T, stream bool) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") == "" {
			w.WriteHeader(401)
			return
		}
		var body struct {
			Model     string
			Stream    bool
			MaxTokens int
		}
		json.NewDecoder(r.Body).Decode(&body)
		if !stream || !body.Stream {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"id": "msg_stub", "type": "message", "role": "assistant",
				"content": []any{map[string]string{"type": "text", "text": "hi"}},
				"model":   body.Model, "stop_reason": "end_turn",
				"usage": map[string]int{"input_tokens": 12, "output_tokens": 3},
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":12,\"output_tokens\":0}}}\n\n")
		fl.Flush()
		io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fl.Flush()
		io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"bonjour\"}}\n\n")
		fl.Flush()
		io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fl.Flush()
		io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n")
		fl.Flush()
		io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// ---------- tests ----------

func TestPassthroughAndModelRename(t *testing.T) {
	h := newHarness(t)
	srv, _ := stubOpenAI(t, nil)
	p := h.addProvider("stub", srv.URL, "openai", "k1")
	h.addModel("real-upstream-model", p.ID)
	// public name comes from the combo's serves, not the catalog
	h.addCombo("c", "pub-model", "failover", store.ComboStep{ProviderID: p.ID, ModelID: 1})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"pub-model","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var r struct {
		Model string `json:"model"`
	}
	json.Unmarshal([]byte(body), &r)
	if r.Model != "real-upstream-model" {
		t.Fatalf("upstream must see the catalog name, got %q", r.Model)
	}
	live := h.agg.LiveMinutes(0, time.Now().Unix()/60+1)
	if len(live) != 1 || live[0].Requests != 1 {
		t.Fatalf("usage not recorded: %+v", live)
	}
	if live[0].InputTokens != 10 || live[0].OutputTokens != 5 {
		t.Fatalf("usage tokens not captured: %+v", live[0])
	}
}

func TestSameModelNameOnTwoProviders(t *testing.T) {
	// v1 rejected this with "UNIQUE constraint failed: models.public_name";
	// v2 must allow the same upstream name on two providers and fail over
	// between them.
	h := newHarness(t)
	srvOK, _ := stubOpenAI(t, nil)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		io.WriteString(w, `{"error":"down"}`)
	}))
	t.Cleanup(failing.Close)
	pA := h.addProvider("A", failing.URL, "openai", "a1")
	pB := h.addProvider("B", srvOK.URL, "openai", "b1")
	mA := h.addModel("shared-model", pA.ID)
	mB := h.addModel("shared-model", pB.ID)
	h.addCombo("c", "shared-model", "failover",
		store.ComboStep{ProviderID: pA.ID, ModelID: mA.ID},
		store.ComboStep{ProviderID: pB.ID, ModelID: mB.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"shared-model","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("expected failover to B, got %d: %s", resp.StatusCode, body)
	}
}

func TestFailoverAcrossProviders(t *testing.T) {
	h := newHarness(t)
	srvB, _ := stubOpenAI(t, nil)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		io.WriteString(w, `{"error":"down"}`)
	}))
	t.Cleanup(failing.Close)
	pA := h.addProvider("A", failing.URL, "openai", "a1")
	pB := h.addProvider("B", srvB.URL, "openai", "b1")
	mA := h.addModel("uA", pA.ID)
	mB := h.addModel("uB", pB.ID)
	h.addCombo("c", "svc", "failover",
		store.ComboStep{ProviderID: pA.ID, ModelID: mA.ID},
		store.ComboStep{ProviderID: pB.ID, ModelID: mB.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("expected failover to B, got %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "uB") {
		t.Fatalf("expected response from B, got %s", body)
	}
}

func TestStepKeySubsetOnlyUsesPinnedKeys(t *testing.T) {
	h := newHarness(t)
	srv, calls := stubOpenAI(t, nil)
	p := h.addProvider("stub", srv.URL, "openai", "ka", "kb", "kc")
	m := h.addModel("u", p.ID)
	// pin only keys 1 and 2 (ids are 1-based per insertion order)
	h.addCombo("c", "m", "round_robin",
		store.ComboStep{ProviderID: p.ID, ModelID: m.ID, KeyIDs: []int64{1, 2}})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	for range 10 {
		resp, body := h.post(gs, "/v1/chat/completions", key,
			`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d: %s", resp.StatusCode, body)
		}
	}
	sawKC := false
	calls.Range(func(k, v any) bool {
		if k.(string) == "Bearer kc" {
			sawKC = true
		}
		return true
	})
	if sawKC {
		t.Fatal("unpinned key kc must never be used by the step")
	}
}

func TestPatternServesRoutes(t *testing.T) {
	h := newHarness(t)
	srv, _ := stubOpenAI(t, nil)
	p := h.addProvider("stub", srv.URL, "openai", "k")
	m := h.addModel("u", p.ID)
	h.addCombo("c", "gpt-*", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("pattern combo should serve gpt-4o-mini, got %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "hello from u") {
		t.Fatalf("expected upstream model u, got %s", body)
	}
}

func TestModelsEndpointListsServedNames(t *testing.T) {
	h := newHarness(t)
	srv, _ := stubOpenAI(t, nil)
	p := h.addProvider("stub", srv.URL, "openai", "k")
	m := h.addModel("u", p.ID)
	h.addCombo("c", "pub-a", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	req, _ := http.NewRequest(http.MethodGet, gs.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var r struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	json.Unmarshal(b, &r)
	if len(r.Data) != 1 || r.Data[0].ID != "pub-a" {
		t.Fatalf("/v1/models must list served names only, got %s", string(b))
	}
}

func TestKeyLevelFailover(t *testing.T) {
	h := newHarness(t)
	// stub rejects the first key with 401, accepts the second
	srv, _ := stubOpenAI(t, map[string]int{"dead-key": 401})
	p := h.addProvider("stub", srv.URL, "openai", "dead-key", "good-key")
	m := h.addModel("u", p.ID)
	h.addCombo("c", "m", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("expected retry with second key, got %d: %s", resp.StatusCode, body)
	}
	// The rejected key must be cooling when the retry completes.
	snap := h.mgr.Load()
	now := time.Now().UnixMilli()
	var dead *state.Key
	for _, k := range snap.Keys {
		if k.Plaintext == "dead-key" {
			dead = k
		}
	}
	if dead == nil {
		t.Fatal("dead key not in snapshot")
	}
	if remaining := dead.Health.CooldownRemaining(now); remaining <= 0 || remaining > 30_000 {
		t.Fatalf("first upstream 401 left %d ms of cooldown, want 1–30000", remaining)
	}
}

func TestEndpointQuota(t *testing.T) {
	h := newHarness(t)
	srv, _ := stubOpenAI(t, nil)
	p := h.addProvider("stub", srv.URL, "openai", "k")
	m := h.addModel("u", p.ID)
	h.addCombo("c", "m", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 100) // tiny quota
	gs := h.serve()

	resp, _ := h.post(gs, "/v1/chat/completions", key,
		`{"model":"m","messages":[{"role":"user","content":"`+strings.Repeat("x", 500)+`"}]}`)
	if resp.StatusCode == 200 {
		t.Fatal("large request should exceed the tiny quota")
	}
	if resp.StatusCode != 429 {
		t.Fatalf("expected 429 quota, got %d", resp.StatusCode)
	}
}

func TestEndpointModelAllowlist(t *testing.T) {
	h := newHarness(t)
	srv, _ := stubOpenAI(t, nil)
	p := h.addProvider("stub", srv.URL, "openai", "k")
	m := h.addModel("u", p.ID)
	h.addCombo("c", "m", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	// endpoint that allows only "other-model"
	raw, _ := crypto.GenEndpointKey()
	e := &store.EndpointKey{Name: "e", KeyHash: crypto.HashKey(raw), KeyPrefix: raw[:8],
		AllowedModels: []string{"other-model"}, Enabled: true}
	if err := h.st.CreateEndpointKey(e); err != nil {
		t.Fatal(err)
	}
	if err := h.rebuild(); err != nil {
		t.Fatal(err)
	}
	gs := h.serve()
	resp, body := h.post(gs, "/v1/chat/completions", raw, `{"model":"m","messages":[]}`)
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403, got %d: %s", resp.StatusCode, body)
	}
}

func TestStreamingPassthrough(t *testing.T) {
	h := newHarness(t)
	srv := stubOpenAIStream(t)
	p := h.addProvider("stub", srv.URL, "openai", "k")
	m := h.addModel("u", p.ID)
	h.addCombo("c", "m", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	req, _ := http.NewRequest(http.MethodPost, gs.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("expected SSE content type, got %q", resp.Header.Get("Content-Type"))
	}
	b, _ := io.ReadAll(resp.Body)
	s := string(b)
	if !strings.Contains(s, `"content":"world"`) || !strings.Contains(s, "[DONE]") {
		t.Fatalf("stream not relayed: %s", s)
	}
}

func TestTranslateOpenAIToAnthropicNonStream(t *testing.T) {
	h := newHarness(t)
	srv := stubAnthropic(t, false)
	p := h.addProvider("anth", srv.URL, "anthropic", "k")
	m := h.addModel("u", p.ID)
	h.addCombo("c", "m", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	// openai-format client hitting an anthropic upstream
	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"m","max_tokens":100,"messages":[{"role":"system","content":"be nice"},{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var r struct {
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Choices) == 0 || r.Choices[0].Message.Content != "hi" {
		t.Fatalf("bad translation: %s", body)
	}
	if r.Usage.PromptTokens != 12 || r.Usage.CompletionTokens != 3 {
		t.Fatalf("usage not translated: %s", body)
	}
}

func TestTranslateOpenAIToAnthropicStream(t *testing.T) {
	h := newHarness(t)
	srv := stubAnthropic(t, true)
	p := h.addProvider("anth", srv.URL, "anthropic", "k")
	m := h.addModel("u", p.ID)
	h.addCombo("c", "m", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	req, _ := http.NewRequest(http.MethodPost, gs.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	s := string(b)
	for _, want := range []string{"chat.completion.chunk", `"content":"bonjour"`, `"finish_reason":"stop"`, "[DONE]", `"prompt_tokens":12`} {
		if !strings.Contains(s, want) {
			t.Fatalf("translated stream missing %q:\n%s", want, s)
		}
	}
}

func TestAnthropicPassthrough(t *testing.T) {
	h := newHarness(t)
	srv := stubAnthropic(t, false)
	p := h.addProvider("anth", srv.URL, "anthropic", "k")
	m := h.addModel("u", p.ID)
	h.addCombo("c", "m", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	resp, body := h.post(gs, "/v1/messages", key,
		`{"model":"m","max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, `"type":"message"`) {
		t.Fatalf("expected anthropic envelope, got %s", body)
	}
}

func TestUnknownModel404(t *testing.T) {
	h := newHarness(t)
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()
	resp, body := h.post(gs, "/v1/chat/completions", key, `{"model":"nope","messages":[]}`)
	if resp.StatusCode != 404 {
		t.Fatalf("expected 404, got %d: %s", resp.StatusCode, body)
	}
}

func TestInvalidKey(t *testing.T) {
	h := newHarness(t)
	gs := h.serve()
	resp, _ := h.post(gs, "/v1/chat/completions", "fg-not-a-real-key", `{"model":"x","messages":[]}`)
	if resp.StatusCode != 401 {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
}

func TestRebuildUnderLoad(t *testing.T) {
	h := newHarness(t)
	srv, _ := stubOpenAI(t, nil)
	p := h.addProvider("stub", srv.URL, "openai", "k")
	m := h.addModel("u", p.ID)
	h.addCombo("c", "m", "round_robin", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				resp, body := h.post(gs, "/v1/chat/completions", key,
					`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
				if resp.StatusCode != 200 {
					t.Errorf("request failed during rebuild: %d %s", resp.StatusCode, body)
					return
				}
			}
		}()
	}
	for range 30 {
		if err := h.rebuild(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	_ = p
}

// ---------- regression tests: fatal error delivery, key limits ----------

// countingStub answers 200 with a fixed completion (usage 10/5) and counts
// calls per Authorization key.
func countingStub(t *testing.T) (*httptest.Server, func() map[string]int64) {
	var mu sync.Mutex
	counts := map[string]int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		counts[auth]++
		mu.Unlock()
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"x","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() map[string]int64 {
		mu.Lock()
		defer mu.Unlock()
		out := make(map[string]int64, len(counts))
		for k, v := range counts {
			out[k] = v
		}
		return out
	}
}

// addKey appends one key (with optional RPM/TPM limits) to an existing
// provider and returns its id.
func (h *harness) addKey(providerID int64, secret string, rpm, tpm int) int64 {
	type e = store.KeyEntry
	ids, err := h.st.CreateProviderKeys(providerID, []e{{Enc: []byte(secret), Weight: 1, RPM: rpm, TPM: tpm}})
	if err != nil {
		h.t.Fatal(err)
	}
	return ids[0]
}

func TestFatalUpstreamErrorDelivered(t *testing.T) {
	h := newHarness(t)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":{"message":"bad request from stub","type":"invalid_request_error"}}`)
	}))
	t.Cleanup(bad.Close)
	okSrv, _ := stubOpenAI(t, nil)
	pBad := h.addProvider("bad", bad.URL, "openai", "bk")
	pOK := h.addProvider("ok", okSrv.URL, "openai", "ok")
	mBad := h.addModel("m-bad", pBad.ID)
	mOK := h.addModel("m-ok", pOK.ID)
	h.addCombo("cbad", "fatal-model", "failover", store.ComboStep{ProviderID: pBad.ID, ModelID: mBad.ID})
	h.addCombo("cok", "good-model", "failover", store.ComboStep{ProviderID: pOK.ID, ModelID: mOK.ID})
	// quota 30 tokens; each request reserves len(body)/4 = 12, so a leaked
	// reservation would exhaust it after 3 requests
	key := h.addEndpoint("e", 0, 0, 30)
	gs := h.serve()
	fatalBody := `{"model":"fatal-model","messages":[{"role":"user","content":"hi"}]}`

	for i := 0; i < 4; i++ {
		resp, body := h.post(gs, "/v1/chat/completions", key, fatalBody)
		if resp.StatusCode != 400 {
			t.Fatalf("request %d: fatal upstream 400 must reach the client, got %d (%s)", i, resp.StatusCode, body)
		}
		if body == "" {
			t.Fatalf("request %d: error body must not be empty", i)
		}
		if !strings.Contains(body, "bad request from stub") {
			t.Fatalf("request %d: upstream error message missing: %s", i, body)
		}
	}
	// quota must not have leaked: 4x12 = 48 > 30 would 429 this request
	resp, body := h.post(gs, "/v1/chat/completions", key, `{"model":"good-model","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("quota leaked by fatal errors: got %d (%s)", resp.StatusCode, body)
	}
	// usage and the recent log must record the fatal attempts
	live := h.agg.LiveMinutes(0, time.Now().Unix()/60+1)
	var reqs, errs int64
	for _, row := range live {
		reqs += row.Requests
		errs += row.Errors
	}
	if reqs != 5 || errs != 4 {
		t.Fatalf("usage: want 5 requests / 4 errors, got %d/%d", reqs, errs)
	}
	for _, e := range h.agg.Recent() {
		if e.Status == 400 && e.Model == "fatal-model" {
			return // recorded with the upstream status
		}
	}
	var statuses []int
	for _, e := range h.agg.Recent() {
		statuses = append(statuses, e.Status)
	}
	t.Fatalf("recent log has no 400 entry for the fatal model: %v", statuses)
}

func TestKeyRPMConsumedPerAttempt(t *testing.T) {
	h := newHarness(t)
	srv, counts := countingStub(t)
	p := h.addProvider("p", srv.URL, "openai")
	h.addKey(p.ID, "kA", 1, 0) // one request per minute
	h.addKey(p.ID, "kB", 0, 0) // unlimited
	m := h.addModel("m", p.ID)
	h.addCombo("c", "pub", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	for i := 0; i < 5; i++ {
		resp, body := h.post(gs, "/v1/chat/completions", key, `{"model":"pub","messages":[{"role":"user","content":"hi"}]}`)
		if resp.StatusCode != 200 {
			t.Fatalf("request %d: got %d (%s)", i, resp.StatusCode, body)
		}
	}
	got := counts()
	if got["kA"] != 1 {
		t.Fatalf("rpm-limited key must be used exactly once, got %d", got["kA"])
	}
	if got["kB"] != 4 {
		t.Fatalf("remaining traffic must go to the unlimited key, got %v", got)
	}
}

func TestKeyTPMSettledFromUsage(t *testing.T) {
	h := newHarness(t)
	srv, counts := countingStub(t) // each response carries 15 tokens (10+5)
	p := h.addProvider("p", srv.URL, "openai")
	h.addKey(p.ID, "kA", 0, 20) // 20 tokens per minute
	h.addKey(p.ID, "kB", 0, 0)
	m := h.addModel("m", p.ID)
	h.addCombo("c", "pub", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	for i := 0; i < 5; i++ {
		resp, body := h.post(gs, "/v1/chat/completions", key, `{"model":"pub","messages":[{"role":"user","content":"hi"}]}`)
		if resp.StatusCode != 200 {
			t.Fatalf("request %d: got %d (%s)", i, resp.StatusCode, body)
		}
	}
	// After 15 actual tokens, the remaining 5 cannot cover the next prompt.
	got := counts()
	if got["kA"] != 1 || got["kB"] != 4 {
		t.Fatalf("TPM reservation and settlement: %+v", got)
	}
}

func TestEndpointLimitUpdateAppliesAfterRebuild(t *testing.T) {
	h := newHarness(t)
	srv, _ := stubOpenAI(t, nil)
	p := h.addProvider("p", srv.URL, "openai", "k1")
	m := h.addModel("m", p.ID)
	h.addCombo("c", "pub", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 0) // unlimited
	gs := h.serve()

	for i := 0; i < 2; i++ {
		if resp, body := h.post(gs, "/v1/chat/completions", key, `{"model":"pub","messages":[{"role":"user","content":"hi"}]}`); resp.StatusCode != 200 {
			t.Fatalf("unlimited baseline request %d: %d (%s)", i, resp.StatusCode, body)
		}
	}
	// tighten the endpoint to 1 RPM; must apply without a restart
	ers, err := h.st.ListEndpointKeys()
	if err != nil {
		t.Fatal(err)
	}
	for i := range ers {
		if ers[i].ID == h.epID {
			ers[i].RPMLimit = 1
			if err := h.st.UpdateEndpointKey(&ers[i]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := h.rebuild(); err != nil {
		t.Fatal(err)
	}
	if resp, body := h.post(gs, "/v1/chat/completions", key, `{"model":"pub","messages":[{"role":"user","content":"hi"}]}`); resp.StatusCode != 200 {
		t.Fatalf("first request under the new limit: %d (%s)", resp.StatusCode, body)
	}
	if resp, _ := h.post(gs, "/v1/chat/completions", key, `{"model":"pub","messages":[{"role":"user","content":"hi"}]}`); resp.StatusCode != 429 {
		t.Fatalf("second request under the new 1-RPM limit must be rejected, got %d", resp.StatusCode)
	}
}

func TestKeyLimitUpdateAppliesAfterRebuild(t *testing.T) {
	h := newHarness(t)
	srv, counts := countingStub(t)
	p := h.addProvider("p", srv.URL, "openai")
	aID := h.addKey(p.ID, "kA", 0, 0)
	h.addKey(p.ID, "kB", 0, 0)
	m := h.addModel("m", p.ID)
	h.addCombo("c", "pub", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	for i := 0; i < 2; i++ {
		if resp, body := h.post(gs, "/v1/chat/completions", key, `{"model":"pub","messages":[{"role":"user","content":"hi"}]}`); resp.StatusCode != 200 {
			t.Fatalf("baseline request %d: %d (%s)", i, resp.StatusCode, body)
		}
	}
	// tighten key A to 1 RPM; must apply without a restart
	if err := h.st.UpdateProviderKeyLimits(aID, 1, 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := h.rebuild(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if resp, body := h.post(gs, "/v1/chat/completions", key, `{"model":"pub","messages":[{"role":"user","content":"hi"}]}`); resp.StatusCode != 200 {
			t.Fatalf("post-update request %d: %d (%s)", i, resp.StatusCode, body)
		}
	}
	// A: 1 pre-update use + 1 post-update use (fresh 1-RPM window), then
	// screened out for the rest of the window
	got := counts()
	if got["kA"] != 2 {
		t.Fatalf("key A usage after limit update: want 2, got %v", got)
	}
	if got["kB"] != 3 {
		t.Fatalf("key B usage after limit update: want 3, got %v", got)
	}
}

func TestEmbeddingsGatesAndFatalDelivery(t *testing.T) {
	h := newHarness(t)
	srv, _ := stubOpenAI(t, nil)
	pOAI := h.addProvider("oai", srv.URL, "openai", "k1")
	pAnth := h.addProvider("anth", srv.URL, "anthropic", "k2")
	mOAI := h.addModel("m-openai", pOAI.ID)
	mAnth := h.addModel("m-anth", pAnth.ID)
	h.addCombo("c1", "emb-model", "failover", store.ComboStep{ProviderID: pOAI.ID, ModelID: mOAI.ID})
	h.addCombo("c2", "emb-anth", "failover", store.ComboStep{ProviderID: pAnth.ID, ModelID: mAnth.ID})
	key := h.addEndpoint("e", 1, 0, 0) // 1 RPM: proves embeddings now consume endpoint limits
	gs := h.serve()

	// healthy path: embeddings are served and charged against the endpoint RPM
	resp, body := h.post(gs, "/v1/embeddings", key, `{"model":"emb-model","input":"hi"}`)
	if resp.StatusCode != 200 {
		t.Fatalf("embeddings passthrough: %d (%s)", resp.StatusCode, body)
	}
	// second request must hit the endpoint's 1-RPM limit
	if resp, _ := h.post(gs, "/v1/embeddings", key, `{"model":"emb-model","input":"hi"}`); resp.StatusCode != 429 {
		t.Fatalf("embeddings must consume endpoint RPM limits, got %d", resp.StatusCode)
	}
	// a fresh endpoint key proves the fatal path: an anthropic-protocol
	// step is a client error and must be delivered, not an empty 200
	key2 := h.addEndpoint("e2", 0, 0, 0)
	resp, body = h.post(gs, "/v1/embeddings", key2, `{"model":"emb-anth","input":"hi"}`)
	if resp.StatusCode != 400 {
		t.Fatalf("fatal embeddings error must reach the client as 400, got %d (%s)", resp.StatusCode, body)
	}
	if !strings.Contains(body, "embeddings require an openai-protocol upstream") {
		t.Fatalf("unexpected error body: %s", body)
	}
}

func TestModelsAdvertiseResolvedComboLimits(t *testing.T) {
	h := newHarness(t)
	p := h.addProvider("stub", "https://example.invalid", "openai", "k")
	step := func(name string, context, output int, enabled bool) store.ComboStep {
		t.Helper()
		m := &store.Model{ProviderID: p.ID, Name: name, Enabled: enabled, ContextWindow: context, MaxOutputTokens: output}
		if err := h.st.CreateModel(m); err != nil {
			t.Fatal(err)
		}
		return store.ComboStep{ProviderID: p.ID, ModelID: m.ID}
	}
	large := step("private-large", 1048576, 8192, true)
	small := step("private-small", 128000, 32000, true)
	small.Tier = 2
	unknown := step("private-unknown", 0, 4096, true)
	disabled := step("private-paused", 0, 0, false)
	h.addCombo("fallback", "a", "failover", large, small, disabled)
	h.addCombo("shadowed", "a", "failover", unknown)
	h.addCombo("random", "b", "random", unknown, large)
	h.addCombo("partial", "c", "round_robin", large, step("context-only", 65536, 0, true))
	pinned := h.addCombo("pinned", "*", "weighted", large)
	key := h.addEndpoint("client", 0, 0, 0)
	if err := h.st.UpdateEndpointKey(&store.EndpointKey{ID: h.epID, Name: "client", Enabled: true, DefaultComboID: pinned.ID}); err != nil {
		t.Fatal(err)
	}
	if err := h.rebuild(); err != nil {
		t.Fatal(err)
	}
	gs := h.serve()
	type limits struct {
		ID      string `json:"id"`
		Context int    `json:"context_length"`
		Output  int    `json:"max_completion_tokens"`
	}
	for _, tc := range []struct {
		key  string
		want []limits
	}{
		{"", []limits{{"a", 128000, 8192}, {"b", 0, 4096}, {"c", 65536, 0}}},
		{key, []limits{{"a", 1048576, 8192}, {"b", 1048576, 8192}, {"c", 1048576, 8192}}},
	} {
		req, _ := http.NewRequest(http.MethodGet, gs.URL+"/v1/models", nil)
		if tc.key != "" {
			req.Header.Set("Authorization", "Bearer "+tc.key)
		}
		resp, err := h.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		var result struct{ Data []limits }
		if err != nil || json.Unmarshal(b, &result) != nil || !slices.Equal(result.Data, tc.want) ||
			strings.Contains(string(b), "private-") || strings.Contains(string(b), `"context_length":0`) || strings.Contains(string(b), `"max_completion_tokens":0`) {
			t.Fatalf("public model limits: got %s, want %+v", b, tc.want)
		}
	}
}

func TestDiscoveryHonorsClientAllowlist(t *testing.T) {
	h := newHarness(t)
	p := h.addProvider("p", "https://example.invalid", "openai", "k")
	m := h.addModel("internal", p.ID)
	step := store.ComboStep{ProviderID: p.ID, ModelID: m.ID}
	h.addCombo("exact", "model", "failover", step)
	h.addCombo("other", "other", "failover", step)
	h.addCombo("pattern", "chat-*", "failover", step)
	key := h.addEndpoint("restricted", 0, 0, 0)
	if err := h.st.UpdateEndpointKey(&store.EndpointKey{ID: h.epID, Name: "restricted", Enabled: true, AllowedModels: []string{"model", "chat-small", "unroutable"}}); err != nil {
		t.Fatal(err)
	}
	if err := h.rebuild(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set("X-Api-Key", key)
	rec := httptest.NewRecorder()
	h.gw.handleModels(rec, req)
	var got struct{ Data []struct{ ID string } }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Data) != 2 || got.Data[0].ID != "chat-small" || got.Data[1].ID != "model" {
		t.Fatalf("unexpected discovery: %s", rec.Body)
	}
}

func TestUpstreamBackoff(t *testing.T) {
	for _, status := range []int{429, 529} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h := newHarness(t)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "17")
				w.WriteHeader(status)
				fmt.Fprint(w, `{"error":{"message":"please wait"}}`)
			}))
			defer up.Close()
			p := h.addProvider("p", up.URL, "openai", "k")
			m := h.addModel("u", p.ID)
			h.addCombo("c", "model", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
			key := h.addEndpoint("e", 0, 0, 0)
			gs := h.serve()
			statuses := []int{503}
			if status == 429 {
				// A request during cooldown makes no upstream attempt.
				statuses = []int{429, 503}
			}
			for _, want := range statuses {
				resp, body := h.post(gs, "/v1/chat/completions", key, `{"model":"model","messages":[]}`)
				if resp.StatusCode != want || resp.Header.Get("Retry-After") != "17" {
					t.Fatalf("status %d, retry %q: %s", resp.StatusCode, resp.Header.Get("Retry-After"), body)
				}
			}
			if calls, _, last, _ := h.mgr.Load().Providers[p.ID].Keys[0].Health.CallStats(); calls != 1 || last != int64(status) {
				t.Fatalf("unexpected upstream calls=%d, last=%d", calls, last)
			}
		})
	}
}
