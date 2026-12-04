package translate

import (
	"fmt"
	"testing"
)

func TestAnthToOAIStreamDirect(t *testing.T) {
	tr := NewAnthToOAI("m")
	out := tr.Feed([]byte(`{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":12,"output_tokens":0}}}`))
	fmt.Printf("start: %q\n", string(out))
	out = tr.Feed([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"bonjour"}}`))
	fmt.Printf("delta: %q\n", string(out))
	out = tr.Feed([]byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`))
	fmt.Printf("end: %q\n", string(out))
	fmt.Printf("finish: %q\n", string(tr.Finish()))
	if tr.InputTokens() != 12 || tr.OutputTokens() != 4 {
		t.Fatalf("usage: %d/%d", tr.InputTokens(), tr.OutputTokens())
	}
}
