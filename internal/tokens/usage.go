// Package tokens normalizes provider usage snapshots for translation and billing.
package tokens

// Report keeps absent counters distinct from a reported zero. OpenAI includes
// cached reads in prompt_tokens, while Anthropic reports them separately.
type Report struct {
	Prompt        *int64 `json:"prompt_tokens"`
	Completion    *int64 `json:"completion_tokens"`
	Total         *int64 `json:"total_tokens"`
	Input         *int64 `json:"input_tokens"`
	Output        *int64 `json:"output_tokens"`
	CacheRead     *int64 `json:"cache_read_input_tokens"`
	CacheWrite    *int64 `json:"cache_creation_input_tokens"`
	CacheCreation *struct {
		Short int64 `json:"ephemeral_5m_input_tokens"`
		Long  int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	PromptDetails *struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputDetails *struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	Iterations []struct {
		Type string `json:"type"`
		Report
	} `json:"iterations"`
}

type Counts struct {
	Input, Output         int64
	CacheRead, CacheWrite int64
	HasInput, HasOutput   bool
	inclusiveInput        bool // OpenAI input totals already include cache reads
}

// Accumulator keeps the latest reply snapshot and any separately billed
// compaction passes. Both can appear in more than one stream event.
type Accumulator struct {
	Message    Counts
	compaction Counts
}

func (a *Accumulator) Apply(r *Report) {
	if r == nil {
		return
	}
	a.Message.applySnapshot(r)
	if r.Iterations == nil {
		return
	}
	a.compaction = Counts{}
	for _, part := range r.Iterations {
		if part.Type == "compaction" {
			var pass Counts
			pass.applySnapshot(&part.Report)
			a.compaction.add(pass)
		}
	}
}

func (a *Accumulator) Totals() Counts {
	c := a.Message
	c.add(a.compaction)
	return c
}

func (r *Report) Counts() Counts {
	var a Accumulator
	a.Apply(r)
	return a.Totals()
}

func (c *Counts) add(other Counts) {
	c.Input += other.Input
	c.Output += other.Output
	c.CacheRead += other.CacheRead
	c.CacheWrite += other.CacheWrite
}

func (c *Counts) applySnapshot(r *Report) {
	// Preserve previously reported Anthropic counters on partial SSE updates.
	uncached := max(0, c.Input-c.CacheRead-c.CacheWrite)
	if r.Input != nil {
		uncached = max(0, *r.Input)
		c.HasInput = true
	}
	if r.CacheRead != nil {
		c.CacheRead = max(0, *r.CacheRead)
	}
	if r.CacheWrite != nil {
		c.CacheWrite = max(0, *r.CacheWrite)
	} else if r.CacheCreation != nil {
		c.CacheWrite = max(0, r.CacheCreation.Short) + max(0, r.CacheCreation.Long)
	}
	if r.Input != nil || r.CacheRead != nil || r.CacheWrite != nil || r.CacheCreation != nil {
		c.Input = uncached + c.CacheRead + c.CacheWrite
	}
	if r.Prompt != nil {
		c.inclusiveInput = true
		c.Input = max(0, *r.Prompt)
		c.HasInput = true
	}
	if r.PromptDetails != nil {
		c.CacheRead = max(0, r.PromptDetails.Cached)
	}
	// Responses, like Chat Completions, includes cache reads in its input total.
	if r.InputDetails != nil {
		c.inclusiveInput = true
		c.CacheRead = max(0, r.InputDetails.Cached)
	}
	if c.inclusiveInput && r.Input != nil {
		c.Input = max(0, *r.Input)
	}
	switch {
	case r.Output != nil:
		c.Output, c.HasOutput = max(0, *r.Output), true
	case r.Completion != nil:
		c.Output, c.HasOutput = max(0, *r.Completion), true
	}
	if r.Total != nil {
		total := max(0, *r.Total)
		if c.HasInput && !c.HasOutput {
			c.Output, c.HasOutput = max(0, total-c.Input), true
		}
		if c.HasOutput && !c.HasInput {
			c.Input, c.HasInput = max(0, total-c.Output), true
		}
	}
}

// CacheSplit returns the portions of the total input eligible for cache rates.
func (c Counts) CacheSplit() (read, write int64) {
	read = min(c.Input, c.CacheRead)
	return read, min(c.Input-read, c.CacheWrite)
}
