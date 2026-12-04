// Package proxy implements the client-facing gateway hot path: auth,
// endpoint limits and quotas, combo resolution, the failover loop,
// upstream execution, and streaming. The database is never touched here;
// all state comes from one immutable snapshot per request.
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"fastgateway/internal/crypto"
	"fastgateway/internal/health"
	"fastgateway/internal/route"
	"fastgateway/internal/state"
	"fastgateway/internal/usage"
)

const (
	nonStreamRespLimit   = 32 << 20 // 32MB
	upstreamErrBodyLimit = 64 << 10
)

type Gateway struct {
	State             *state.Manager
	Sticky            *route.StickyCache
	Usage             *usage.Aggregator
	BodyLimit         int64
	FirstTokenTimeout time.Duration
	MaxInflight       int64
	EpMaxInflight     int64
	Inflight          atomic.Int64
}

func (g *Gateway) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/chat/completions", g.handleChat("openai"))
	mux.HandleFunc("POST /v1/messages", g.handleChat("anthropic"))
	mux.HandleFunc("POST /v1/embeddings", g.handleChat("openai"))
	mux.HandleFunc("POST /v1/responses", g.handleChat("openai"))
	mux.HandleFunc("POST /v1/messages/count_tokens", g.handleChat("anthropic"))
	mux.HandleFunc("GET /v1/models", g.handleModels)
}

// ---- error helpers (OpenAI-style error envelope for openai clients,
// Anthropic-style for anthropic clients) ----

func writeErr(w http.ResponseWriter, clientProto string, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	kind := "api_error"
	switch status {
	case 400:
		kind = "invalid_request_error"
	case 401:
		kind = "authentication_error"
	case 403:
		kind = "permission_error"
	case 404:
		kind = "not_found_error"
	case 413:
		kind = "request_too_large"
	case 429:
		kind = "rate_limit_error"
	case 503:
		kind = "overloaded_error"
	}
	if clientProto == "anthropic" {
		json.NewEncoder(w).Encode(map[string]any{
			"type":  "error",
			"error": map[string]any{"type": kind, "message": msg},
		})
		return
	}
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": kind, "code": status},
	})
}

// ---- auth ----

func extractKey(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	if k := r.Header.Get("x-api-key"); k != "" {
		return k
	}
	return ""
}

// ---- main chat/completions + messages handler ----

type reqInfo struct {
	g                    *Gateway
	w                    http.ResponseWriter
	r                    *http.Request
	snap                 *state.Snapshot
	ep                   *state.Endpoint
	clientProto          string
	body                 []byte
	modelName            string
	combo                *state.Combo
	stream               bool
	reserved             int64 // quota tokens reserved at admission
	modelStart, modelEnd int
	committed            bool
	translated           []byte
	translatedFields     routingFields
	start                time.Time
	attempts             int
}

func (g *Gateway) handleChat(clientProto string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ri := &reqInfo{g: g, w: w, r: r, clientProto: clientProto, start: time.Now()}
		ri.snap = g.State.Load()
		if ri.snap == nil {
			writeErr(w, clientProto, http.StatusServiceUnavailable, "gateway not ready")
			return
		}

		// 1. auth (snapshot map lookup; no DB)
		rawKey := extractKey(r)
		if rawKey == "" {
			writeErr(w, clientProto, http.StatusUnauthorized, "missing API key")
			return
		}
		ep := ri.snap.KeyHash[crypto.HashKey(rawKey)]
		if ep == nil || !ep.Enabled {
			writeErr(w, clientProto, http.StatusUnauthorized, "invalid API key")
			return
		}
		ri.ep = ep

		// 2. admission control
		if active := g.Inflight.Add(1); g.MaxInflight > 0 && active > g.MaxInflight {
			g.Inflight.Add(-1)
			w.Header().Set("Retry-After", "1")
			writeErr(w, clientProto, http.StatusServiceUnavailable, "gateway at capacity")
			return
		}
		defer g.Inflight.Add(-1)
		if active := ep.Inflight.Add(1); g.EpMaxInflight > 0 && active > g.EpMaxInflight {
			ep.Inflight.Add(-1)
			w.Header().Set("Retry-After", "1")
			writeErr(w, clientProto, http.StatusServiceUnavailable, "endpoint key at concurrency limit")
			return
		}
		defer ep.Inflight.Add(-1)

		// 3. body: read once, bounded
		body, err := io.ReadAll(io.LimitReader(r.Body, g.BodyLimit+1))
		if err != nil {
			writeErr(w, clientProto, http.StatusBadRequest, "failed to read body")
			return
		}
		if int64(len(body)) > g.BodyLimit {
			writeErr(w, clientProto, http.StatusRequestEntityTooLarge, "request too large")
			return
		}
		ri.body = body

		// 4. model extraction (partial JSON scan; no unmarshal)
		fields, ok := parseRouting(body)
		modelName := fields.model
		if !ok {
			writeErr(w, clientProto, http.StatusBadRequest, `invalid JSON or ambiguous model/stream fields`)
			return
		}
		ri.modelName = modelName
		ri.modelStart, ri.modelEnd = fields.start, fields.end
		ri.stream = fields.stream

		// 5. endpoint model allowlist
		if len(ep.AllowedModels) > 0 && !ep.AllowedModels[modelName] {
			writeErr(w, clientProto, http.StatusForbidden, "model not allowed for this key")
			return
		}

		// 6. combo resolution
		combo := g.resolveCombo(ri)
		if combo == nil {
			writeErr(w, clientProto, http.StatusNotFound, "no combo serves model "+modelName)
			return
		}
		ri.combo = combo

		ctx, cancel := context.WithTimeout(r.Context(), time.Duration(combo.TimeoutMS)*time.Millisecond)
		defer cancel()
		ri.r = r.WithContext(ctx)
		rctx := &route.ReqCtx{SessionID: r.Header.Get("X-Session-ID"), EndKeyID: ep.ID, Context: ctx}
		if reason := g.prepareCandidates(ri, rctx); reason != "" {
			writeErr(w, clientProto, 400, reason)
			return
		}

		// 7. endpoint rate limits + quota reserve
		est := int64(len(body)) / 4
		if !ep.RPM.Allow(1) {
			writeErr(w, clientProto, http.StatusTooManyRequests, "endpoint RPM limit exceeded")
			return
		}
		if !ep.TPM.Reserve(est) {
			writeErr(w, clientProto, http.StatusTooManyRequests, "endpoint TPM limit exceeded")
			return
		}
		if ep.QuotaTokens > 0 {
			if !reserveQuota(ep, est) {
				ep.TPM.Settle(est, 0)
				writeErr(w, clientProto, http.StatusTooManyRequests, "endpoint token quota exhausted")
				return
			}
			ri.reserved = est
		}

		rctx.TokenEstimate = est
		// 8. failover loop

		var lastStep *state.Step
		exec := func(step *state.Step, key *state.Key) route.AttemptResult {
			ri.attempts++
			lastStep = step
			return g.attempt(ri, step, key)
		}
		logs, res, exhausted := route.Run(combo, rctx, g.Sticky, exec)
		ri.attempts = len(logs)
		ep.TPM.Settle(est, res.Tokens)

		if !res.OK && !ri.committed {
			ep.QuotaUsed.Add(-ri.reserved)
			status := res.Status
			if exhausted && status != 429 && status != 504 && status != 503 {
				status = 502
			}
			if status < 400 || status > 599 {
				status = 502
			}
			if ctx.Err() == context.DeadlineExceeded {
				status = 504
			}
			g.pushUsage(ri, lastStep, 0, 0, true)
			g.recent(ri, "", status, 0, 0, res.TTFBMS)
			if res.RetryAfterMS > 0 {
				w.Header().Set("Retry-After", strconv.FormatInt((res.RetryAfterMS+999)/1000, 10))
			}
			if status == res.Status && len(res.NativeError) > 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				w.Write(res.NativeError)
				return
			}
			writeErr(w, clientProto, status, res.Err)
		}
	}
}

func reserveQuota(ep *state.Endpoint, est int64) bool {
	for {
		used := ep.QuotaUsed.Load()
		if est > ep.QuotaTokens-used {
			return false
		}
		if ep.QuotaUsed.CompareAndSwap(used, used+est) {
			return true
		}
	}
}

// Only spend an upstream attempt on a step that can represent this request.
func (g *Gateway) prepareCandidates(ri *reqInfo, rc *route.ReqCtx) string {
	nativeOnly := ri.r.URL.Path != "/v1/chat/completions" && ri.r.URL.Path != "/v1/messages"
	reason := "operation requires a " + ri.clientProto + "-protocol upstream"
	if ri.r.URL.Path == "/v1/embeddings" {
		reason = "embeddings require an openai-protocol upstream"
	}
	hasNative, hasOther := false, false
	for _, s := range ri.combo.Steps {
		if s.Provider.Protocol == ri.clientProto {
			hasNative = true
			continue
		}
		if !hasOther && !nativeOnly {
			body, err := g.buildUpstreamBody(ri, s, s.Provider.Protocol)
			if err != nil {
				reason = err.Error()
			} else {
				ri.translated = body
				ri.translatedFields, _ = parseRouting(body)
			}
		}
		hasOther = true
	}
	if hasOther && len(ri.translated) == 0 {
		if !hasNative {
			return reason
		}
		rc.Eligible = func(s *state.Step) bool { return s.Provider.Protocol == ri.clientProto }
	}
	return ""
}

// resolveCombo maps the requested model name to a combo: the endpoint's
// pinned combo first, then an exact serves match (one map lookup), then the
// longest '*' glob pattern that matches.
func (g *Gateway) resolveCombo(ri *reqInfo) *state.Combo {
	if ri.ep.DefaultComboID != 0 {
		if c := ri.snap.Combos[ri.ep.DefaultComboID]; c != nil {
			return c
		}
	}
	if cs := ri.snap.CombosByServes[ri.modelName]; len(cs) > 0 {
		return cs[0] // deterministic: snapshot order (by id)
	}
	for _, c := range ri.snap.ComboPatterns { // sorted longest-pattern-first
		if c.Matches(ri.modelName) {
			return c
		}
	}
	return nil
}

// pushUsage queues usage + health records for the aggregator. inTok/outTok
// are the actual token counts when known.
func (g *Gateway) pushUsage(ri *reqInfo, s *state.Step, inTok, outTok int64, isErr bool) {

	var cost float64
	modelID := int64(0)
	if s != nil {
		modelID = s.Model.ID
		cost = (float64(inTok)*s.Model.InputPrice + float64(outTok)*s.Model.OutputPrice) / 1e6
	}
	g.Usage.Push(usage.Record{
		EndpointID: ri.ep.ID, ComboID: ri.combo.ID, ModelID: modelID,
		Err: isErr, InTokens: inTok, OutTokens: outTok, Cost: cost,
	})
}

// pushHealth queues a per-attempt health update (cooldowns, EWMA).
func (g *Gateway) pushHealth(key *state.Key, s *state.Step, ok bool, status int, retryAfterMS int64, ttfb int64) {
	key.Health.Apply(health.Outcome{OK: ok, Status: status, RetryAfterMS: retryAfterMS}, time.Now().UnixMilli())
	if ok && ttfb > 0 {
		s.Latency.Update(float64(ttfb))
	}
}

func (g *Gateway) recent(ri *reqInfo, model string, status int, inTok, outTok int64, ttfb int64) {
	if model == "" {
		model = ri.modelName
	}
	g.Usage.AddRecent(usage.RecentEntry{
		TimeMS: ri.start.UnixMilli(), Endpoint: ri.ep.Name, Model: model,
		Status: status, Attempts: ri.attempts, InTokens: inTok, OutTokens: outTok,
		TTFBMS: ttfb, Stream: ri.stream,
	})
}

// ---- upstream attempt ----

func (g *Gateway) attempt(ri *reqInfo, step *state.Step, key *state.Key) route.AttemptResult {
	res := g.upstreamCall(ri, step, key)
	if ri.r.Context().Err() == nil {
		g.pushHealth(key, step, res.OK, res.Status, res.RetryAfterMS, res.TTFBMS)
	}
	return res
}

func (g *Gateway) upstreamCall(ri *reqInfo, step *state.Step, key *state.Key) route.AttemptResult {
	p := step.Provider
	proto := p.Protocol // upstream protocol
	callStart := time.Now()

	// build the upstream body (model patched to the step's catalog model)
	upBody := ri.translated
	if proto == ri.clientProto {
		upBody = ri.body
		if ri.modelName != step.Model.Name {
			upBody = patchModel(ri.body, ri.modelStart, ri.modelEnd, step.Model.Name)
		}
	} else if f := ri.translatedFields; f.model != step.Model.Name {
		upBody = patchModel(upBody, f.start, f.end, step.Model.Name)
	}
	path := ri.r.URL.Path
	if proto != ri.clientProto {
		if proto == "anthropic" {
			path = "/v1/messages"
		} else {
			path = "/v1/chat/completions"
		}
	}
	target := p.URL(path)
	if proto == ri.clientProto && ri.r.URL.RawQuery != "" {
		target += "?" + ri.r.URL.RawQuery
	}
	ctx, cancel := context.WithCancelCause(ri.r.Context())
	defer cancel(nil)
	var timer *time.Timer
	if ri.stream && g.FirstTokenTimeout > 0 {
		timer = time.AfterFunc(g.FirstTokenTimeout, func() { cancel(context.DeadlineExceeded) })
		defer timer.Stop()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(upBody))
	if err != nil {
		return route.AttemptResult{OK: false, Status: 0, Err: "bad upstream url: " + err.Error()}
	}
	req.ContentLength = int64(len(upBody))
	req.Header.Set("Content-Type", "application/json")
	if ri.stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	var headers http.Header
	if proto == ri.clientProto {
		headers = ri.r.Header
	}
	p.SetHeaders(req, key.Plaintext, headers)
	resp, err := p.Client.Do(req)
	if err != nil {
		if context.Cause(ctx) == context.DeadlineExceeded {
			return route.AttemptResult{Status: 504, Err: "upstream deadline exceeded", ProviderFailure: true}
		}
		return route.AttemptResult{ProviderFailure: true, OK: false, Status: 0, Err: "upstream connect error: " + err.Error(), TTFBMS: time.Since(callStart).Milliseconds()}
	}
	defer resp.Body.Close()
	res := route.AttemptResult{ProviderFailure: resp.StatusCode >= 500, Status: resp.StatusCode, RetryAfterMS: retryAfterMS(resp.Header.Get("Retry-After")), TTFBMS: time.Since(callStart).Milliseconds()}

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return route.AttemptResult{Status: 502, Err: "unexpected upstream redirect"}
	}
	if resp.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, upstreamErrBodyLimit))
		res.Err = fmtUpstreamErr(resp.StatusCode, msg)
		if proto == ri.clientProto && json.Valid(msg) {
			res.NativeError = msg
		}
		return res
	}

	// success: forward
	inTok, outTok, fwdErr := g.forward(ri, proto, resp, callStart, timer, &res)
	if fwdErr != nil {
		res.OK = false
		res.Err = fwdErr.Error()
		res.Status = 502
		if context.Cause(ctx) == context.DeadlineExceeded {
			res.Status = 504
			res.ProviderFailure = true
		}
		var eventErr *streamFailure
		if errors.As(fwdErr, &eventErr) {
			res.Status = eventErr.status
			res.ProviderFailure = eventErr.status >= 500
			if proto == ri.clientProto && !ri.committed {
				res.NativeError = eventErr.native
			}
		}
		res.MidStream = ri.committed
		if !ri.committed {
			return res
		}
	} else {
		res.OK = true
	}
	res.Tokens = inTok + outTok
	ri.ep.QuotaUsed.Add(inTok + outTok - ri.reserved)
	ri.reserved = 0
	g.pushUsage(ri, step, inTok, outTok, !res.OK)
	g.recent(ri, step.Model.Name, res.Status, inTok, outTok, res.TTFBMS)
	return res
}

func fmtUpstreamErr(status int, body []byte) string {
	msg := strings.TrimSpace(string(body))
	if len(msg) > 512 {
		msg = msg[:512]
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	return "upstream error " + strconv.Itoa(status) + ": " + msg
}

func retryAfterMS(v string) int64 {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return int64(secs) * 1000
	}
	if t, err := http.ParseTime(v); err == nil {
		d := time.Until(t).Milliseconds()
		if d > 0 {
			return d
		}
	}
	return 0
}
