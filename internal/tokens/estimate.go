package tokens

import (
	"encoding/json"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/tiktoken-go/tokenizer/codec"
)

// The binary embeds only the two vocabularies used on the fallback path.
var cl100k = sync.OnceValue(codec.NewCl100kBase)
var o200k = sync.OnceValue(codec.NewO200kBase)

// TextCount runs only for missing usage. Unknown tokenizers use a labeled
// approximation. Bound the size of a single BPE operation on long inputs.
func TextCount(model, text string) int64 {
	if text == "" {
		return 0
	}
	name := strings.ToLower(model)
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	if base, ok := strings.CutPrefix(name, "ft:"); ok {
		name, _, _ = strings.Cut(base, ":")
	}
	family := func(id string) bool { return name == id || strings.HasPrefix(name, id+"-") }
	var encoder *codec.Codec
	switch {
	case family("gpt-4o"), family("chatgpt-4o"), family("gpt-4.1"), family("gpt-5"), family("o1"), family("o3"), family("o4"):
		encoder = o200k()
	case family("gpt-4"), family("gpt-3.5-turbo"), family("gpt-35-turbo"), family("text-embedding-3"), name == "text-embedding-ada-002":
		encoder = cl100k()
	default:
		return int64(len(text)+3) / 4
	}
	var total int64
	for len(text) > 0 {
		end := min(len(text), 1024)
		for end > 0 && end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
		if end == 0 {
			return total + int64(len(text)+3)/4
		}
		n, err := encoder.Count(text[:end])
		if err != nil {
			n = (end + 3) / 4
		}
		total += int64(n)
		text = text[end:]
	}
	return total
}

// PromptEstimate includes message structure and tool definitions in the
// fallback. The provider owns the actual chat template and multimodal costs.
func PromptEstimate(model string, body []byte) int64 {
	var request struct {
		Messages, Input, System, Tools, Instructions json.RawMessage
	}
	if json.Unmarshal(body, &request) != nil {
		return int64(len(body)+3) / 4
	}
	var total int64
	for _, v := range []json.RawMessage{request.Messages, request.Input, request.System, request.Tools, request.Instructions} {
		if len(v) == 0 {
			continue
		}
		const limit = 64 << 10
		n := min(limit, len(v))
		for n > 0 && n < len(v) && !utf8.RuneStart(v[n]) {
			n--
		}
		total += TextCount(model, string(v[:n])) + int64(len(v)-n+3)/4
	}
	return total
}
