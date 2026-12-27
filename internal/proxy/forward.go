package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"fastgateway/internal/crypto"
	"fastgateway/internal/route"
	"fastgateway/internal/state"
	"fastgateway/internal/tokens"
	"fastgateway/internal/translate"
)

func (g *Gateway) buildUpstreamBody(ri *reqInfo, step *state.Step, proto string) ([]byte, error) {
	if proto == "anthropic" {
		return translate.OAIReqToAnth(ri.body, step.Model.Name)
	}
	return translate.AnthReqToOAI(ri.body, step.Model.Name)
}
func commit(ri *reqInfo, resp *http.Response, ct string) {
	if ri.committed {
		return
	}
	for _, key := range []string{"Request-Id", "X-Request-Id", "OpenAI-Processing-Ms", "Retry-After"} {
		if v := resp.Header.Get(key); v != "" {
			ri.w.Header().Set(key, v)
		}
	}
	ri.w.Header().Set("Content-Type", ct)
	ri.w.WriteHeader(resp.StatusCode)
	ri.committed = true
}

// Complete missing counters only when returning usage. Before a response is
// committed a failed attempt charges only explicitly reported tokens.
func (ri *reqInfo) settleCounts(c tokens.Counts, text *generatedText, estimate bool) tokens.Counts {
	if estimate && !c.HasInput {
		body := ri.upstreamBody
		if body == nil {
			body = ri.body
		}
		c.Input = max(c.Input, tokens.PromptEstimate(ri.upstreamModel, body))
	}
	if estimate && !c.HasOutput {
		c.Output = max(c.Output, text.count(ri.upstreamModel))
	}
	ri.metered = c
	ri.attemptEstimated = estimate && (!c.HasInput || !c.HasOutput)
	return c
}

func (g *Gateway) forward(ri *reqInfo, proto string, resp *http.Response, start time.Time, timer *time.Timer, res *route.AttemptResult) (int64, int64, error) {
	if ri.stream {
		return forwardStream(ri, proto, resp, start, timer, res)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, nonStreamRespLimit+1))
	if err != nil {
		return 0, 0, err
	}
	if len(body) > nonStreamRespLimit {
		return 0, 0, fmt.Errorf("upstream response too large")
	}
	if ri.debug != nil {
		ri.debug.CaptureResponse(body)
	}
	var envelope struct {
		Usage  *tokens.Report
		Status string
		Error  json.RawMessage
	}
	if err = json.Unmarshal(body, &envelope); err != nil {
		return 0, 0, fmt.Errorf("invalid upstream JSON: %w", err)
	}
	reported := envelope.Usage.Counts()
	if populated(envelope.Error) || ri.r.URL.Path == "/v1/responses" && envelope.Status == "failed" {
		ri.settleCounts(reported, nil, false)
		return reported.Input, reported.Output, classifyUpstreamError(envelope.Error, body)
	}
	var text generatedText
	switch ri.r.URL.Path {
	case "/v1/messages/count_tokens":
		reported = tokens.Counts{HasInput: true, HasOutput: true}
	case "/v1/embeddings":
		reported.Output, reported.HasOutput = 0, true
	default:
		if !reported.HasOutput {
			responseText(body, &text)
		}
	}
	c := ri.settleCounts(reported, &text, true)
	if proto != ri.clientProto {
		body, err = translate.Response(body, proto, ri.modelName, c)
		if err != nil {
			// Translation failed before delivery. Keep only provider-reported usage.
			ri.settleCounts(reported, nil, false)
			return reported.Input, reported.Output, err
		}
	}
	commit(ri, resp, "application/json")
	_, err = ri.w.Write(body)
	return c.Input, c.Output, err
}

const maxEventBytes = 16 << 20

// Keep SSE framing (including CRLF and comments) intact on native routes.
func readEvent(r *bufio.Reader, scratch []byte) (frame, payload []byte, err error) {
	frame = scratch[:0]
	lineStart := 0
	for {
		chunk, e := r.ReadSlice('\n')
		if len(frame)+len(chunk) > maxEventBytes {
			return nil, nil, fmt.Errorf("upstream SSE event too large")
		}
		frame = append(frame, chunk...)
		if e == bufio.ErrBufferFull {
			continue
		}
		if e != nil && e != io.EOF {
			return nil, nil, e
		}
		line := frame[lineStart:]
		lineStart = len(frame)
		if !bytes.Equal(line, []byte("\n")) && !bytes.Equal(line, []byte("\r\n")) && e != io.EOF {
			continue
		}
		if len(frame) == 0 {
			return nil, nil, io.EOF
		}
		var joined []byte
		for field := range bytes.SplitSeq(frame, []byte("\n")) {
			field = bytes.TrimSuffix(field, []byte("\r"))
			value, ok := bytes.CutPrefix(field, []byte("data:"))
			if !ok {
				continue
			}
			value = bytes.TrimPrefix(value, []byte(" "))
			if payload == nil {
				payload = value
				continue
			}
			if joined == nil {
				joined = append(make([]byte, 0, len(frame)), payload...)
			}
			joined = append(joined, '\n')
			joined = append(joined, value...)
		}
		if joined != nil {
			payload = joined
		}
		return frame, payload, nil
	}
}

type upstreamFailure struct {
	status  int
	message string
	native  []byte
}

func (e *upstreamFailure) Error() string { return e.message }
func classifyUpstreamError(raw json.RawMessage, data []byte) *upstreamFailure {
	var detail struct{ Type, Code, Message string }
	_ = json.Unmarshal(raw, &detail)
	status := 502
	for _, code := range []string{detail.Code, detail.Type} {
		switch code {
		case "rate_limit_error", "rate_limit_exceeded", "insufficient_quota":
			status = 429
		case "authentication_error", "invalid_api_key":
			status = 401
		case "permission_error", "permission_denied":
			status = 403
		case "invalid_request_error", "context_length_exceeded":
			status = 400
		case "overloaded_error":
			status = 503
		default:
			continue
		}
		break
	}
	if detail.Message == "" {
		detail.Message = "upstream reported an error"
	}
	return &upstreamFailure{status: status, message: detail.Message, native: data}
}
func forwardStream(ri *reqInfo, proto string, resp *http.Response, start time.Time, timer *time.Timer, res *route.AttemptResult) (int64, int64, error) {
	if !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		if ri.debug != nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, debugCaptureLimit+1))
			ri.debug.CaptureResponse(body)
		}
		return 0, 0, fmt.Errorf("expected an upstream SSE response")
	}
	var reported tokens.Accumulator
	var c tokens.Counts
	var tr translate.StreamTranslator
	if proto != ri.clientProto {
		tr = translate.NewStream(proto, ri.modelName, &c)
	}
	reader := bufio.NewReaderSize(resp.Body, 8192)
	var pending bytes.Buffer
	var scratch []byte
	var generated generatedText
	controller := http.NewResponseController(ri.w)
	write := func(b []byte) error {
		if len(b) == 0 {
			return nil
		}
		commit(ri, resp, "text/event-stream")
		deadline := time.Now().Add(30 * time.Second)
		if d, ok := ri.r.Context().Deadline(); ok && d.Before(deadline) {
			deadline = d
		}
		_ = controller.SetWriteDeadline(deadline)
		defer controller.SetWriteDeadline(time.Time{})
		if _, err := ri.w.Write(b); err != nil {
			return err
		}
		return controller.Flush()
	}
	fail := func(err error, raw []byte) (int64, int64, error) {
		c = ri.settleCounts(reported.Totals(), &generated, ri.committed)
		if !ri.committed {
			return c.Input, c.Output, err
		}
		if raw == nil {
			detail := map[string]string{"type": "api_error", "message": err.Error()}
			var event any = map[string]any{"error": detail}
			prefix := "data: "
			if ri.clientProto == "anthropic" {
				prefix = "event: error\ndata: "
				event = map[string]any{"type": "error", "error": detail}
			}
			if ri.r.URL.Path == "/v1/responses" {
				prefix = "event: error\ndata: "
				event = map[string]any{"type": "error", "message": err.Error(), "code": "server_error", "param": nil}
			}
			b, _ := json.Marshal(event)
			raw = []byte(prefix + string(b) + "\n\n")
		}
		write(raw)
		return c.Input, c.Output, err
	}
	var event streamEvent
	for {
		frame, data, err := readEvent(reader, scratch)
		if cap(frame) <= 64<<10 {
			scratch = frame
		} else {
			scratch = nil
		}
		if err != nil {
			return fail(fmt.Errorf("upstream stream interrupted: %w", err), nil)
		}
		if ri.debug != nil {
			ri.debug.CaptureResponse(frame)
		}
		done := bytes.Equal(data, []byte("[DONE]"))
		// Clear reused elements: encoding/json preserves omitted struct fields.
		choices := event.Choices
		if cap(choices) > 32 {
			choices = nil
		}
		clear(choices)
		event = streamEvent{Choices: choices[:0]}
		hasContent := false
		if len(data) > 0 && !done {
			if err = json.Unmarshal(data, &event); err != nil {
				return fail(fmt.Errorf("invalid upstream SSE payload"), nil)
			}
			reported.Apply(event.Usage)
			if event.Message != nil {
				reported.Apply(event.Message.Usage)
				// Anthropic's initial output count is provisional.
				if event.Type == "message_start" {
					reported.Message.HasOutput = false
				}
			}
			responseStatus := ""
			rawError := event.Error
			if event.Response != nil {
				reported.Apply(event.Response.Usage)
				responseStatus = event.Response.Status
				if populated(event.Response.Error) {
					rawError = event.Response.Error
				}
			}
			if event.Type == "error" || event.Type == "response.failed" || event.Type == "response.error" || responseStatus == "failed" || populated(rawError) {
				if !populated(rawError) {
					rawError = data
				}
				var raw []byte
				if tr == nil {
					raw = frame
				}
				return fail(classifyUpstreamError(rawError, data), raw)
			}
			hasContent = event.observe(&generated)
			done = event.Type == "message_stop" || event.Type == "response.completed" || event.Type == "response.incomplete" || event.Type == "response.done" || event.Type == "response.cancelled" || event.Type == "response.canceled"
		}
		if done || tr != nil && event.Type == "message_delta" {
			c = ri.settleCounts(reported.Totals(), &generated, true)
		} else if tr != nil {
			c = reported.Totals()
		}
		output := frame
		if tr != nil {
			output = nil
			if done {
				output = tr.Finish()
			} else if len(data) > 0 {
				output = tr.Feed(data)
			}
			if err = tr.Err(); err != nil {
				return fail(err, nil)
			}
		}
		if !ri.committed {
			if pending.Len()+len(output) > maxEventBytes {
				return fail(fmt.Errorf("upstream SSE preamble too large"), nil)
			}
			pending.Write(output)
			if !done && !hasContent {
				continue
			}
			if timer != nil && !timer.Stop() {
				return fail(fmt.Errorf("first token deadline exceeded"), nil)
			}
			timer = nil
			res.TTFBMS = time.Since(start).Milliseconds()
			output = pending.Bytes()
		}
		if err = write(output); err != nil {
			c = ri.settleCounts(reported.Totals(), &generated, ri.committed)
			return c.Input, c.Output, err
		}
		if done {
			return c.Input, c.Output, nil
		}
	}
}

// ---- /v1/models: gateway model list ----

func (g *Gateway) handleModels(w http.ResponseWriter, r *http.Request) {
	snap := g.State.Load()
	if snap == nil {
		writeErr(w, "openai", http.StatusServiceUnavailable, "gateway not ready")
		return
	}
	type modelObj struct {
		ID                  string   `json:"id"`
		Object              string   `json:"object"`
		OwnedBy             string   `json:"owned_by"`
		ContextLength       int      `json:"context_length,omitempty"`
		MaxCompletionTokens int      `json:"max_completion_tokens,omitempty"`
		InputModalities     []string `json:"input_modalities,omitempty"`
	}
	// Preserve public discovery, but report the route the caller will
	// actually use when a client key pins a default combo.
	names := snap.ComboServes
	var pin int64
	if key := extractKey(r); key != "" {
		if ep := snap.KeyHash[crypto.HashKey(key)]; ep != nil && ep.Enabled {
			pin = ep.DefaultComboID
			if len(ep.AllowedModels) > 0 {
				// An allowlist may include concrete names served by a wildcard.
				names = slices.Sorted(maps.Keys(ep.AllowedModels))
			}
		}
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("Vary", "Authorization, X-Api-Key")
	data := make([]modelObj, 0, len(names))
	for _, name := range names {
		combo := snap.ResolveCombo(pin, name)
		if combo == nil || name == "" {
			continue
		}
		data = append(data, modelObj{ID: name, Object: "model", OwnedBy: "fastgateway",
			ContextLength: combo.Limits.ContextWindow, MaxCompletionTokens: combo.Limits.MaxOutputTokens,
			InputModalities: combo.InputModalities})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}
