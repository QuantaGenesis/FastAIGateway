package admin

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"fastgateway/internal/crypto"
	"fastgateway/internal/proxy"
	"fastgateway/internal/route"
	"fastgateway/internal/state"
	"fastgateway/internal/store"
	"fastgateway/internal/usage"
)

// newPlaygroundAdmin wires a full admin against a real Gateway so the
// playground exercises the production hot path.
func newPlaygroundAdmin(t *testing.T) (*Admin, *store.Store, *http.ServeMux, *crypto.Cipher) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cipher, err := crypto.NewCipher(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	mgr := state.NewManager()
	agg := usage.NewAggregator(100)
	gw := &proxy.Gateway{
		State: mgr, Sticky: route.NewStickyCache(), Usage: agg,
		BodyLimit: 1 << 20, MaxInflight: 100, EpMaxInflight: 100,
	}
	a := New(st, mgr, agg, cipher, gw)
	authorizeTestSession(t, a)
	mux := http.NewServeMux()
	a.Register(mux)
	return a, st, mux, cipher
}

// stubUpstream is an OpenAI-protocol upstream that records what the gateway
// sent and answers with a canned completion.
func stubUpstream(t *testing.T, reply string) (*httptest.Server, *stubLog) {
	t.Helper()
	log := &stubLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		log.mu.Lock()
		log.auths = append(log.auths, r.Header.Get("Authorization"))
		log.bodies = append(log.bodies, string(body))
		log.paths = append(log.paths, r.URL.Path)
		log.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv, log
}

type stubLog struct {
	mu     sync.Mutex
	auths  []string
	bodies []string
	paths  []string
}

func (l *stubLog) snapshot() (auths, bodies, paths []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.auths...), append([]string(nil), l.bodies...), append([]string(nil), l.paths...)
}

const stubReply = `{"id":"stub","object":"chat.completion","model":"stub-model",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"Hi there"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`

// playgroundFixture creates a provider (base_url), two keys, a model, and a
// combo serving "greet" through the admin API.
func playgroundFixture(t *testing.T, mux *http.ServeMux, baseURL string) (providerID, modelID, comboID, key1ID, key2ID int64) {
	t.Helper()
	pv := doReq(t, mux, "POST", "/providers",
		`{"name":"stub-prov","base_url":"`+baseURL+`","protocol":"openai"}`, true, 200)
	var p store.Provider
	if json.Unmarshal(pv.Body.Bytes(), &p) != nil {
		t.Fatal(pv.Body.String())
	}
	keys := doReq(t, mux, "POST", "/providers/"+strconv.FormatInt(p.ID, 10)+"/keys",
		`{"keys":["sk-first","sk-second"],"name":"main"}`, true, 200)
	var kr struct {
		IDs []int64 `json:"ids"`
	}
	if json.Unmarshal(keys.Body.Bytes(), &kr) != nil || len(kr.IDs) != 2 {
		t.Fatal(keys.Body.String())
	}
	mv := doReq(t, mux, "POST", "/models",
		`{"provider_id":`+strconv.FormatInt(p.ID, 10)+`,"name":"stub-model"}`, true, 200)
	var m store.Model
	if json.Unmarshal(mv.Body.Bytes(), &m) != nil {
		t.Fatal(mv.Body.String())
	}
	cv := doReq(t, mux, "POST", "/combos",
		`{"name":"greet-combo","serves":"greet","strategy":"failover","max_attempts":3,`+
			`"steps":[{"provider_id":`+strconv.FormatInt(p.ID, 10)+`, "model_id":`+strconv.FormatInt(m.ID, 10)+`, "weight":1}]}`, true, 200)
	var c store.Combo
	if json.Unmarshal(cv.Body.Bytes(), &c) != nil {
		t.Fatal(cv.Body.String())
	}
	return p.ID, m.ID, c.ID, kr.IDs[0], kr.IDs[1]
}

func playgroundKey(t *testing.T, mux *http.ServeMux) (id int64, raw string) {
	t.Helper()
	rec := doReq(t, mux, "POST", "/endpoint-keys", `{"name":"playground"}`, true, 200)
	var res struct {
		Key      string            `json:"key"`
		Endpoint store.EndpointKey `json:"endpoint"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil || res.Key == "" {
		t.Fatal(rec.Body.String())
	}
	return res.Endpoint.ID, res.Key
}

type playgroundResp struct {
	OK            bool   `json:"ok"`
	Status        int    `json:"status"`
	GatewayMS     int64  `json:"gateway_ms"`
	Serves        string `json:"serves"`
	ResolvedCombo string `json:"resolved_combo"`
	RouteNote     string `json:"route_note"`
	Message       string `json:"message"`
	ClientRequest string `json:"client_request"`
	ResponseBody  string `json:"response_body"`
	SelectedKey   *struct {
		ID               int64  `json:"id"`
		Name             string `json:"name"`
		Provider         string `json:"provider"`
		Status           string `json:"status"`
		CooldownRemainMS int64  `json:"cooldown_remain_ms"`
		RateLimited      bool   `json:"rate_limited"`
		InPool           bool   `json:"in_pool"`
		Available        bool   `json:"available"`
	} `json:"selected_key"`
	Pool []struct {
		Provider        string `json:"provider"`
		Model           string `json:"model"`
		KeysTotal       int    `json:"keys_total"`
		KeysActive      int    `json:"keys_active"`
		KeysCooling     int    `json:"keys_cooling"`
		KeysDisabled    int    `json:"keys_disabled"`
		KeysRateLimited int    `json:"keys_rate_limited"`
		Unavailable     string `json:"unavailable"`
	} `json:"pool"`
	Attempts []struct {
		Provider     string `json:"provider"`
		ProxyName    string `json:"proxy_name"`
		Protocol     string `json:"protocol"`
		Model        string `json:"model"`
		KeyID        int64  `json:"key_id"`
		KeyName      string `json:"key_name"`
		URL          string `json:"url"`
		RequestBody  string `json:"request_body"`
		ResponseBody string `json:"response_body"`
		Err          string `json:"err"`
		Status       int    `json:"status"`
		TTFBMS       int64  `json:"ttfb_ms"`
		TotalMS      int64  `json:"total_ms"`
	} `json:"attempts"`
}

func TestPlaygroundChatRoundTrip(t *testing.T) {
	srv, log := stubUpstream(t, stubReply)
	_, _, mux, _ := newPlaygroundAdmin(t)
	_, _, comboID, key1ID, _ := playgroundFixture(t, mux, srv.URL)
	epID, epRaw := playgroundKey(t, mux)

	rec := doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":`+strconv.FormatInt(comboID, 10)+`, "endpoint_key_id":`+strconv.FormatInt(epID, 10)+`}`, true, 200)
	var res playgroundResp
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil {
		t.Fatal(rec.Body.String())
	}
	if !res.OK || res.Status != 200 {
		t.Fatalf("expected a delivered 200, got ok=%v status=%d: %s", res.OK, res.Status, res.ResponseBody)
	}
	if res.Message != "Hello" {
		t.Fatalf("empty message must default to Hello, got %q", res.Message)
	}
	if len(res.Attempts) != 1 {
		t.Fatalf("expected 1 attempt, got %d", len(res.Attempts))
	}
	a := res.Attempts[0]
	if a.Model != "stub-model" || a.Provider != "stub-prov" || a.Protocol != "openai" || a.ProxyName != "" {
		t.Fatalf("unexpected attempt identity: %+v", a)
	}
	if a.KeyID != key1ID || a.KeyName != "main" {
		t.Fatalf("expected the first key %d, got %d (%s)", key1ID, a.KeyID, a.KeyName)
	}
	if !strings.Contains(a.URL, srv.URL) || !strings.Contains(a.URL, "/v1/chat/completions") {
		t.Fatalf("attempt url must be the stub chat path: %s", a.URL)
	}
	// the raw upstream request carries the message and the patched model
	if !strings.Contains(a.RequestBody, `"model":"stub-model"`) || !strings.Contains(a.RequestBody, "Hello") {
		t.Fatalf("raw request must patch the model and keep the message: %s", a.RequestBody)
	}
	// the raw output is the provider's exact response
	if a.ResponseBody != stubReply {
		t.Fatalf("raw response must be verbatim, got %s", a.ResponseBody)
	}
	if a.TTFBMS < 0 || a.TotalMS < 0 || res.GatewayMS < 0 {
		t.Fatalf("latencies must be recorded: %+v", a)
	}
	// the client-visible response is what the gateway returned
	if !strings.Contains(res.ResponseBody, "Hi there") || !strings.Contains(res.ClientRequest, `"model":"greet"`) {
		t.Fatalf("client view wrong: %s / %s", res.ClientRequest, res.ResponseBody)
	}
	if res.Serves != "greet" || res.ResolvedCombo != "greet-combo" || res.RouteNote != "" {
		t.Fatalf("route identity wrong: serves=%q resolved=%q note=%q", res.Serves, res.ResolvedCombo, res.RouteNote)
	}
	// auto mode has no pinned key; the pool shows what routing could pick
	if res.SelectedKey != nil {
		t.Fatalf("auto selection must not report a selected key: %+v", res.SelectedKey)
	}
	if len(res.Pool) != 1 || res.Pool[0].KeysTotal != 2 || res.Pool[0].KeysActive != 2 {
		t.Fatalf("pool must show both keys active: %+v", res.Pool)
	}

	// the stub saw the provider key in the auth header and our exact body
	auths, bodies, paths := log.snapshot()
	if len(auths) != 1 {
		t.Fatalf("expected 1 upstream call, got %d", len(auths))
	}
	if auths[0] != "Bearer sk-first" {
		t.Fatalf("upstream auth = %q", auths[0])
	}
	if !strings.Contains(bodies[0], "Hello") || paths[0] != "/v1/chat/completions" {
		t.Fatalf("upstream body/path wrong: %s %s", bodies[0], paths[0])
	}

	// no secret ever leaves the process: neither the provider key nor the
	// system key may appear anywhere in the playground response
	if s := rec.Body.String(); strings.Contains(s, "sk-first") || strings.Contains(s, "sk-second") || strings.Contains(s, epRaw) {
		t.Fatalf("playground response leaked a secret: %s", s)
	}
}

func TestPlaygroundChatKeyPin(t *testing.T) {
	srv, log := stubUpstream(t, stubReply)
	_, _, mux, _ := newPlaygroundAdmin(t)
	_, _, comboID, _, key2ID := playgroundFixture(t, mux, srv.URL)
	epID, _ := playgroundKey(t, mux)

	rec := doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":`+strconv.FormatInt(comboID, 10)+`, "endpoint_key_id":`+strconv.FormatInt(epID, 10)+
			`, "provider_key_id":`+strconv.FormatInt(key2ID, 10)+`, "message":"Hi"}`, true, 200)
	var res playgroundResp
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil || !res.OK {
		t.Fatal(rec.Body.String())
	}
	if len(res.Attempts) != 1 || res.Attempts[0].KeyID != key2ID {
		t.Fatalf("pin must force key %d, got %+v", key2ID, res.Attempts)
	}
	sk := res.SelectedKey
	if sk == nil || sk.ID != key2ID || !sk.Available || !sk.InPool || sk.Status != "active" || sk.Provider != "stub-prov" {
		t.Fatalf("pinned key state must report an active in-pool key: %+v", sk)
	}
	if len(res.Pool) != 1 || res.Pool[0].KeysActive != 2 {
		t.Fatalf("pool must show 2 active keys: %+v", res.Pool)
	}
	auths, _, _ := log.snapshot()
	if len(auths) != 1 || auths[0] != "Bearer sk-second" {
		t.Fatalf("upstream must receive the pinned key, got %v", auths)
	}
}

func TestPlaygroundChatFailoverAndCapture(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		io.WriteString(w, `{"error":"stub failure"}`)
	}))
	defer bad.Close()
	good, _ := stubUpstream(t, stubReply)
	_, _, mux, _ := newPlaygroundAdmin(t)

	// provider A (failing) and provider B (healthy), one model each
	mkProv := func(name, proxyURL string) store.Provider {
		// Each stub acts as a forward proxy for an unreachable upstream.
		proxyRow := doReq(t, mux, "POST", "/proxies",
			`{"name":"egress-`+name+`","url":"`+proxyURL+`"}`, true, 200)
		var px store.Proxy
		if err := json.Unmarshal(proxyRow.Body.Bytes(), &px); err != nil {
			t.Fatal(err)
		}
		pv := doReq(t, mux, "POST", "/providers",
			`{"name":"`+name+`","base_url":"http://upstream.invalid","protocol":"openai","proxy_ids":[`+strconv.FormatInt(px.ID, 10)+`]}`, true, 200)
		var p store.Provider
		if json.Unmarshal(pv.Body.Bytes(), &p) != nil {
			t.Fatal(pv.Body.String())
		}
		doReq(t, mux, "POST", "/providers/"+strconv.FormatInt(p.ID, 10)+"/keys", `{"keys":["sk-x"]}`, true, 200)
		return p
	}
	pA, pB := mkProv("bad-prov", bad.URL), mkProv("good-prov", good.URL)
	mkModel := func(pid int64, name string) store.Model {
		mv := doReq(t, mux, "POST", "/models",
			`{"provider_id":`+strconv.FormatInt(pid, 10)+`,"name":"`+name+`"}`, true, 200)
		var m store.Model
		if json.Unmarshal(mv.Body.Bytes(), &m) != nil {
			t.Fatal(mv.Body.String())
		}
		return m
	}
	mA, mB := mkModel(pA.ID, "model-a"), mkModel(pB.ID, "model-b")
	cv := doReq(t, mux, "POST", "/combos",
		`{"name":"fo","serves":"fo","strategy":"failover","max_attempts":3,"steps":[`+
			`{"provider_id":`+strconv.FormatInt(pA.ID, 10)+`, "model_id":`+strconv.FormatInt(mA.ID, 10)+`, "weight":1},`+
			`{"provider_id":`+strconv.FormatInt(pB.ID, 10)+`, "model_id":`+strconv.FormatInt(mB.ID, 10)+`, "weight":1}]}`, true, 200)
	var c store.Combo
	if json.Unmarshal(cv.Body.Bytes(), &c) != nil {
		t.Fatal(cv.Body.String())
	}
	epID, _ := playgroundKey(t, mux)

	rec := doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":`+strconv.FormatInt(c.ID, 10)+`, "endpoint_key_id":`+strconv.FormatInt(epID, 10)+`}`, true, 200)
	var res playgroundResp
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil {
		t.Fatal(rec.Body.String())
	}
	if !res.OK {
		t.Fatalf("expected failover to succeed: %s", rec.Body.String())
	}
	if len(res.Attempts) != 2 {
		t.Fatalf("expected 2 attempts, got %d", len(res.Attempts))
	}
	if res.Attempts[0].Model != "model-a" || res.Attempts[0].Status != 500 || res.Attempts[0].ProxyName != "egress-bad-prov" {
		t.Fatalf("first attempt must be the failing step: %+v", res.Attempts[0])
	}
	if !strings.Contains(res.Attempts[0].ResponseBody, "stub failure") {
		t.Fatalf("failed attempt must capture the raw error body: %+v", res.Attempts[0])
	}
	if res.Attempts[0].Err == "" {
		t.Fatal("failed attempt must record the error")
	}
	if res.Attempts[1].Model != "model-b" || res.Attempts[1].Status != 200 || res.Attempts[1].ProxyName != "egress-good-prov" {
		t.Fatalf("second attempt must succeed: %+v", res.Attempts[1])
	}
}

func TestPlaygroundChatRouteMismatchNote(t *testing.T) {
	srv, _ := stubUpstream(t, stubReply)
	_, _, mux, _ := newPlaygroundAdmin(t)

	// two combos serving different names; the endpoint key pins combo B
	_, modelID, comboA, _, _ := playgroundFixture(t, mux, srv.URL)
	cv := doReq(t, mux, "POST", "/combos",
		`{"name":"other-combo","serves":"other","strategy":"failover","max_attempts":3,`+
			`"steps":[{"model_id":`+strconv.FormatInt(modelID, 10)+`, "weight":1}]}`, true, 200)
	var comboB store.Combo
	if json.Unmarshal(cv.Body.Bytes(), &comboB) != nil {
		t.Fatal(cv.Body.String())
	}
	epID, _ := playgroundKey(t, mux)
	doReq(t, mux, "PUT", "/endpoint-keys/"+strconv.FormatInt(epID, 10),
		`{"default_combo_id":`+strconv.FormatInt(comboB.ID, 10)+`}`, true, 200)

	rec := doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":`+strconv.FormatInt(comboA, 10)+`, "endpoint_key_id":`+strconv.FormatInt(epID, 10)+`}`, true, 200)
	var res playgroundResp
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil {
		t.Fatal(rec.Body.String())
	}
	if !res.OK {
		t.Fatalf("pinned combo must still serve: %s", rec.Body.String())
	}
	if res.ResolvedCombo != "other-combo" || res.RouteNote == "" {
		t.Fatalf("expected a route mismatch note, got resolved=%q note=%q", res.ResolvedCombo, res.RouteNote)
	}
}

func TestPlaygroundChatAnthropicTranslation(t *testing.T) {
	// an anthropic-protocol upstream: the gateway must translate the OpenAI
	// chat request up and the response back, and the playground must capture
	// the pre-translation raw traffic.
	const anthReply = `{"id":"msg_1","type":"message","role":"assistant","model":"stub-model",` +
		`"content":[{"type":"text","text":"Hi from anthropic"}],"stop_reason":"end_turn",` +
		`"usage":{"input_tokens":10,"output_tokens":3}}`
	log := &stubLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		log.mu.Lock()
		log.auths = append(log.auths, r.Header.Get("X-Api-Key"))
		log.bodies = append(log.bodies, string(body))
		log.paths = append(log.paths, r.URL.Path)
		log.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, anthReply)
	}))
	defer srv.Close()
	_, _, mux, _ := newPlaygroundAdmin(t)

	pv := doReq(t, mux, "POST", "/providers",
		`{"name":"anth-prov","base_url":"`+srv.URL+`","protocol":"anthropic"}`, true, 200)
	var p store.Provider
	if json.Unmarshal(pv.Body.Bytes(), &p) != nil {
		t.Fatal(pv.Body.String())
	}
	doReq(t, mux, "POST", "/providers/"+strconv.FormatInt(p.ID, 10)+"/keys", `{"keys":["sk-anth"]}`, true, 200)
	mv := doReq(t, mux, "POST", "/models",
		`{"provider_id":`+strconv.FormatInt(p.ID, 10)+`,"name":"anth-model"}`, true, 200)
	var m store.Model
	if json.Unmarshal(mv.Body.Bytes(), &m) != nil {
		t.Fatal(mv.Body.String())
	}
	cv := doReq(t, mux, "POST", "/combos",
		`{"name":"anth-combo","serves":"chat","strategy":"failover","max_attempts":3,`+
			`"steps":[{"provider_id":`+strconv.FormatInt(p.ID, 10)+`, "model_id":`+strconv.FormatInt(m.ID, 10)+`, "weight":1}]}`, true, 200)
	var c store.Combo
	if json.Unmarshal(cv.Body.Bytes(), &c) != nil {
		t.Fatal(cv.Body.String())
	}
	epID, epRaw := playgroundKey(t, mux)

	rec := doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":`+strconv.FormatInt(c.ID, 10)+`, "endpoint_key_id":`+strconv.FormatInt(epID, 10)+`}`, true, 200)
	var res playgroundResp
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil {
		t.Fatal(rec.Body.String())
	}
	if !res.OK || res.Status != 200 {
		t.Fatalf("expected a delivered 200, got ok=%v status=%d: %s", res.OK, res.Status, res.ResponseBody)
	}
	if len(res.Attempts) != 1 {
		t.Fatalf("expected 1 attempt, got %d", len(res.Attempts))
	}
	a := res.Attempts[0]
	if a.Protocol != "anthropic" || a.Model != "anth-model" {
		t.Fatalf("unexpected attempt identity: %+v", a)
	}
	// raw request is the translated Anthropic envelope, model patched
	if !strings.Contains(a.RequestBody, `"max_tokens"`) || !strings.Contains(a.RequestBody, `"anth-model"`) {
		t.Fatalf("raw request must be the translated Anthropic body: %s", a.RequestBody)
	}
	// raw output is the verbatim Anthropic response (pre-translation)
	if a.ResponseBody != anthReply {
		t.Fatalf("raw response must be the Anthropic body verbatim, got %s", a.ResponseBody)
	}
	// the client received the translated OpenAI envelope
	if !strings.Contains(res.ResponseBody, `"object":"chat.completion"`) || !strings.Contains(res.ResponseBody, "Hi from anthropic") {
		t.Fatalf("client response must be translated to OpenAI: %s", res.ResponseBody)
	}
	// the upstream was authenticated with the provider key, not the system key
	auths, _, paths := log.snapshot()
	if len(auths) != 1 || auths[0] != "sk-anth" {
		t.Fatalf("upstream x-api-key = %v", auths)
	}
	if paths[0] != "/v1/messages" {
		t.Fatalf("anthropic upstream path = %s", paths[0])
	}
	if s := rec.Body.String(); strings.Contains(s, "sk-anth") || strings.Contains(s, epRaw) {
		t.Fatalf("playground response leaked a secret: %s", s)
	}
}

func TestPlaygroundChatCooldownPin(t *testing.T) {
	// first upstream call is rate-limited, which cools the pinned key; the
	// second playground request must then name the selected key and its
	// cooldown even though no attempt can be made
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"message":"stub rate limit","type":"rate_limit_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, stubReply)
	}))
	defer srv.Close()
	_, _, mux, _ := newPlaygroundAdmin(t)
	_, _, comboID, key1ID, _ := playgroundFixture(t, mux, srv.URL)
	epID, _ := playgroundKey(t, mux)

	// request 1: the pinned key gets the 429 and enters cooldown
	rec := doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":`+strconv.FormatInt(comboID, 10)+`, "endpoint_key_id":`+strconv.FormatInt(epID, 10)+
			`, "provider_key_id":`+strconv.FormatInt(key1ID, 10)+`}`, true, 200)
	var res playgroundResp
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil {
		t.Fatal(rec.Body.String())
	}
	if res.Status != 429 || len(res.Attempts) != 1 || res.Attempts[0].Status != 429 {
		t.Fatalf("expected a delivered 429 from one attempt: %+v", res)
	}
	// the post-request state already reports the cooldown that just started
	if res.SelectedKey == nil || res.SelectedKey.Available || res.SelectedKey.CooldownRemainMS < 50_000 {
		t.Fatalf("selected key must report the fresh cooldown: %+v", res.SelectedKey)
	}

	// request 2: the pinned key is cooling — no attempt is possible, but the
	// selected key and the pool state must still be shown
	rec = doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":`+strconv.FormatInt(comboID, 10)+`, "endpoint_key_id":`+strconv.FormatInt(epID, 10)+
			`, "provider_key_id":`+strconv.FormatInt(key1ID, 10)+`}`, true, 200)
	res = playgroundResp{}
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil {
		t.Fatal(rec.Body.String())
	}
	if res.OK || res.Status != 503 || len(res.Attempts) != 0 {
		t.Fatalf("cooling pin must yield 503 with no attempts: ok=%v status=%d attempts=%d",
			res.OK, res.Status, len(res.Attempts))
	}
	sk := res.SelectedKey
	if sk == nil || sk.ID != key1ID || sk.Available || sk.Status != "active" {
		t.Fatalf("selected key view wrong: %+v", sk)
	}
	if sk.CooldownRemainMS < 50_000 || !sk.InPool || sk.RateLimited {
		t.Fatalf("selected key must be reported cooling and in-pool: %+v", sk)
	}
	if len(res.Pool) != 1 {
		t.Fatalf("expected the combo's pool: %+v", res.Pool)
	}
	p := res.Pool[0]
	if p.KeysTotal != 2 || p.KeysCooling != 1 || p.KeysActive != 1 || p.Unavailable != "" {
		t.Fatalf("pool must show 1 cooling / 1 active: %+v", p)
	}
	if !strings.Contains(res.ResponseBody, "no available upstream") {
		t.Fatalf("expected the honest 503 envelope: %s", res.ResponseBody)
	}
}

func TestPlaygroundChatValidation(t *testing.T) {
	srv, _ := stubUpstream(t, stubReply)
	a, st, mux, _ := newPlaygroundAdmin(t)
	_, _, comboID, _, _ := playgroundFixture(t, mux, srv.URL)
	epID, _ := playgroundKey(t, mux)

	// unauthenticated is rejected
	doReq(t, mux, "POST", "/playground/chat", `{}`, false, 401)
	// unknown ids
	doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":999, "endpoint_key_id":`+strconv.FormatInt(epID, 10)+`}`, true, 404)
	doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":`+strconv.FormatInt(comboID, 10)+`, "endpoint_key_id":999}`, true, 404)
	doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":`+strconv.FormatInt(comboID, 10)+`, "endpoint_key_id":`+strconv.FormatInt(epID, 10)+
			`, "provider_key_id":999}`, true, 404)
	// oversized message
	doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":`+strconv.FormatInt(comboID, 10)+`, "endpoint_key_id":`+strconv.FormatInt(epID, 10)+
			`, "message":"`+strings.Repeat("x", 17*1024)+`"}`, true, 400)

	// pinning an existing key outside the combo's pools: the request runs
	// and the gateway answers honestly with 503 and no attempts
	doReq(t, mux, "POST", "/providers",
		`{"name":"elsewhere","base_url":"`+srv.URL+`","protocol":"openai"}`, true, 200)
	other := doReq(t, mux, "GET", "/providers", "", true, 200)
	var provs []struct {
		Provider store.Provider `json:"provider"`
		Keys     []struct {
			ID int64 `json:"id"`
		} `json:"keys"`
	}
	if json.Unmarshal(other.Body.Bytes(), &provs) != nil {
		t.Fatal(other.Body.String())
	}
	var foreignKeyID int64
	for _, pv := range provs {
		if pv.Provider.Name == "elsewhere" && len(pv.Keys) == 0 {
			created := doReq(t, mux, "POST", "/providers/"+strconv.FormatInt(pv.Provider.ID, 10)+"/keys",
				`{"keys":["sk-other"]}`, true, 200)
			var kr struct {
				IDs []int64 `json:"ids"`
			}
			json.Unmarshal(created.Body.Bytes(), &kr)
			foreignKeyID = kr.IDs[0]
		}
	}
	if foreignKeyID == 0 {
		t.Fatal("foreign key fixture failed")
	}
	rec := doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":`+strconv.FormatInt(comboID, 10)+`, "endpoint_key_id":`+strconv.FormatInt(epID, 10)+
			`, "provider_key_id":`+strconv.FormatInt(foreignKeyID, 10)+`}`, true, 200)
	var res playgroundResp
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil {
		t.Fatal(rec.Body.String())
	}
	if res.OK || res.Status != 503 || len(res.Attempts) != 0 {
		t.Fatalf("pin outside every pool must yield 503 with no attempts: %+v", res)
	}
	if !strings.Contains(res.ResponseBody, "no available upstream") {
		t.Fatalf("expected the gateway's honest 503 envelope: %s", res.ResponseBody)
	}
	// the selected key is named and explained: it exists, is healthy, but is
	// not a member of any pool of the serving combo
	sk := res.SelectedKey
	if sk == nil || sk.Available || sk.InPool || sk.RateLimited || sk.CooldownRemainMS != 0 {
		t.Fatalf("foreign pin must report in_pool=false: %+v", sk)
	}
	if len(res.Pool) == 0 || res.Pool[0].KeysTotal == 0 {
		t.Fatalf("pool state must still be reported: %+v", res.Pool)
	}

	// a disabled endpoint key cannot be used for testing
	doReq(t, mux, "PUT", "/endpoint-keys/"+strconv.FormatInt(epID, 10), `{"enabled":false}`, true, 200)
	doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":`+strconv.FormatInt(comboID, 10)+`, "endpoint_key_id":`+strconv.FormatInt(epID, 10)+`}`, true, 404)
	doReq(t, mux, "PUT", "/endpoint-keys/"+strconv.FormatInt(epID, 10), `{"enabled":true}`, true, 200)

	// a legacy key whose secret was never stored cannot be tested through
	legacy := &store.EndpointKey{Name: "legacy", KeyHash: crypto.HashKey("fg-legacy"),
		KeyPrefix: "fg-legac", Enabled: true}
	if err := st.CreateEndpointKey(legacy); err != nil {
		t.Fatal(err)
	}
	if err := a.rebuild(); err != nil {
		t.Fatal(err)
	}
	doReq(t, mux, "POST", "/playground/chat",
		`{"combo_id":`+strconv.FormatInt(comboID, 10)+`, "endpoint_key_id":`+strconv.FormatInt(legacy.ID, 10)+`}`, true, 409)
}
