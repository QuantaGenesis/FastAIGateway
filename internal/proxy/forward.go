package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"fastgateway/internal/route"
	"fastgateway/internal/state"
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

type tokenUsage struct {
	Prompt     *int64 `json:"prompt_tokens"`
	Completion int64  `json:"completion_tokens"`
	Input      *int64 `json:"input_tokens"`
	Output     *int64 `json:"output_tokens"`
	CacheRead  int64  `json:"cache_read_input_tokens"`
	CacheWrite int64  `json:"cache_creation_input_tokens"`
}
type counts struct {
	in, out           int64
	knownIn, knownOut bool
}

func (c *counts) apply(u *tokenUsage) {
	if u == nil {
		return
	}
	if u.Prompt != nil {
		c.in = *u.Prompt
		c.out = u.Completion
		c.knownIn = true
		c.knownOut = true
	}
	if u.Input != nil {
		c.in = *u.Input + u.CacheRead + u.CacheWrite
		c.knownIn = true
	}
	if u.Output != nil {
		c.out = *u.Output
		c.knownOut = true
	}
}
func (c counts) tokens(reqLen, outLen int) (int64, int64) {
	if !c.knownIn {
		c.in = int64(reqLen) / 4
	}
	if !c.knownOut {
		c.out = int64(outLen) / 4
	}
	return c.in, c.out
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
	var envelope struct{ Usage *tokenUsage }
	if err = json.Unmarshal(body, &envelope); err != nil {
		return 0, 0, fmt.Errorf("invalid upstream JSON: %w", err)
	}
	var c counts
	c.apply(envelope.Usage)
	in, out := c.tokens(len(ri.body), len(body))
	if ri.r.URL.Path == "/v1/messages/count_tokens" {
		in, out = 0, 0
	}
	if proto != ri.clientProto {
		if proto == "anthropic" {
			body, err = translate.AnthRespToOAI(body, ri.modelName)
		} else {
			body, err = translate.OAIRespToAnth(body, ri.modelName)
		}
		if err != nil {
			return 0, 0, err
		}
	}
	commit(ri, resp, "application/json")
	_, err = ri.w.Write(body)
	return in, out, err
}

const maxEventBytes = 16 << 20

// Keep SSE framing (including CRLF and comments) intact on native routes.
func readEvent(r *bufio.Reader) (frame, payload []byte, err error) {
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

type streamEvent struct {
	Type         string
	Delta        json.RawMessage
	Error        json.RawMessage
	Usage        *tokenUsage
	Message      *struct{ Usage *tokenUsage }
	Response     *struct{ Usage *tokenUsage }
	ContentBlock *struct{ Type, Text string } `json:"content_block"`
	Item         *struct{ Type string }
	Choices      []struct {
		Delta struct {
			Content          string
			Refusal          string
			ReasoningContent string          `json:"reasoning_content"`
			ToolCalls        json.RawMessage `json:"tool_calls"`
			FunctionCall     json.RawMessage `json:"function_call"`
			Audio            json.RawMessage
		}
		FinishReason *string `json:"finish_reason"`
	}
}

func (e *streamEvent) content() bool {
	if len(e.Choices) > 0 {
		d := e.Choices[0].Delta
		return d.Content != "" || d.Refusal != "" || d.ReasoningContent != "" || len(d.ToolCalls) > 2 || len(d.FunctionCall) > 2 || len(d.Audio) > 2
	}
	if e.Type == "content_block_start" && e.ContentBlock != nil {
		return e.ContentBlock.Type != "text" || e.ContentBlock.Text != ""
	}
	if e.Type == "response.output_item.added" && e.Item != nil {
		return e.Item.Type != "message"
	}
	return e.Type == "content_block_delta" || strings.HasSuffix(e.Type, ".delta")
}

type streamFailure struct {
	status  int
	message string
	native  []byte
}

func (e *streamFailure) Error() string { return e.message }
func classifyStreamFailure(raw json.RawMessage, data []byte) *streamFailure {
	var detail struct{ Type, Code, Message string }
	_ = json.Unmarshal(raw, &detail)
	code := detail.Type
	if code == "" {
		code = detail.Code
	}
	status := 502
	switch code {
	case "rate_limit_error", "rate_limit_exceeded", "insufficient_quota":
		status = 429
	case "authentication_error", "invalid_api_key":
		status = 401
	case "permission_error":
		status = 403
	case "invalid_request_error":
		status = 400
	case "overloaded_error":
		status = 503
	}
	if detail.Message == "" {
		detail.Message = "upstream reported a stream error"
	}
	return &streamFailure{status: status, message: detail.Message, native: data}
}
func forwardStream(ri *reqInfo, proto string, resp *http.Response, start time.Time, timer *time.Timer, res *route.AttemptResult) (int64, int64, error) {
	if !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return 0, 0, fmt.Errorf("expected an upstream SSE response")
	}
	var tr translate.StreamTranslator
	if proto != ri.clientProto {
		if proto == "anthropic" {
			tr = translate.NewAnthToOAI(ri.modelName)
		} else {
			tr = translate.NewOAIToAnth(ri.modelName)
		}
	}
	reader := bufio.NewReaderSize(resp.Body, 8192)
	var pending bytes.Buffer
	var c counts
	written := 0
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
		if !ri.committed {
			return 0, 0, err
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
		in, out := c.tokens(len(ri.body), written)
		return in, out, err
	}
	for {
		frame, data, err := readEvent(reader)
		if err != nil {
			return fail(fmt.Errorf("upstream stream interrupted: %w", err), nil)
		}
		done := bytes.Equal(data, []byte("[DONE]"))
		var event streamEvent
		if len(data) > 0 && !done {
			if err = json.Unmarshal(data, &event); err != nil {
				return fail(fmt.Errorf("invalid upstream SSE payload"), nil)
			}
			if event.Type == "error" || event.Type == "response.failed" || len(event.Error) > 0 && string(event.Error) != "null" {
				var raw []byte
				if tr == nil {
					raw = frame
				}
				return fail(classifyStreamFailure(event.Error, data), raw)
			}
			c.apply(event.Usage)
			if event.Message != nil {
				c.apply(event.Message.Usage)
			}
			if event.Response != nil {
				c.apply(event.Response.Usage)
			}
			done = event.Type == "message_stop" || event.Type == "response.completed" || event.Type == "response.incomplete"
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
			if !done && !event.content() {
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
			in, out := c.tokens(len(ri.body), written)
			return in, out, err
		}
		if event.content() {
			written += len(data)
		}
		if done {
			in, out := c.tokens(len(ri.body), written)
			return in, out, nil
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
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	data := make([]modelObj, 0, len(snap.ComboServes))
	for _, name := range snap.ComboServes {
		data = append(data, modelObj{ID: name, Object: "model", OwnedBy: "fastgateway"})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}
