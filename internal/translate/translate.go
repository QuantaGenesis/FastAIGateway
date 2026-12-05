// Package translate bridges the common OpenAI Chat Completions and Anthropic
// Messages formats. Native routes bypass conversion and preserve extensions.
package translate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"fastgateway/internal/tokens"
)

type raw = json.RawMessage
type obj = map[string]any

func mustJSON(v any) raw {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// Only translate fields whose semantics we can preserve. The router can still
// select a native provider when a request uses a provider-specific extension.
func decode(b []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(out)
}

type AnthUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	CacheRead    int `json:"cache_read_input_tokens,omitempty"`
	CacheWrite   int `json:"cache_creation_input_tokens,omitempty"`
}

type OAIUsage struct {
	PromptTokens     int            `json:"prompt_tokens"`
	CompletionTokens int            `json:"completion_tokens"`
	TotalTokens      int            `json:"total_tokens"`
	PromptDetails    *promptDetails `json:"prompt_tokens_details,omitempty"`
}
type promptDetails struct {
	Cached int64 `json:"cached_tokens"`
}

func openAIUsage(c *tokens.Counts) OAIUsage {
	u := OAIUsage{PromptTokens: int(c.Input), CompletionTokens: int(c.Output), TotalTokens: int(c.Input + c.Output)}
	if read, _ := c.CacheSplit(); read > 0 {
		u.PromptDetails = &promptDetails{Cached: read}
	}
	return u
}

func anthropicUsage(c *tokens.Counts) AnthUsage {
	read, write := c.CacheSplit()
	return AnthUsage{InputTokens: int(c.Input - read - write), OutputTokens: int(c.Output), CacheRead: int(read), CacheWrite: int(write)}
}

type function struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  raw    `json:"parameters,omitempty"`
	Strict      *bool  `json:"strict,omitempty"`
}
type oaiTool struct {
	Type     string   `json:"type"`
	Function function `json:"function"`
}
type anthTool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Schema      raw    `json:"input_schema"`
	Strict      *bool  `json:"strict,omitempty"`
}
type call struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}
type oaiMessage struct {
	Role     string `json:"role"`
	Content  raw    `json:"content"`
	Calls    []call `json:"tool_calls,omitempty"`
	ResultID string `json:"tool_call_id,omitempty"`
}
type block struct {
	Type     string       `json:"type"`
	Text     string       `json:"text,omitempty"`
	ID       string       `json:"id,omitempty"`
	Name     string       `json:"name,omitempty"`
	Input    raw          `json:"input,omitempty"`
	ResultID string       `json:"tool_use_id,omitempty"`
	Content  raw          `json:"content,omitempty"`
	IsError  bool         `json:"is_error,omitempty"`
	Source   *imageSource `json:"source,omitempty"`
}

func (b block) MarshalJSON() ([]byte, error) {
	if b.Type == "text" {
		return json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{b.Type, b.Text})
	}
	type plain block
	return json.Marshal(plain(b))
}

type imageSource struct {
	Type  string `json:"type"`
	URL   string `json:"url,omitempty"`
	Media string `json:"media_type,omitempty"`
	Data  string `json:"data,omitempty"`
}
type oaiPart struct {
	Type  string `json:"type"`
	Text  string `json:"text,omitempty"`
	Image *struct {
		URL    string `json:"url"`
		Detail string `json:"detail,omitempty"`
	} `json:"image_url,omitempty"`
}

func blocks(content raw) ([]block, error) {
	if len(content) == 0 || string(content) == "null" {
		return nil, nil
	}
	if content[0] == '"' {
		var s string
		err := json.Unmarshal(content, &s)
		return []block{{Type: "text", Text: s}}, err
	}
	var bs []block
	err := decode(content, &bs)
	return bs, err
}
func oaiBlocks(content raw) ([]block, error) {
	if len(content) == 0 || content[0] != '[' {
		return blocks(content)
	}
	var parts []oaiPart
	if err := decode(content, &parts); err != nil {
		return nil, err
	}
	var bs []block
	for _, p := range parts {
		switch p.Type {
		case "text":
			bs = append(bs, block{Type: "text", Text: p.Text})
		case "image_url":
			if p.Image == nil || p.Image.Detail != "" && p.Image.Detail != "auto" {
				return nil, fmt.Errorf("image detail requires a native OpenAI provider")
			}
			src := imageSource{Type: "url", URL: p.Image.URL}
			if strings.HasPrefix(src.URL, "data:") {
				media, data, ok := strings.Cut(strings.TrimPrefix(src.URL, "data:"), ";base64,")
				if !ok {
					return nil, fmt.Errorf("invalid image data URL")
				}
				src = imageSource{Type: "base64", Media: media, Data: data}
			}
			bs = append(bs, block{Type: "image", Source: &src})
		default:
			return nil, fmt.Errorf("unsupported OpenAI content type %q", p.Type)
		}
	}
	return bs, nil
}
func textContent(bs []block) (string, error) {
	var b strings.Builder
	for _, part := range bs {
		if part.Type != "text" {
			return "", fmt.Errorf("unsupported %q in text content", part.Type)
		}
		b.WriteString(part.Text)
	}
	return b.String(), nil
}
func useBlock(c call) (block, error) {
	if c.Type != "function" || c.ID == "" || c.Function.Name == "" {
		return block{}, fmt.Errorf("invalid function call")
	}
	args := raw(strings.TrimSpace(c.Function.Arguments))
	if !json.Valid(args) || args[0] != '{' {
		return block{}, fmt.Errorf("function arguments must be a JSON object")
	}
	return block{Type: "tool_use", ID: c.ID, Name: c.Function.Name, Input: args}, nil
}
func toolCall(b block) (call, error) {
	c := call{ID: b.ID, Type: "function"}
	if b.ID == "" || b.Name == "" || len(b.Input) == 0 || b.Input[0] != '{' {
		return c, fmt.Errorf("invalid tool_use block")
	}
	c.Function.Name = b.Name
	c.Function.Arguments = string(b.Input)
	return c, nil
}

type choice struct {
	Type            string `json:"type"`
	Name            string `json:"name,omitempty"`
	DisableParallel *bool  `json:"disable_parallel_tool_use,omitempty"`
}

func OAIReqToAnth(body []byte, model string) ([]byte, error) {
	var r struct {
		Model               string
		Messages            []oaiMessage
		Stream              bool
		Temperature         *float64
		TopP                *float64 `json:"top_p"`
		MaxTokens           *int     `json:"max_tokens"`
		MaxCompletionTokens *int     `json:"max_completion_tokens"`
		Stop                raw
		Tools               []oaiTool
		ToolChoice          raw   `json:"tool_choice"`
		ParallelToolCalls   *bool `json:"parallel_tool_calls"`
		StreamOptions       *struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
		N *int
	}
	if err := decode(body, &r); err != nil {
		return nil, err
	}
	if r.N != nil && *r.N != 1 {
		return nil, fmt.Errorf("multiple choices require a native OpenAI provider")
	}
	maxTokens := 4096
	if r.MaxTokens != nil {
		maxTokens = *r.MaxTokens
	}
	if r.MaxCompletionTokens != nil {
		maxTokens = *r.MaxCompletionTokens
	}
	out := obj{"model": model, "max_tokens": maxTokens, "stream": r.Stream}
	if r.Temperature != nil {
		out["temperature"] = r.Temperature
	}
	if r.TopP != nil {
		out["top_p"] = r.TopP
	}
	if len(r.Stop) > 0 && string(r.Stop) != "null" {
		if r.Stop[0] == '"' {
			out["stop_sequences"] = []raw{r.Stop}
		} else {
			out["stop_sequences"] = r.Stop
		}
	}
	var defs []anthTool
	for _, t := range r.Tools {
		if t.Type != "function" {
			return nil, fmt.Errorf("tool %q requires native OpenAI", t.Type)
		}
		schema := t.Function.Parameters
		if len(schema) == 0 {
			schema = raw(`{"type":"object","properties":{}}`)
		}
		defs = append(defs, anthTool{t.Function.Name, t.Function.Description, schema, t.Function.Strict})
	}
	if len(defs) > 0 {
		out["tools"] = defs
	}
	if len(r.ToolChoice) > 0 || r.ParallelToolCalls != nil {
		ch := choice{Type: "auto"}
		if len(r.ToolChoice) > 0 {
			if r.ToolChoice[0] == '"' {
				var v string
				json.Unmarshal(r.ToolChoice, &v)
				switch v {
				case "required":
					ch.Type = "any"
				case "auto", "none":
					ch.Type = v
				default:
					return nil, fmt.Errorf("unknown tool choice")
				}
			} else {
				var t oaiTool
				if err := decode(r.ToolChoice, &t); err != nil || t.Type != "function" || t.Function.Name == "" {
					return nil, fmt.Errorf("invalid function choice")
				}
				ch.Type = "tool"
				ch.Name = t.Function.Name
			}
		}
		if r.ParallelToolCalls != nil && ch.Type != "none" {
			v := !*r.ParallelToolCalls
			ch.DisableParallel = &v
		}
		out["tool_choice"] = ch
	}
	var msgs []obj
	var system []block
	for _, m := range r.Messages {
		bs, err := oaiBlocks(m.Content)
		if err != nil {
			return nil, err
		}
		switch m.Role {
		case "system", "developer":
			if _, err := textContent(bs); err != nil {
				return nil, err
			}
			system = append(system, bs...)
			continue
		case "tool":
			if m.ResultID == "" {
				return nil, fmt.Errorf("missing tool_call_id")
			}
			bs = []block{{Type: "tool_result", ResultID: m.ResultID, Content: mustJSON(bs)}}
			m.Role = "user"
		case "assistant":
			for _, c := range m.Calls {
				b, err := useBlock(c)
				if err != nil {
					return nil, err
				}
				bs = append(bs, b)
			}
		case "user":
		default:
			return nil, fmt.Errorf("unsupported OpenAI role %q", m.Role)
		}
		// Anthropic groups parallel tool results in a single user turn.
		if len(msgs) > 0 && msgs[len(msgs)-1]["role"] == m.Role {
			last := msgs[len(msgs)-1]
			last["content"] = append(last["content"].([]block), bs...)
		} else {
			msgs = append(msgs, obj{"role": m.Role, "content": bs})
		}
	}
	if len(system) > 0 {
		out["system"] = system
	}
	out["messages"] = msgs
	return json.Marshal(out)
}

func AnthReqToOAI(body []byte, model string) ([]byte, error) {
	var r struct {
		Model    string
		System   raw
		Messages []struct {
			Role    string
			Content raw
		}
		Stream        bool
		Temperature   *float64
		TopP          *float64 `json:"top_p"`
		MaxTokens     int      `json:"max_tokens"`
		StopSequences []string `json:"stop_sequences"`
		Tools         []anthTool
		ToolChoice    *choice `json:"tool_choice"`
	}
	if err := decode(body, &r); err != nil {
		return nil, err
	}
	out := obj{"model": model, "stream": r.Stream, "max_tokens": r.MaxTokens}
	if r.Stream {
		out["stream_options"] = obj{"include_usage": true}
	}
	if r.Temperature != nil {
		out["temperature"] = r.Temperature
	}
	if r.TopP != nil {
		out["top_p"] = r.TopP
	}
	if len(r.StopSequences) > 0 {
		out["stop"] = r.StopSequences
	}
	var defs []oaiTool
	for _, t := range r.Tools {
		defs = append(defs, oaiTool{"function", function{t.Name, t.Description, t.Schema, t.Strict}})
	}
	if len(defs) > 0 {
		out["tools"] = defs
	}
	if c := r.ToolChoice; c != nil {
		switch c.Type {
		case "any":
			out["tool_choice"] = "required"
		case "auto", "none":
			out["tool_choice"] = c.Type
		case "tool":
			out["tool_choice"] = obj{"type": "function", "function": obj{"name": c.Name}}
		default:
			return nil, fmt.Errorf("unsupported Anthropic tool choice")
		}
		if c.DisableParallel != nil {
			out["parallel_tool_calls"] = !*c.DisableParallel
		}
	}
	var msgs []oaiMessage
	if len(r.System) > 0 {
		bs, err := blocks(r.System)
		if err != nil {
			return nil, err
		}
		v, err := textContent(bs)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, oaiMessage{Role: "system", Content: mustJSON(v)})
	}
	for _, m := range r.Messages {
		if m.Role != "user" && m.Role != "assistant" {
			return nil, fmt.Errorf("invalid Anthropic role")
		}
		bs, err := blocks(m.Content)
		if err != nil {
			return nil, err
		}
		msg := oaiMessage{Role: m.Role}
		var parts []obj
		for _, b := range bs {
			switch b.Type {
			case "text":
				parts = append(parts, obj{"type": "text", "text": b.Text})
			case "image":
				if b.Source == nil {
					return nil, fmt.Errorf("missing image source")
				}
				src := b.Source.URL
				switch b.Source.Type {
				case "url":
				case "base64":
					src = "data:" + b.Source.Media + ";base64," + b.Source.Data
				default:
					return nil, fmt.Errorf("unsupported image source")
				}
				parts = append(parts, obj{"type": "image_url", "image_url": obj{"url": src}})
			case "tool_use":
				c, err := toolCall(b)
				if err != nil {
					return nil, err
				}
				msg.Calls = append(msg.Calls, c)
			case "tool_result":
				if b.IsError {
					return nil, fmt.Errorf("tool_result is_error requires a native Anthropic provider")
				}
				bs, err := blocks(b.Content)
				if err != nil {
					return nil, err
				}
				v, err := textContent(bs)
				if err != nil {
					return nil, err
				}
				msgs = append(msgs, oaiMessage{Role: "tool", ResultID: b.ResultID, Content: mustJSON(v)})
			default:
				return nil, fmt.Errorf("block %q requires a native Anthropic provider", b.Type)
			}
		}
		if len(parts) == 1 && parts[0]["type"] == "text" {
			msg.Content = mustJSON(parts[0]["text"])
		} else if len(parts) > 0 {
			msg.Content = mustJSON(parts)
		}
		if len(parts) > 0 || len(msg.Calls) > 0 || len(bs) == 0 {
			msgs = append(msgs, msg)
		}
	}
	out["messages"] = msgs
	return json.Marshal(out)
}

// Response uses the same finalized totals as the gateway's usage record.
func Response(body []byte, proto, model string, counts tokens.Counts) ([]byte, error) {
	if proto == "anthropic" {
		return anthRespToOAI(body, model, &counts)
	}
	return oaiRespToAnth(body, model, &counts)
}

func AnthRespToOAI(body []byte, model string) ([]byte, error) {
	return anthRespToOAI(body, model, nil)
}
func anthRespToOAI(body []byte, model string, counts *tokens.Counts) ([]byte, error) {
	var r struct {
		ID         string
		Type       string
		Content    []block
		StopReason string `json:"stop_reason"`
		Usage      *tokens.Report
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	if r.Type != "message" {
		return nil, fmt.Errorf("expected an Anthropic message")
	}
	msg := oaiMessage{Role: "assistant"}
	var text strings.Builder
	for _, b := range r.Content {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "tool_use":
			c, err := toolCall(b)
			if err != nil {
				return nil, err
			}
			msg.Calls = append(msg.Calls, c)
		default:
			return nil, fmt.Errorf("unrepresentable Anthropic response block %q", b.Type)
		}
	}
	if text.Len() > 0 || len(msg.Calls) == 0 {
		msg.Content = mustJSON(text.String())
	}
	if counts == nil {
		c := r.Usage.Counts()
		counts = &c
	}
	return json.Marshal(obj{"id": r.ID, "object": "chat.completion", "created": time.Now().Unix(), "model": model, "choices": []obj{{"index": 0, "message": msg, "finish_reason": anthStopToOAI(r.StopReason)}}, "usage": openAIUsage(counts)})
}
func OAIRespToAnth(body []byte, model string) ([]byte, error) {
	return oaiRespToAnth(body, model, nil)
}
func oaiRespToAnth(body []byte, model string, counts *tokens.Counts) ([]byte, error) {
	var r struct {
		ID      string
		Choices []struct {
			Message struct {
				oaiMessage
				Refusal string
			}
			FinishReason string `json:"finish_reason"`
		}
		Usage *tokens.Report
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	if len(r.Choices) != 1 {
		return nil, fmt.Errorf("expected one OpenAI choice")
	}
	ch := r.Choices[0]
	bs, err := oaiBlocks(ch.Message.Content)
	if err != nil {
		return nil, err
	}
	if ch.Message.Refusal != "" {
		bs = append(bs, block{Type: "text", Text: ch.Message.Refusal})
	}
	for _, c := range ch.Message.Calls {
		b, err := useBlock(c)
		if err != nil {
			return nil, err
		}
		bs = append(bs, b)
	}
	if bs == nil {
		bs = []block{}
	}
	if counts == nil {
		c := r.Usage.Counts()
		counts = &c
	}
	return json.Marshal(obj{"id": r.ID, "type": "message", "role": "assistant", "model": model, "content": bs, "stop_reason": oaiStopToAnth(ch.FinishReason), "stop_sequence": nil, "usage": anthropicUsage(counts)})
}
func anthStopToOAI(s string) string {
	switch s {
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default:
		return "stop"
	}
}
func oaiStopToAnth(s string) string {
	switch s {
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "content_filter":
		return "refusal"
	default:
		return "end_turn"
	}
}
