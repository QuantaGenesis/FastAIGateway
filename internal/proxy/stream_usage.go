package proxy

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"fastgateway/internal/tokens"
)

// Keep text until the provider reports usage. Charge the tokenizer only at
// settlement, and bound retained memory independently of stream duration.
type generatedText struct {
	first    strings.Builder
	others   map[int]*strings.Builder
	stored   int
	overflow int64
}

func (g *generatedText) add(index int, text string) {
	if text == "" {
		return
	}
	n := min(len(text), (64<<10)-g.stored)
	for n > 0 && n < len(text) && !utf8.RuneStart(text[n]) {
		n--
	}
	if n > 0 {
		buf := &g.first
		if index != 0 {
			if g.others == nil {
				g.others = make(map[int]*strings.Builder)
			}
			buf = g.others[index]
			if buf == nil && len(g.others) < 128 {
				buf = &strings.Builder{}
				g.others[index] = buf
			}
		}
		if buf != nil {
			buf.WriteString(text[:n])
			g.stored += n
		} else {
			n = 0
		}
	}
	g.overflow += int64(len(text) - n)
}

func (g *generatedText) count(model string) int64 {
	n := tokens.TextCount(model, g.first.String()) + (g.overflow+3)/4
	for _, v := range g.others {
		n += tokens.TextCount(model, v.String())
	}
	return n
}

type streamChoice struct {
	Index int
	Text  string
	Delta struct {
		Content          json.RawMessage
		Refusal          string
		ReasoningContent string `json:"reasoning_content"`
		Reasoning        string
		ToolCalls        json.RawMessage `json:"tool_calls"`
		FunctionCall     json.RawMessage `json:"function_call"`
		Audio            json.RawMessage
		ReasoningDetails json.RawMessage `json:"reasoning_details"`
	}
}

type streamEvent struct {
	Type     string
	Delta    json.RawMessage
	Error    json.RawMessage
	Usage    *tokens.Report
	Message  *struct{ Usage *tokens.Report }
	Response *struct {
		Usage  *tokens.Report
		Error  json.RawMessage
		Status string
	}
	ContentBlock *struct{ Type, Text, Thinking, Name string } `json:"content_block"`
	Item         *struct{ Type, Name string }
	Choices      []streamChoice
}

func populated(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	switch raw[0] {
	case 'n':
		return false
	case '[', '{':
		return len(bytes.TrimSpace(raw[1:len(raw)-1])) != 0
	case '"':
		return len(raw) > 2
	}
	return true
}

func jsonText(raw json.RawMessage) string {
	if len(raw) < 2 || raw[0] != '"' {
		return ""
	}
	if !bytes.ContainsRune(raw, '\\') {
		return string(raw[1 : len(raw)-1])
	}
	var v string
	_ = json.Unmarshal(raw, &v)
	return v
}

func addContent(g *generatedText, index int, raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	if raw[0] == '"' {
		v := jsonText(raw)
		g.add(index, v)
		return v != ""
	}
	if raw[0] != '[' {
		return false
	}
	var parts []struct{ Type, Text, Refusal string }
	if json.Unmarshal(raw, &parts) != nil {
		return false
	}
	found := false
	for _, p := range parts {
		g.add(index, p.Text)
		g.add(index, p.Refusal)
		found = found || p.Text != "" || p.Refusal != "" || p.Type == "image_url" || p.Type == "audio"
	}
	return found
}

type functionDelta struct{ Name, Arguments string }

func (c *streamChoice) observe(g *generatedText) bool {
	d := &c.Delta
	content := addContent(g, c.Index, d.Content)
	g.add(c.Index, c.Text)
	g.add(c.Index, d.Refusal)
	g.add(c.Index, d.ReasoningContent)
	g.add(c.Index, d.Reasoning)
	if populated(d.ToolCalls) {
		var calls []struct {
			ID       string
			Function functionDelta
		}
		_ = json.Unmarshal(d.ToolCalls, &calls)
		for _, call := range calls {
			g.add(c.Index, call.Function.Name)
			g.add(c.Index, call.Function.Arguments)
			content = content || call.ID != "" || call.Function.Name != "" || call.Function.Arguments != ""
		}
	}
	if populated(d.FunctionCall) {
		var f functionDelta
		_ = json.Unmarshal(d.FunctionCall, &f)
		g.add(c.Index, f.Name)
		g.add(c.Index, f.Arguments)
		content = content || f.Name != "" || f.Arguments != ""
	}
	return content || c.Text != "" || d.Refusal != "" || d.ReasoningContent != "" || d.Reasoning != "" || populated(d.ReasoningDetails) || populated(d.Audio)
}

// Observe every choice even when an earlier one already produced output.
func (e *streamEvent) observe(g *generatedText) bool {
	content := false
	for i := range e.Choices {
		if e.Choices[i].observe(g) {
			content = true
		}
	}
	if len(e.Choices) > 0 {
		return content
	}
	switch e.Type {
	case "content_block_start":
		b := e.ContentBlock
		if b == nil {
			return false
		}
		g.add(0, b.Text)
		g.add(0, b.Thinking)
		g.add(0, b.Name)
		return b.Text != "" || b.Thinking != "" || b.Type != "" && b.Type != "text" && b.Type != "thinking"
	case "content_block_delta":
		var d struct {
			Text, Thinking, Signature string
			PartialJSON               string `json:"partial_json"`
		}
		if json.Unmarshal(e.Delta, &d) != nil {
			return false
		}
		g.add(0, d.Text)
		g.add(0, d.Thinking)
		g.add(0, d.PartialJSON)
		return d.Text != "" || d.Thinking != "" || d.PartialJSON != "" || d.Signature != ""
	case "response.output_item.added":
		if e.Item == nil {
			return false
		}
		g.add(0, e.Item.Name)
		return e.Item.Type != "" && e.Item.Type != "message"
	}
	if strings.HasSuffix(e.Type, ".delta") {
		v := jsonText(e.Delta)
		if !strings.Contains(e.Type, "audio.delta") {
			g.add(0, v)
		}
		return populated(e.Delta)
	}
	return false
}

func responseText(body []byte, text *generatedText) {
	var res struct {
		Choices []struct {
			Index   int
			Text    string
			Message struct {
				Content   json.RawMessage
				Refusal   string
				Reasoning string                             `json:"reasoning_content"`
				ToolCalls []struct{ Function functionDelta } `json:"tool_calls"`
			}
		}
		Content []struct {
			Text, Thinking, Name string
			Input                json.RawMessage
		}
		Output []struct {
			Name, Arguments string
			Content         []struct{ Text, Refusal string }
		}
	}
	if json.Unmarshal(body, &res) != nil {
		return
	}
	for _, ch := range res.Choices {
		addContent(text, ch.Index, ch.Message.Content)
		text.add(ch.Index, ch.Text)
		text.add(ch.Index, ch.Message.Refusal)
		text.add(ch.Index, ch.Message.Reasoning)
		for _, t := range ch.Message.ToolCalls {
			text.add(ch.Index, t.Function.Name)
			text.add(ch.Index, t.Function.Arguments)
		}
	}
	for _, part := range res.Content {
		text.add(0, part.Text)
		text.add(0, part.Thinking)
		text.add(0, part.Name)
		text.add(0, string(part.Input))
	}
	for _, item := range res.Output {
		text.add(0, item.Name)
		text.add(0, item.Arguments)
		for _, part := range item.Content {
			text.add(0, part.Text)
			text.add(0, part.Refusal)
		}
	}
}
