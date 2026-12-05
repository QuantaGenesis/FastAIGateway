package translate

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestAnthToOAIStreamDirect(t *testing.T) {
	tr := NewAnthToOAI("m")
	tr.Feed([]byte(`{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":0,"output_tokens":0}}}`))
	tr.Feed([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"bonjour"}}`))
	frame := tr.Feed([]byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":3,"cache_read_input_tokens":4,"output_tokens":5}}`))
	var result struct{ Usage OAIUsage }
	err := json.Unmarshal(bytes.TrimSpace(bytes.TrimPrefix(frame, []byte("data: "))), &result)
	if err != nil || result.Usage.PromptTokens != 7 || result.Usage.CompletionTokens != 5 || result.Usage.TotalTokens != 12 || result.Usage.PromptDetails == nil || result.Usage.PromptDetails.Cached != 4 {
		t.Fatalf("final frame %s, error %v", frame, err)
	}
	if tr.InputTokens() != 7 || tr.OutputTokens() != 5 {
		t.Fatalf("usage %d/%d", tr.InputTokens(), tr.OutputTokens())
	}
}

func TestOpenAIRefusalAndCachedInputTranslation(t *testing.T) {
	body, err := OAIRespToAnth([]byte(`{"id":"reply","choices":[{"message":{"content":null,"refusal":"I cannot answer."},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":20,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":12}}}`), "m")
	if err != nil {
		t.Fatal(err)
	}
	var msg struct {
		Content []block
		Usage   AnthUsage
		Stop    string `json:"stop_reason"`
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		t.Fatal(err)
	}
	if len(msg.Content) != 1 || msg.Content[0].Text != "I cannot answer." || msg.Stop != "refusal" || msg.Usage.InputTokens != 8 || msg.Usage.CacheRead != 12 || msg.Usage.OutputTokens != 4 {
		t.Fatal(string(body))
	}
}
