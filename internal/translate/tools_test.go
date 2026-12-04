package translate

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCrossProtocolToolConversation(t *testing.T) {
	input := `{"model":"public","max_completion_tokens":128,"stop":"done","tool_choice":{"type":"function","function":{"name":"lookup"}},"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"messages":[{"role":"developer","content":"guide"},{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,YQ=="}},{"type":"text","text":"look"}]},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"lookup","arguments":"{\"x\":1}"}},{"id":"b","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"first"},{"role":"tool","tool_call_id":"b","content":"second"}]}`
	anth, err := OAIReqToAnth([]byte(input), "target")
	if err != nil {
		t.Fatal(err)
	}
	var a struct {
		Messages   []struct{ Content []block }
		MaxTokens  int `json:"max_tokens"`
		System     []block
		ToolChoice choice `json:"tool_choice"`
		Tools      []anthTool
	}
	if err = json.Unmarshal(anth, &a); err != nil || a.MaxTokens != 128 || len(a.Messages) != 3 || a.Messages[0].Content[0].Source.Data != "YQ==" || a.Messages[1].Content[0].ID != "a" || a.Messages[2].Content[1].ResultID != "b" || a.ToolChoice.Name != "lookup" || len(a.Tools) != 1 || a.System[0].Text != "guide" {
		t.Fatalf("%s %v", anth, err)
	}
	oai, err := AnthReqToOAI(anth, "other")
	if err != nil {
		t.Fatal(err)
	}
	var o struct {
		Messages []oaiMessage
		Tools    []oaiTool
	}
	if err = json.Unmarshal(oai, &o); err != nil || len(o.Messages) != 5 || o.Messages[4].ResultID != "b" || o.Messages[2].Calls[0].Function.Arguments != `{"x":1}` {
		t.Fatal(string(oai))
	}
	response := `{"type":"message","id":"id","content":[{"type":"text","text":"starting"},{"type":"tool_use","name":"lookup","id":"a","input":{"x":1}}],"stop_reason":"tool_use","usage":{"input_tokens":8,"output_tokens":4}}`
	chat, err := AnthRespToOAI([]byte(response), "pub")
	if err != nil || !strings.Contains(string(chat), `"finish_reason":"tool_calls"`) {
		t.Fatalf("%s %v", chat, err)
	}
	back, err := OAIRespToAnth(chat, "pub")
	if err != nil || !strings.Contains(string(back), `"stop_reason":"tool_use"`) || !strings.Contains(string(back), `"input":{"x":1}`) {
		t.Fatalf("%s %v", back, err)
	}
}
func TestInterleavedStreamingToolCalls(t *testing.T) {
	tr := NewOAIToAnth("pub")
	var body strings.Builder
	for _, s := range []string{
		`{"id":"c","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"first","arguments":"{"}},{"index":1,"id":"b","function":{"name":"second","arguments":"{\"x\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"1}"}},{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":14,"completion_tokens":8,"total_tokens":22}}`,
	} {
		body.Write(tr.Feed([]byte(s)))
	}
	body.Write(tr.Finish())
	out := body.String()
	if tr.Err() != nil || strings.Count(out, "event: message_stop") != 1 || strings.Count(out, "event: content_block_start") != 2 || !strings.Contains(out, `"output_tokens":8`) {
		t.Fatalf("%v %s", tr.Err(), out)
	}
	// Feed the actual generated Anthropic frames to the opposite bridge.
	reverse := NewAnthToOAI("model")
	var chat strings.Builder
	for line := range strings.SplitSeq(out, "\n") {
		if payload, ok := strings.CutPrefix(line, "data: "); ok {
			chat.Write(reverse.Feed([]byte(payload)))
		}
	}
	chat.Write(reverse.Finish())
	type fragment struct {
		Index    int
		Function struct{ Name, Arguments string }
	}
	got := map[int]string{}
	for line := range strings.SplitSeq(chat.String(), "\n") {
		if payload, ok := strings.CutPrefix(line, "data: "); ok && payload != "[DONE]" {
			var c struct {
				Choices []struct {
					Delta struct {
						ToolCalls []fragment `json:"tool_calls"`
					}
				}
			}
			if err := json.Unmarshal([]byte(payload), &c); err != nil {
				t.Fatal(err)
			}
			for _, f := range c.Choices[0].Delta.ToolCalls {
				got[f.Index] += f.Function.Arguments
			}
		}
	}
	if reverse.Err() != nil || got[0] != "{}" || got[1] != `{"x":1}` || reverse.OutputTokens() != 8 {
		t.Fatalf("%v %+v", reverse.Err(), got)
	}
}
