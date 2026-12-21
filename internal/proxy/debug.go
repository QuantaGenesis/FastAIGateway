// Debug capture for the admin playground. The playground runs a real request
// through handleChat in-process; a DebugCapture travels in the request
// context and records per-attempt raw upstream traffic and timings. It is
// nil on the normal hot path, so capture code is guarded and free otherwise.
// Credentials are never captured: request/response bodies contain none, and
// auth headers are not recorded.
package proxy

import (
	"bytes"
	"context"
	"net/http"
	"sync"
	"time"
)

// debugCaptureLimit bounds one recorded body (request or response). Chat
// round trips are far smaller; oversized bodies are stored truncated.
const debugCaptureLimit = 64 << 10

type debugCtxKeyType struct{}

var debugCtxKey debugCtxKeyType

// DebugAttempt is one upstream attempt as recorded for the playground.
type DebugAttempt struct {
	Provider     string
	ProxyName    string
	Protocol     string
	Model        string
	KeyID        int64
	URL          string
	RequestBody  []byte
	ResponseBody []byte
	Truncated    bool
	Err          string
	Status       int
	TTFBMS       int64 // server -> provider first byte
	TotalMS      int64 // full upstream round trip
}

// DebugCapture accumulates attempts for one playground request. Attempts
// within a request are strictly sequential, so a current pointer is enough
// to associate response bodies recorded inside forward with their attempt.
type DebugCapture struct {
	mu       sync.Mutex
	KeyPin   int64
	attempts []*DebugAttempt
	cur      *DebugAttempt

	// ResolvedComboID is the combo the hot path actually selected — may
	// differ from the one the operator picked when the endpoint key pins
	// another combo or a wildcard pattern matched first.
	ResolvedComboID int64
}

// debugFrom extracts the capture from a request context (nil when absent).
func debugFrom(ctx context.Context) *DebugCapture {
	dbg, _ := ctx.Value(debugCtxKey).(*DebugCapture)
	return dbg
}

// Begin records the request of one upstream attempt and makes it current.
func (c *DebugCapture) Begin(provider, protocol, model string, keyID int64, url string, body []byte) *DebugAttempt {
	if c == nil {
		return nil
	}
	a := &DebugAttempt{Provider: provider, Protocol: protocol, Model: model, KeyID: keyID, URL: url}
	a.RequestBody, a.Truncated = appendCaptured(nil, body, false)
	c.mu.Lock()
	c.attempts = append(c.attempts, a)
	c.cur = a
	c.mu.Unlock()
	return a
}

// CaptureResponse records the upstream body before translation. A stream
// arrives one complete event at a time, including the failed attempts.
func (c *DebugCapture) CaptureResponse(body []byte) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cur == nil {
		return
	}
	c.cur.ResponseBody, c.cur.Truncated = appendCaptured(c.cur.ResponseBody, body, c.cur.Truncated)
}

// Finish seals the current attempt with its outcome and timings.
func (c *DebugCapture) Finish(status int, ttfbMS, totalMS int64, err string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cur == nil {
		return
	}
	c.cur.Status = status
	c.cur.TTFBMS = ttfbMS
	c.cur.TotalMS = totalMS
	c.cur.Err = err
	c.cur = nil
}

// Attempts returns a snapshot of the recorded attempts.
func (c *DebugCapture) Attempts() []*DebugAttempt {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*DebugAttempt(nil), c.attempts...)
}

func appendCaptured(dst, data []byte, truncated bool) ([]byte, bool) {
	n := min(len(data), debugCaptureLimit-len(dst))
	return append(dst, data[:n]...), truncated || n < len(data)
}

// captureWriter is the client side of an in-process playground request: it
// records status, headers, and the exact bytes handleChat writes.
type captureWriter struct {
	hdr       http.Header
	body      []byte
	code      int
	truncated bool
	onChunk   func([]byte) error
}

func (w *captureWriter) Header() http.Header  { return w.hdr }
func (w *captureWriter) WriteHeader(code int) { w.code = code }
func (w *captureWriter) Flush()               {}

// Only delivered bytes reach the browser. In particular, a failed upstream's
// preamble stays in its attempt log even if the next upstream succeeds.
func (w *captureWriter) Write(b []byte) (int, error) {
	if w.hdr.Get("Content-Type") != "text/event-stream" {
		w.body = append(w.body, b...)
		return len(b), nil
	}
	w.body, w.truncated = appendCaptured(w.body, b, w.truncated)
	if w.onChunk != nil {
		if err := w.onChunk(b); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

// PlaygroundAttempt is the playground JSON view of one upstream attempt.
type PlaygroundAttempt struct {
	Provider     string `json:"provider"`
	ProxyName    string `json:"proxy_name,omitempty"`
	Protocol     string `json:"protocol"`
	Model        string `json:"model"`
	KeyID        int64  `json:"key_id"`
	URL          string `json:"url"`
	RequestBody  string `json:"request_body"`
	ResponseBody string `json:"response_body,omitempty"`
	Truncated    bool   `json:"truncated,omitempty"`
	Err          string `json:"err,omitempty"`
	Status       int    `json:"status"`
	TTFBMS       int64  `json:"ttfb_ms"`
	TotalMS      int64  `json:"total_ms"`
}

// PlaygroundResult is what one playground round trip produced.
type PlaygroundResult struct {
	Status          int                 `json:"status"` // status the gateway returned
	ContentType     string              `json:"content_type,omitempty"`
	ResponseBody    string              `json:"response_body"`
	Truncated       bool                `json:"truncated,omitempty"`
	GatewayMS       int64               `json:"gateway_ms"` // end-to-end through the gateway
	ResolvedComboID int64               `json:"resolved_combo_id"`
	Attempts        []PlaygroundAttempt `json:"attempts"`
}

// PlaygroundChat executes one synthetic chat request through the real hot
// path (auth, admission control, limits, quota, routing, failover,
// translation) and captures the raw upstream traffic. apiKey is the
// plaintext system (endpoint) key; it is used only for the Authorization
// header and never included in the result. pinKeyID, when non-zero, pins the
// upstream provider key. onChunk receives committed OpenAI SSE frames.
func (g *Gateway) PlaygroundChat(ctx context.Context, apiKey string, body []byte, pinKeyID int64, onChunk func([]byte) error) (*PlaygroundResult, error) {
	dbg := &DebugCapture{KeyPin: pinKeyID}
	req, err := http.NewRequestWithContext(context.WithValue(ctx, debugCtxKey, dbg),
		http.MethodPost, "http://fastgateway.internal/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)

	rec := &captureWriter{hdr: make(http.Header), onChunk: onChunk}
	start := time.Now()
	g.handleChat("openai")(rec, req)

	res := &PlaygroundResult{
		Status:          rec.code,
		ContentType:     rec.hdr.Get("Content-Type"),
		ResponseBody:    string(rec.body),
		Truncated:       rec.truncated,
		GatewayMS:       time.Since(start).Milliseconds(),
		ResolvedComboID: dbg.ResolvedComboID,
		Attempts:        make([]PlaygroundAttempt, 0, len(dbg.attempts)),
	}
	if res.Status == 0 {
		res.Status = http.StatusOK // implicit 200 when WriteHeader was never called
	}
	for _, a := range dbg.Attempts() {
		res.Attempts = append(res.Attempts, PlaygroundAttempt{
			Provider: a.Provider, ProxyName: a.ProxyName, Protocol: a.Protocol, Model: a.Model, KeyID: a.KeyID, URL: a.URL,
			RequestBody: string(a.RequestBody), ResponseBody: string(a.ResponseBody),
			Truncated: a.Truncated, Err: a.Err, Status: a.Status,
			TTFBMS: a.TTFBMS, TotalMS: a.TotalMS,
		})
	}
	return res, nil
}
