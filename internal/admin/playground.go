// Playground: one real chat request through the gateway hot path, from the
// admin UI. The operator picks the combo to exercise, the system (endpoint)
// key to authenticate with, and optionally the provider key to pin. The
// request runs through the production path — auth, admission control, rate
// limits, quota, allowlist, combo resolution, strategy, failover, translation
// — so what the playground reports is what a client would experience. The
// result carries the raw upstream request and response per attempt plus the
// server<->provider latencies. Secrets never leave the process: the system
// key is decrypted only to set the client Authorization header, and request
// bodies carry no credentials.
package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"fastgateway/internal/crypto"
	"fastgateway/internal/proxy"
)

// playgroundMsgLimit bounds the chat message (the rest of the request is
// bounded by the 1MB admin body cap).
const playgroundMsgLimit = 16 << 10

// keyStateView is the live state of the pinned provider key at request time.
// It is reported even when the key was skipped (cooling, disabled,
// rate-limited, or outside the serving combo's pools) — exactly the case
// where no attempt row would otherwise name it.
type keyStateView struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	ProviderID       int64  `json:"provider_id"`
	Provider         string `json:"provider"`
	Status           string `json:"status"`
	CooldownRemainMS int64  `json:"cooldown_remain_ms"`
	RateLimited      bool   `json:"rate_limited"`
	InPool           bool   `json:"in_pool"`
	Available        bool   `json:"available"` // usable for this request right now
}

// poolStepView is the key pool state of one step of the combo that served,
// counted at request time.
type poolStepView struct {
	Provider        string `json:"provider"`
	Protocol        string `json:"protocol"`
	Model           string `json:"model"`
	KeysTotal       int    `json:"keys_total"`
	KeysActive      int    `json:"keys_active"`
	KeysCooling     int    `json:"keys_cooling"`
	KeysDisabled    int    `json:"keys_disabled"`
	KeysRateLimited int    `json:"keys_rate_limited"`
	Unavailable     string `json:"unavailable,omitempty"` // provider circuit / capacity
}

type playgroundAttemptView struct {
	proxy.PlaygroundAttempt
	KeyName string `json:"key_name"`
}

type playgroundView struct {
	OK            bool                    `json:"ok"` // includes stream completion after HTTP headers
	Status        int                     `json:"status"`
	Stream        bool                    `json:"stream"`
	Truncated     bool                    `json:"truncated,omitempty"`
	ContentType   string                  `json:"content_type,omitempty"`
	ResponseBody  string                  `json:"response_body"`
	GatewayMS     int64                   `json:"gateway_ms"`
	ComboID       int64                   `json:"combo_id"`
	ComboName     string                  `json:"combo_name"`
	Serves        string                  `json:"serves"`
	ResolvedCombo string                  `json:"resolved_combo"`
	EndpointKeyID int64                   `json:"endpoint_key_id"`
	EndpointName  string                  `json:"endpoint_key_name"`
	PinnedKeyID   int64                   `json:"pinned_key_id"`
	SelectedKey   *keyStateView           `json:"selected_key,omitempty"` // pinned key state, even when skipped
	Pool          []poolStepView          `json:"pool"`                   // key pools of the combo that served
	Message       string                  `json:"message"`
	ClientRequest string                  `json:"client_request"` // exact JSON sent to /v1/chat/completions
	RouteNote     string                  `json:"route_note,omitempty"`
	Attempts      []playgroundAttemptView `json:"attempts"`
}

// handlePlaygroundChat validates the selection, decrypts the chosen system
// key server-side, and executes one real request through the gateway.
func (a *Admin) handlePlaygroundChat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ComboID       int64  `json:"combo_id"`
		EndpointKeyID int64  `json:"endpoint_key_id"`
		ProviderKeyID int64  `json:"provider_key_id"` // 0 = let the combo strategy pick
		Message       string `json:"message"`
		Stream        bool   `json:"stream"`
		MaxTokens     *int   `json:"max_tokens"`
	}
	if !jsonBody(w, r, &req) {
		return
	}
	if req.MaxTokens != nil && *req.MaxTokens < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "max_tokens must be a positive integer"})
		return
	}
	snap := a.Mgr.Load()
	if snap == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "gateway not ready"})
		return
	}
	if a.Gateway == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "gateway not wired"})
		return
	}
	combo := snap.Combos[req.ComboID]
	if combo == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "combo not found or not routable"})
		return
	}
	ep := snap.Endpoints[req.EndpointKeyID]
	if ep == nil || !ep.Enabled {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "api key not found or disabled"})
		return
	}
	if req.ProviderKeyID != 0 && snap.Keys[req.ProviderKeyID] == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "provider key not found"})
		return
	}
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		msg = "Hello"
	}
	if len(msg) > playgroundMsgLimit {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "message too long (max 16KB)"})
		return
	}
	// decrypt the system key server-side; the plaintext never reaches the browser
	encrypted, hash, err := a.St.EndpointSecret(req.EndpointKeyID)
	if err != nil {
		errJSON(w, err)
		return
	}
	if encrypted == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "The original key was never saved for copying. Save it once to test with it."})
		return
	}
	raw, err := a.Cipher.Decrypt(encrypted)
	if err != nil || crypto.HashKey(string(raw)) != hash {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Could not decrypt the saved API key. Check the gateway master key."})
		return
	}

	// the exact request a client would send for this combo
	payload := map[string]any{
		"model":    combo.Serves,
		"messages": []map[string]any{{"role": "user", "content": msg}},
		"stream":   req.Stream,
	}
	if req.MaxTokens != nil {
		payload["max_tokens"] = *req.MaxTokens
	}
	body, err := json.Marshal(payload)
	if err != nil {
		errJSON(w, err)
		return
	}
	// Keep the regular JSON report for clients that only want to inspect a
	// stream after it finishes. The UI opts into live delivery over NDJSON.
	w.Header().Set("Cache-Control", "no-store")
	var onChunk func([]byte) error
	if req.Stream && r.Header.Get("Accept") == "application/x-ndjson" {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("X-Accel-Buffering", "no")
		enc := json.NewEncoder(w)
		controller := http.NewResponseController(w)
		onChunk = func(b []byte) error {
			_ = controller.SetWriteDeadline(time.Now().Add(30 * time.Second))
			defer controller.SetWriteDeadline(time.Time{})
			if err := enc.Encode(struct {
				Chunk string `json:"chunk"`
			}{string(b)}); err != nil {
				return err
			}
			return controller.Flush()
		}
	}
	res, err := a.Gateway.PlaygroundChat(r.Context(), string(raw), body, req.ProviderKeyID, onChunk)
	if err != nil {
		errJSON(w, err)
		return
	}

	out := playgroundView{
		OK: res.Status >= 200 && res.Status < 300, Status: res.Status,
		Stream: req.Stream, Truncated: res.Truncated,
		ContentType: res.ContentType, ResponseBody: res.ResponseBody, GatewayMS: res.GatewayMS,
		ComboID: combo.ID, ComboName: combo.Name, Serves: combo.Serves,
		EndpointKeyID: ep.ID, EndpointName: ep.Name,
		PinnedKeyID: req.ProviderKeyID, Message: msg,
		ClientRequest: string(body),
		Attempts:      make([]playgroundAttemptView, 0, len(res.Attempts)),
	}
	// A committed SSE response retains HTTP 200 even on a later failure.
	if n := len(res.Attempts); n > 0 && res.Attempts[n-1].Err != "" {
		out.OK = false
	}

	// the combo that actually served (falls back to the selection when the
	// hot path resolved nothing); key state is read from the same snapshot
	// the request ran against, so it is current at request time
	resolved := snap.Combos[res.ResolvedComboID]
	if resolved == nil {
		resolved = combo
	}
	out.ResolvedCombo = resolved.Name
	if resolved.ID != combo.ID {
		out.RouteNote = "The selected API key routed this request to combo \"" + resolved.Name +
			"\" (endpoint pin or pattern match), not the selected combo."
	}
	nowMS := time.Now().UnixMilli()

	// pinned key state: reported even when the key was skipped, which is the
	// whole point — a cooling or disabled key produces no attempt row
	if req.ProviderKeyID != 0 {
		if k := snap.Keys[req.ProviderKeyID]; k != nil {
			sv := keyStateView{ID: k.ID, Name: k.Name, ProviderID: k.ProviderID,
				Status: k.Status, CooldownRemainMS: k.Health.CooldownRemaining(nowMS)}
			if p := snap.Providers[k.ProviderID]; p != nil {
				sv.Provider = p.Name
			}
			sv.RateLimited = !k.RateOK()
			for _, st := range resolved.Steps {
				for _, pk := range st.Keys {
					if pk.ID == k.ID {
						sv.InPool = true
					}
				}
			}
			sv.Available = k.Available(nowMS) && !sv.RateLimited && sv.InPool
			out.SelectedKey = &sv
		}
	}

	// key pool state of the serving combo, per step, at request time
	out.Pool = make([]poolStepView, 0, len(resolved.Steps))
	for _, st := range resolved.Steps {
		v := poolStepView{Provider: st.Provider.Name, Protocol: st.Provider.Protocol,
			Model: st.Model.Name, KeysTotal: len(st.Keys)}
		for _, k := range st.Keys {
			switch {
			case k.Status != "active":
				v.KeysDisabled++
			case k.Health.Cooled(nowMS):
				v.KeysCooling++
			case !k.RateOK():
				v.KeysRateLimited++
			default:
				v.KeysActive++
			}
		}
		v.Unavailable = st.Provider.Runtime.Unavailable(st.Provider.MaxInflight, nowMS)
		out.Pool = append(out.Pool, v)
	}

	for _, at := range res.Attempts {
		v := playgroundAttemptView{PlaygroundAttempt: at}
		if k := snap.Keys[at.KeyID]; k != nil {
			v.KeyName = k.Name
		}
		out.Attempts = append(out.Attempts, v)
	}
	if r.Context().Err() != nil {
		return
	}
	if onChunk != nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": out})
		return
	}
	writeJSON(w, http.StatusOK, out)
}
