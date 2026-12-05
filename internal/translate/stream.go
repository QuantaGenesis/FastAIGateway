package translate

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"fastgateway/internal/tokens"
)

type StreamTranslator interface {
	Feed([]byte) []byte
	Finish() []byte
	Err() error
}

// The gateway supplies one settled usage view for the client and the ledger.
func NewStream(upstream, model string, counts *tokens.Counts) StreamTranslator {
	if upstream == "anthropic" {
		t := NewAnthToOAI(model)
		t.shared = counts
		return t
	}
	t := NewOAIToAnth(model)
	t.shared = counts
	return t
}

type streamUsage struct {
	local  tokens.Accumulator
	counts tokens.Counts
	shared *tokens.Counts
}

func (s *streamUsage) observe(report *tokens.Report) *tokens.Counts {
	if s.shared != nil {
		return s.shared
	}
	s.local.Apply(report)
	s.counts = s.local.Totals()
	return &s.counts
}

type AnthToOAI struct {
	publicModel, id string
	created         int64
	streamUsage
	tools map[int]int
	err   error
}

func NewAnthToOAI(model string) *AnthToOAI {
	return &AnthToOAI{publicModel: model, created: time.Now().Unix(), tools: map[int]int{}}
}
func (t *AnthToOAI) Err() error        { return t.err }
func (t *AnthToOAI) InputTokens() int  { return int(t.observe(nil).Input) }
func (t *AnthToOAI) OutputTokens() int { return int(t.observe(nil).Output) }
func (t *AnthToOAI) Feed(data []byte) []byte {
	var ev struct {
		Type    string
		Index   int
		Message struct {
			ID    string
			Usage *tokens.Report
		}
		ContentBlock block `json:"content_block"`
		Delta        struct {
			Type, Text  string
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		}
		Usage *tokens.Report
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		t.err = err
		return nil
	}
	delta := obj{}
	var reason any
	var usage any
	switch ev.Type {
	case "message_start":
		t.id = ev.Message.ID
		t.observe(ev.Message.Usage)
		delta["role"] = "assistant"
	case "content_block_start":
		b := ev.ContentBlock
		switch b.Type {
		case "text":
			if b.Text == "" {
				return nil
			}
			delta["content"] = b.Text
		case "tool_use":
			i := len(t.tools)
			t.tools[ev.Index] = i
			delta["tool_calls"] = []obj{{"index": i, "id": b.ID, "type": "function", "function": obj{"name": b.Name, "arguments": ""}}}
		default:
			t.err = fmt.Errorf("unsupported streaming block %q", b.Type)
			return nil
		}
	case "content_block_delta":
		switch ev.Delta.Type {
		case "text_delta":
			delta["content"] = ev.Delta.Text
		case "input_json_delta":
			i, ok := t.tools[ev.Index]
			if !ok {
				t.err = fmt.Errorf("unknown tool index")
				return nil
			}
			delta["tool_calls"] = []obj{{"index": i, "function": obj{"arguments": ev.Delta.PartialJSON}}}
		default:
			t.err = fmt.Errorf("unsupported streaming delta %q", ev.Delta.Type)
			return nil
		}
	case "message_delta":
		reason = anthStopToOAI(ev.Delta.StopReason)
		c := t.observe(ev.Usage)
		usage = openAIUsage(c)
	default:
		return nil
	}
	ch := obj{"id": t.id, "model": t.publicModel, "created": t.created, "object": "chat.completion.chunk", "choices": []obj{{"index": 0, "delta": delta, "finish_reason": reason}}}
	if usage != nil {
		ch["usage"] = usage
	}
	return append(append([]byte("data: "), mustJSON(ch)...), '\n', '\n')
}
func (t *AnthToOAI) Finish() []byte { return []byte("data: [DONE]\n\n") }

type toolDelta struct {
	Index    int
	ID       string
	Function struct{ Name, Arguments string }
}
type streamTool struct {
	id, name  string
	arguments strings.Builder
	opened    bool
}
type OAIToAnth struct {
	model, id, reason string
	started, textOpen bool
	blockIndex        int
	tools             []*streamTool
	pendingBytes      int
	streamUsage
	out []byte
	err error
}

func NewOAIToAnth(model string) *OAIToAnth { return &OAIToAnth{model: model} }
func (t *OAIToAnth) Err() error            { return t.err }
func (t *OAIToAnth) emit(event string, o obj) {
	o["type"] = event
	t.out = append(t.out, "event: "...)
	t.out = append(t.out, event...)
	t.out = append(t.out, "\ndata: "...)
	t.out = append(t.out, mustJSON(o)...)
	t.out = append(t.out, '\n', '\n')
}
func (t *OAIToAnth) closeBlock() {
	t.emit("content_block_stop", obj{"index": t.blockIndex})
	t.blockIndex++
}
func (t *OAIToAnth) openTool(tool *streamTool) {
	if tool.opened {
		return
	}
	t.emit("content_block_start", obj{"index": t.blockIndex, "content_block": obj{"type": "tool_use", "id": tool.id, "name": tool.name, "input": obj{}}})
	tool.opened = true
}
func (t *OAIToAnth) args(s string) {
	if s != "" {
		t.emit("content_block_delta", obj{"index": t.blockIndex, "delta": obj{"type": "input_json_delta", "partial_json": s}})
	}
}
func (t *OAIToAnth) Feed(data []byte) []byte {
	t.out = t.out[:0]
	var ch struct {
		ID      string
		Usage   *tokens.Report
		Choices []struct {
			Index int
			Delta struct {
				Content   string
				ToolCalls []toolDelta `json:"tool_calls"`
				Refusal   string
			}
			FinishReason string `json:"finish_reason"`
		}
	}
	if err := json.Unmarshal(data, &ch); err != nil {
		t.err = err
		return nil
	}
	counts := t.observe(ch.Usage)
	if !t.started {
		t.started = true
		t.id = ch.ID
		t.emit("message_start", obj{"message": obj{"id": ch.ID, "type": "message", "role": "assistant", "model": t.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": anthropicUsage(counts)}})
	}
	for _, c := range ch.Choices {
		if c.Index != 0 {
			t.err = fmt.Errorf("multiple streaming choices")
			return nil
		}
		text := c.Delta.Content + c.Delta.Refusal
		if text != "" {
			if len(t.tools) > 0 {
				t.err = fmt.Errorf("interleaved text after a tool call")
				return nil
			}
			if !t.textOpen {
				t.emit("content_block_start", obj{"index": t.blockIndex, "content_block": obj{"type": "text", "text": ""}})
				t.textOpen = true
			}
			t.emit("content_block_delta", obj{"index": t.blockIndex, "delta": obj{"type": "text_delta", "text": text}})
		}
		for _, d := range c.Delta.ToolCalls {
			if t.textOpen {
				t.closeBlock()
				t.textOpen = false
			}
			if d.Index < 0 || d.Index > len(t.tools) || d.Index >= 1024 {
				t.err = fmt.Errorf("unexpected tool index")
				return nil
			}
			if d.Index == len(t.tools) {
				t.tools = append(t.tools, &streamTool{})
			}
			tool := t.tools[d.Index]
			tool.id += d.ID
			tool.name += d.Function.Name
			if d.Index == 0 && tool.id != "" && tool.name != "" && d.Function.Arguments != "" {
				t.openTool(tool)
				t.args(tool.arguments.String())
				tool.arguments.Reset()
				t.args(d.Function.Arguments)
			} else {
				t.pendingBytes += len(d.Function.Arguments) + len(d.Function.Name) + len(d.ID)
				if t.pendingBytes > 8<<20 {
					t.err = fmt.Errorf("tool call buffer limit exceeded")
					return nil
				}
				tool.arguments.WriteString(d.Function.Arguments)
			}
		}
		if c.FinishReason != "" {
			t.reason = oaiStopToAnth(c.FinishReason)
		}
	}
	return t.out
}
func (t *OAIToAnth) Finish() []byte {
	counts := t.observe(nil)
	t.out = t.out[:0]
	if !t.started || t.reason == "" {
		t.err = fmt.Errorf("incomplete OpenAI completion")
		return nil
	}
	if t.textOpen {
		t.closeBlock()
	}
	for _, tool := range t.tools {
		if tool.id == "" || tool.name == "" {
			t.err = fmt.Errorf("incomplete function call")
			return nil
		}
		t.openTool(tool)
		t.args(tool.arguments.String())
		t.closeBlock()
	}
	t.emit("message_delta", obj{"delta": obj{"stop_reason": t.reason, "stop_sequence": nil}, "usage": anthropicUsage(counts)})
	t.emit("message_stop", obj{})
	return t.out
}
