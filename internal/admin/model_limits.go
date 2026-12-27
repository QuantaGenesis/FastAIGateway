package admin

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"fastgateway/internal/store"
)

// Optional provider metadata must not turn a valid catalog into a failed
// sync. Accept decimal integers, including those encoded as JSON strings.
type tokenLimit int

func (l *tokenLimit) UnmarshalJSON(raw []byte) error {
	*l = 0
	s := string(raw)
	if len(s) >= 2 && s[0] == '"' {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	n, err := strconv.ParseUint(s, 10, 31)
	if err == nil {
		*l = tokenLimit(n)
	}
	return nil
}

// Compatible servers can advertise both a model's architectural limit
// and the smaller limit of this deployment. Prefer the smaller known value.
func smallestLimit(values ...tokenLimit) int {
	var limit tokenLimit
	for _, v := range values {
		if v > 0 && (limit == 0 || v < limit) {
			limit = v
		}
	}
	return int(limit)
}

type providerModel struct {
	ID                  string          `json:"id"`
	ContextLength       tokenLimit      `json:"context_length"`
	ContextWindow       tokenLimit      `json:"context_window"`
	MaxModelLen         tokenLimit      `json:"max_model_len"`
	MaxContextLength    tokenLimit      `json:"max_context_length"`
	MaxOutputTokens     tokenLimit      `json:"max_output_tokens"`
	MaxCompletionTokens tokenLimit      `json:"max_completion_tokens"`
	MaxTokens           tokenLimit      `json:"max_tokens"`
	TopProvider         json.RawMessage `json:"top_provider"`
	Limits              json.RawMessage `json:"limits"`
	Metadata            json.RawMessage `json:"metadata"`
	Architecture        json.RawMessage `json:"architecture"`
	Input               json.RawMessage `json:"input"`
	InputModalities     json.RawMessage `json:"input_modalities"`
}

// A provider may omit optional fields or use an unrelated value for one
// of the nested objects. Only use the explicitly recognized properties.
func (m *providerModel) metadata(previous store.ModelMetadata, duplicate bool) store.ModelMetadata {
	var top struct {
		ContextLength       tokenLimit `json:"context_length"`
		MaxCompletionTokens tokenLimit `json:"max_completion_tokens"`
	}
	var meta struct {
		ContextWindow   tokenLimit      `json:"context_window"`
		InputModalities json.RawMessage `json:"input_modalities"`
	}
	var arch struct {
		InputModalities json.RawMessage `json:"input_modalities"`
	}
	var limits struct {
		Input  tokenLimit `json:"max_input_tokens"`
		Output tokenLimit `json:"max_output_tokens"`
	}
	if len(m.TopProvider) > 0 {
		_ = json.Unmarshal(m.TopProvider, &top)
	}
	if len(m.Metadata) > 0 {
		_ = json.Unmarshal(m.Metadata, &meta)
	}
	if len(m.Architecture) > 0 {
		_ = json.Unmarshal(m.Architecture, &arch)
	}
	if len(m.Limits) > 0 {
		_ = json.Unmarshal(m.Limits, &limits)
	}

	context := smallestLimit(m.ContextLength, m.ContextWindow, m.MaxModelLen, m.MaxContextLength, top.ContextLength, meta.ContextWindow)
	// Some deployments split the total into separate input and output
	// budgets. Use this fallback only when no explicit total is available.
	if context == 0 && limits.Input > 0 && limits.Output > 0 && limits.Input <= (1<<31-1)-limits.Output {
		context = int(limits.Input + limits.Output)
	}
	output := smallestLimit(m.MaxOutputTokens, m.MaxCompletionTokens, top.MaxCompletionTokens, limits.Output)
	if output == 0 {
		output = int(m.MaxTokens)
	}
	report := store.ModelMetadata{ProviderLimits: store.ModelLimits{
		ContextWindow:   smallestLimit(tokenLimit(previous.ProviderLimits.ContextWindow), tokenLimit(context)),
		MaxOutputTokens: smallestLimit(tokenLimit(previous.ProviderLimits.MaxOutputTokens), tokenLimit(output)),
	}}
	// A deployment can restrict the underlying architecture's input types.
	// Intersect explicit declarations and use the generic input array only
	// when the provider omits all input_modalities fields.
	declared := false
	applyInputs := func(raw json.RawMessage) {
		var modes []string
		if len(raw) == 0 || json.Unmarshal(raw, &modes) != nil || modes == nil {
			return
		}
		var text, image bool
		for _, mode := range modes {
			switch strings.ToLower(strings.TrimSpace(mode)) {
			case "text":
				text = true
			case "image":
				image = true
			}
		}
		report.TextInput = text && (!declared || report.TextInput)
		report.ImageInput = image && (!declared || report.ImageInput)
		declared = true
	}
	applyInputs(m.InputModalities)
	applyInputs(arch.InputModalities)
	applyInputs(meta.InputModalities)
	if !declared {
		applyInputs(m.Input)
	}
	if duplicate {
		// An ID can point at more than one deployment.
		report.TextInput = report.TextInput && previous.TextInput
		report.ImageInput = report.ImageInput && previous.ImageInput
	}
	return report
}

func validLimits(w http.ResponseWriter, context, output int) bool {
	if context < 0 || output < 0 || context > 1<<31-1 || output > 1<<31-1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "token limits must be integers between 0 and 2147483647"})
		return false
	}
	if context > 0 && output > context {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "max output tokens cannot exceed the context window"})
		return false
	}
	return true
}

func (a *Admin) handleSetModelLimits(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var req struct {
		ContextWindow   *int `json:"context_window"`
		MaxOutputTokens *int `json:"max_output_tokens"`
	}
	if !jsonBody(w, r, &req) {
		return
	}
	if req.ContextWindow == nil || req.MaxOutputTokens == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "both limits required, use 0 for automatic"})
		return
	}
	limits := store.ModelLimits{ContextWindow: *req.ContextWindow, MaxOutputTokens: *req.MaxOutputTokens}
	if !validLimits(w, limits.ContextWindow, limits.MaxOutputTokens) {
		return
	}
	if err := a.St.SetModelLimits(id, limits); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, limits)
}
