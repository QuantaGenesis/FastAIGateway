package tokens

import (
	"encoding/json"
	"testing"
)

func TestUsageSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		updates                    []string
		input, output, read, write int64
	}{
		{"cached responses", []string{`{"input_tokens":100,"input_tokens_details":{"cached_tokens":80}}`, `{"input_tokens":120,"output_tokens":0}`}, 120, 0, 80, 0},
		{"partial anthropic", []string{`{"input_tokens":3,"cache_read_input_tokens":10,"output_tokens":1}`, `{"cache_creation":{"ephemeral_5m_input_tokens":8,"ephemeral_1h_input_tokens":2},"output_tokens":6}`}, 23, 6, 10, 10},
		{"explicit cache total", []string{`{"input_tokens":3,"cache_creation_input_tokens":10,"cache_creation":{"ephemeral_5m_input_tokens":8,"ephemeral_1h_input_tokens":2},"output_tokens":0}`}, 13, 0, 0, 10},
		{"compaction plus reply", []string{`{"input_tokens":23000,"output_tokens":1000,"iterations":[{"type":"compaction","input_tokens":180000,"output_tokens":3500},{"type":"message","input_tokens":23000,"output_tokens":1000}]}`}, 203000, 4500, 0, 0},
		{"repeated compaction and partial reply", []string{`{"input_tokens":20,"output_tokens":4,"iterations":[{"type":"compaction","input_tokens":100,"cache_read_input_tokens":30,"output_tokens":5}]}`, `{"iterations":[{"type":"compaction","input_tokens":100,"cache_read_input_tokens":30,"output_tokens":5}]}`, `{"output_tokens":7}`}, 150, 12, 30, 0},
		{"total and completion", []string{`{"total_tokens":10,"completion_tokens":4}`}, 6, 4, 0, 0},
		{"total and prompt", []string{`{"total_tokens":10,"prompt_tokens":6}`}, 6, 4, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var a Accumulator
			for _, s := range tc.updates {
				var r Report
				if err := json.Unmarshal([]byte(s), &r); err != nil {
					t.Fatal(err)
				}
				a.Apply(&r)
			}
			c := a.Totals()
			if !c.HasInput || !c.HasOutput || c.Input != tc.input || c.Output != tc.output || c.CacheRead != tc.read || c.CacheWrite != tc.write {
				t.Fatalf("counts=%+v", c)
			}
		})
	}
}
