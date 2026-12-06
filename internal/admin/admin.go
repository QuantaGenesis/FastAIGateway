// Package admin implements the admin surface: session auth, CRUD for
// providers/keys/models/combinations/endpoint keys, model auto-discovery,
// the combination test endpoint, stats, and health views. Mutations go to
// SQLite and then rebuild the routing snapshot; reads are served from
// memory and the pre-aggregated usage tables.
package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"fastgateway/internal/crypto"
	"fastgateway/internal/egress"
	"fastgateway/internal/proxy"
	"fastgateway/internal/route"
	"fastgateway/internal/state"
	"fastgateway/internal/store"
	"fastgateway/internal/usage"
)

type Admin struct {
	St      *store.Store
	Mgr     *state.Manager
	Usage   *usage.Aggregator
	Cipher  *crypto.Cipher
	Sticky  *route.StickyCache
	Gateway *proxy.Gateway // the running gateway; drives the playground

	mu         sync.Mutex
	sessions   map[string]adminSession
	loginFails map[string]*failWindow
}

type adminSession struct {
	expires      time.Time
	passwordHash string // the credential that authenticated this session
}

type failWindow struct {
	count int
	start time.Time
}

func New(st *store.Store, mgr *state.Manager, u *usage.Aggregator, c *crypto.Cipher, gw *proxy.Gateway) *Admin {
	a := &Admin{
		St: st, Mgr: mgr, Usage: u, Cipher: c, Gateway: gw,
		sessions:   map[string]adminSession{},
		loginFails: map[string]*failWindow{},
	}
	if gw != nil {
		a.Sticky = gw.Sticky
	}
	return a
}

// BootstrapPassword ensures an admin password hash exists. Returns the
// plaintext only when it generates a new one (to print once).
func (a *Admin) BootstrapPassword(configured string) (generated string, err error) {
	h, err := a.St.GetAdminPasswordHash()
	if err != nil {
		return "", err
	}
	if h != "" {
		// allow rotating the password by setting a new one via config/env
		if configured != "" && bcrypt.CompareHashAndPassword([]byte(h), []byte(configured)) != nil {
			nh, err := bcrypt.GenerateFromPassword([]byte(configured), bcrypt.DefaultCost)
			if err != nil {
				return "", err
			}
			return "", a.St.SetAdminPasswordHash(string(nh))
		}
		return "", nil
	}
	pw := configured
	if pw == "" {
		b := make([]byte, 12)
		rand.Read(b)
		pw = hex.EncodeToString(b)
		generated = pw
	}
	nh, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return generated, a.St.SetAdminPasswordHash(string(nh))
}

// ---- middleware ----

const sessionCookie = "fg_admin_session"

func (a *Admin) sessionOK(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	a.mu.Lock()
	session, ok := a.sessions[c.Value]
	a.mu.Unlock()
	if !ok || time.Now().After(session.expires) {
		return false
	}
	hash, err := a.St.GetAdminPasswordHash()
	return err == nil && hash != "" && hash == session.passwordHash
}

func (a *Admin) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.sessionOK(r) {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// ---- routes ----

func (a *Admin) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/api/me", a.handleMe)
	mux.HandleFunc("POST /admin/api/login", a.handleLogin)
	mux.HandleFunc("POST /admin/api/logout", a.handleLogout)

	auth := func(pattern string, h http.HandlerFunc) {
		mux.HandleFunc(pattern, a.requireAuth(h))
	}
	auth("GET /admin/api/providers", a.handleListProviders)
	auth("POST /admin/api/providers", a.handleCreateProvider)
	auth("GET /admin/api/providers/{id}", a.handleGetProvider)
	auth("PUT /admin/api/providers/{id}", a.handleUpdateProvider)
	auth("DELETE /admin/api/providers/{id}", a.handleDeleteProvider)
	auth("POST /admin/api/providers/{id}/keys", a.handleAddKeys)
	auth("POST /admin/api/providers/{id}/keys/{kid}/check", a.handleCheckKey)
	auth("POST /admin/api/providers/{id}/keys/{kid}/reset-cooldown", a.handleResetKeyCooldown)
	auth("PUT /admin/api/providers/{id}/keys/{kid}", a.handleUpdateKey)
	auth("DELETE /admin/api/providers/{id}/keys/{kid}", a.handleDeleteKey)
	auth("POST /admin/api/providers/{id}/models/fetch", a.handleFetchModels)
	auth("GET /admin/api/proxies", a.handleListProxies)
	auth("POST /admin/api/proxies", a.handleCreateProxy)
	auth("POST /admin/api/proxies/bulk", a.handleBulkCreateProxies)
	auth("POST /admin/api/proxies/bulk-delete", a.handleBulkDeleteProxies)
	auth("PUT /admin/api/proxies/{id}", a.handleUpdateProxy)
	auth("DELETE /admin/api/proxies/{id}", a.handleDeleteProxy)
	auth("POST /admin/api/proxies/{id}/check", a.handleCheckProxy)
	auth("GET /admin/api/models", a.handleListModels)
	auth("POST /admin/api/models", a.handleCreateModel)
	auth("PUT /admin/api/models/{id}", a.handleUpdateModel)
	auth("DELETE /admin/api/models/{id}", a.handleDeleteModel)
	auth("GET /admin/api/providers/{id}/models", a.handleListProviderModels)
	auth("GET /admin/api/combos", a.handleListCombos)
	auth("POST /admin/api/combos", a.handleCreateCombo)
	auth("PUT /admin/api/combos/{id}", a.handleUpdateCombo)
	auth("DELETE /admin/api/combos/{id}", a.handleDeleteCombo)
	auth("POST /admin/api/combos/{id}/test", a.handleTestCombo)
	auth("GET /admin/api/endpoint-keys", a.handleListEndpoints)
	auth("GET /admin/api/endpoint-keys/{id}/example-models", a.handleExampleModels)
	auth("POST /admin/api/endpoint-keys/{id}/verify", a.handleVerifyEndpoint)
	auth("POST /admin/api/endpoint-keys/{id}/reveal", a.handleRevealEndpoint)
	auth("PUT /admin/api/endpoint-keys/{id}/secret", a.handleSaveEndpointSecret)
	auth("POST /admin/api/endpoint-keys", a.handleCreateEndpoint)
	auth("POST /admin/api/endpoint-keys/bulk-delete", a.handleBulkDeleteEndpoints)
	auth("PUT /admin/api/endpoint-keys/{id}", a.handleUpdateEndpoint)
	auth("DELETE /admin/api/endpoint-keys/{id}", a.handleDeleteEndpoint)
	auth("GET /admin/api/stats", a.handleStats)
	auth("GET /admin/api/health", a.handleHealth)
	auth("GET /admin/api/recent", a.handleRecent)
	auth("POST /admin/api/playground/chat", a.handlePlaygroundChat)
}

// ---- helpers ----

func jsonBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		http.Error(w, `{"error":"invalid json: `+err.Error()+`"}`, http.StatusBadRequest)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func errJSON(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	if err == store.ErrNotFound {
		code = http.StatusNotFound
	}
	http.Error(w, `{"error":"`+err.Error()+`"}`, code)
}

func pathID(r *http.Request, name string) (int64, bool) {
	v, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// rebuild swaps in a fresh routing snapshot after a mutation.
func (a *Admin) rebuild() error {
	return a.Mgr.Build(a.St, func(b []byte) (string, error) {
		p, err := a.Cipher.Decrypt(b)
		return string(p), err
	})
}

// ---- auth handlers ----

func (a *Admin) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := strings.Split(r.RemoteAddr, ":")[0]
	a.mu.Lock()
	fw := a.loginFails[ip]
	if fw == nil || time.Since(fw.start) > time.Minute {
		fw = &failWindow{start: time.Now()}
		a.loginFails[ip] = fw
	}
	locked := fw.count >= 5
	a.mu.Unlock()
	if locked {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many attempts; wait a minute"})
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if !jsonBody(w, r, &req) {
		return
	}
	h, err := a.St.GetAdminPasswordHash()
	if err != nil {
		errJSON(w, err)
		return
	}
	if h == "" || bcrypt.CompareHashAndPassword([]byte(h), []byte(req.Password)) != nil {
		a.mu.Lock()
		fw := a.loginFails[ip]
		if fw != nil {
			fw.count++
		}
		a.mu.Unlock()
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "wrong password"})
		return
	}
	tok := make([]byte, 24)
	rand.Read(tok)
	sid := hex.EncodeToString(tok)
	a.mu.Lock()
	a.sessions[sid] = adminSession{expires: time.Now().Add(7 * 24 * time.Hour), passwordHash: h}
	delete(a.loginFails, ip)
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: sid, Path: "/admin", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *Admin) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		a.mu.Lock()
		delete(a.sessions, c.Value)
		a.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleMe lets the SPA verify the session on load: 200 when the cookie is
// valid, 401 otherwise (the SPA then shows the login page).
func (a *Admin) handleMe(w http.ResponseWriter, r *http.Request) {
	if !a.sessionOK(r) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "time": time.Now().Unix()})
}

// ---- providers ----

type keyView struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	Weight           int    `json:"weight"`
	RPMLimit         int    `json:"rpm_limit"`
	TPMLimit         int    `json:"tpm_limit"`
	Status           string `json:"status"`
	DisabledReason   string `json:"disabled_reason"`
	CooldownRemainMS int64  `json:"cooldown_remain_ms"`
}

// providerView builds the JSON for one provider plus its keys (never plaintext).
func (a *Admin) providerView(p store.Provider, snap *state.Snapshot) (map[string]any, error) {
	keys, err := a.St.ListProviderKeys(p.ID)
	if err != nil {
		return nil, err
	}
	kvs := make([]keyView, 0, len(keys))
	for _, k := range keys {
		kv := keyView{ID: k.ID, Name: k.Name, Weight: k.Weight, RPMLimit: k.RPMLimit,
			TPMLimit: k.TPMLimit, Status: k.Status, DisabledReason: k.DisabledReason}
		if snap != nil {
			if sk := snap.Keys[k.ID]; sk != nil {
				kv.CooldownRemainMS = sk.Health.CooldownRemaining(time.Now().UnixMilli())
			}
		}
		kvs = append(kvs, kv)
	}
	return map[string]any{"provider": p, "keys": kvs}, nil
}

func (a *Admin) handleListProviders(w http.ResponseWriter, r *http.Request) {
	ps, err := a.St.ListProviders()
	if err != nil {
		errJSON(w, err)
		return
	}
	// attach keys (no plaintext ever)
	snap := a.Mgr.Load()
	out := make([]map[string]any, 0, len(ps))
	for _, p := range ps {
		v, err := a.providerView(p, snap)
		if err != nil {
			errJSON(w, err)
			return
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *Admin) handleGetProvider(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	ps, err := a.St.ListProviders()
	if err != nil {
		errJSON(w, err)
		return
	}
	for _, p := range ps {
		if p.ID == id {
			v, err := a.providerView(p, a.Mgr.Load())
			if err != nil {
				errJSON(w, err)
				return
			}
			writeJSON(w, http.StatusOK, v)
			return
		}
	}
	errJSON(w, store.ErrNotFound)
}

func (a *Admin) handleCreateProvider(w http.ResponseWriter, r *http.Request) {
	var p store.Provider
	if !jsonBody(w, r, &p) {
		return
	}
	if p.Name == "" || p.BaseURL == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name and base_url required"})
		return
	}
	if p.Protocol == "" {
		p.Protocol = "openai"
	}
	if p.ExtraHeaders == nil {
		p.ExtraHeaders = map[string]string{}
	}
	if msg, ids := a.validProxyIDs(p.ProxyIDs); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	} else {
		p.ProxyIDs = ids
	}
	p.Enabled = true
	if err := a.St.CreateProvider(&p); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (a *Admin) handleUpdateProvider(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	var p store.Provider
	if !jsonBody(w, r, &p) {
		return
	}
	p.ID = id
	if msg, ids := a.validProxyIDs(p.ProxyIDs); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	} else {
		p.ProxyIDs = ids
	}
	if err := a.St.UpdateProvider(&p); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// validProxyIDs dedupes a provider's proxy pool preserving order and checks
// that every id references an existing proxy row.
func (a *Admin) validProxyIDs(ids []int64) (string, []int64) {
	if len(ids) == 0 {
		return "", nil
	}
	seen := map[int64]bool{}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	rows, err := a.St.ListProxies()
	if err != nil {
		return err.Error(), nil
	}
	exist := make(map[int64]bool, len(rows))
	for _, p := range rows {
		exist[p.ID] = true
	}
	for _, id := range out {
		if !exist[id] {
			return "unknown proxy id " + strconv.FormatInt(id, 10), nil
		}
	}
	return "", out
}

func (a *Admin) handleDeleteProvider(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	if err := a.St.DeleteProvider(id); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- provider keys ----

func (a *Admin) handleAddKeys(w http.ResponseWriter, r *http.Request) {
	pid, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	var req struct {
		Keys   []string `json:"keys"`
		Name   string   `json:"name"`
		Weight int      `json:"weight"`
		RPM    int      `json:"rpm_limit"`
		TPM    int      `json:"tpm_limit"`
	}
	if !jsonBody(w, r, &req) || len(req.Keys) == 0 {
		http.Error(w, `{"error":"keys[] required"}`, http.StatusBadRequest)
		return
	}
	if req.Weight <= 0 {
		req.Weight = 1
	}
	entries := make([]store.KeyEntry, 0, len(req.Keys))
	for _, k := range req.Keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		enc, err := a.Cipher.Encrypt([]byte(k))
		if err != nil {
			errJSON(w, err)
			return
		}
		entries = append(entries, store.KeyEntry{Name: req.Name, Enc: enc, Weight: req.Weight, RPM: req.RPM, TPM: req.TPM})
	}
	ids, err := a.St.CreateProviderKeys(pid, entries)
	if err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ids": ids})
}

func (a *Admin) handleUpdateKey(w http.ResponseWriter, r *http.Request) {
	_, ok := pathID(r, "id")
	kid, ok2 := pathID(r, "kid")
	if !ok || !ok2 {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	var req struct {
		Status *string `json:"status"`
		Weight *int    `json:"weight"`
		RPM    *int    `json:"rpm_limit"`
		TPM    *int    `json:"tpm_limit"`
	}
	if !jsonBody(w, r, &req) {
		return
	}
	if req.Status != nil {
		reason := ""
		if *req.Status == "disabled" {
			reason = "disabled by admin"
		}
		if err := a.St.UpdateProviderKeyStatus(kid, *req.Status, reason); err != nil {
			errJSON(w, err)
			return
		}
	}
	if req.Weight != nil || req.RPM != nil || req.TPM != nil {
		// fetch current to merge partial updates
		all, err := a.St.ListProviderKeys(pathIDOrZero(r))
		if err != nil {
			errJSON(w, err)
			return
		}
		var cur *store.ProviderKey
		for i := range all {
			if all[i].ID == kid {
				cur = &all[i]
				break
			}
		}
		if cur == nil {
			errJSON(w, store.ErrNotFound)
			return
		}
		wgt, rpm, tpm := cur.Weight, cur.RPMLimit, cur.TPMLimit
		if req.Weight != nil {
			wgt = *req.Weight
		}
		if req.RPM != nil {
			rpm = *req.RPM
		}
		if req.TPM != nil {
			tpm = *req.TPM
		}
		if err := a.St.UpdateProviderKeyLimits(kid, wgt, rpm, tpm); err != nil {
			errJSON(w, err)
			return
		}
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func pathIDOrZero(r *http.Request) int64 {
	v, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func (a *Admin) providerKey(w http.ResponseWriter, r *http.Request) (*state.Provider, *state.Key) {
	pid, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return nil, nil
	}
	kid, ok := pathID(r, "kid")
	if !ok {
		http.Error(w, `{"error":"bad key id"}`, http.StatusBadRequest)
		return nil, nil
	}
	snap := a.Mgr.Load()
	if snap == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "gateway not ready"})
		return nil, nil
	}
	p := snap.Providers[pid]
	k := snap.Keys[kid]
	if p == nil || k == nil || k.ProviderID != pid {
		errJSON(w, store.ErrNotFound)
		return nil, nil
	}
	return p, k
}

func (a *Admin) handleResetKeyCooldown(w http.ResponseWriter, r *http.Request) {
	_, k := a.providerKey(w, r)
	if k == nil {
		return
	}
	a.Mgr.ClearCooldown(k.ID)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleCheckKey verifies one provider key against its upstream with a
// lightweight GET /v1/models call (the same auth-header rules as the proxy
// path). The decrypted key never leaves the process; the admin only gets
// the verdict. Purely diagnostic: no health/cooldown side effects.
func (a *Admin) handleCheckKey(w http.ResponseWriter, r *http.Request) {
	p, k := a.providerKey(w, r)
	if k == nil {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		p.URL("/v1/models"), nil)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad upstream url"})
		return
	}
	p.SetHeaders(req, k.Plaintext, nil)
	start := time.Now()
	// follow the provider's egress pool so the check exercises the same
	// path the proxy hot path uses
	checkClient, _ := p.PickClient(time.Now().UnixMilli())
	if checkClient == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "configured proxy pool has no usable members"})
		return
	}
	resp, err := checkClient.Do(req)
	latencyMS := time.Since(start).Milliseconds()
	type checkResult struct {
		OK        bool   `json:"ok"`
		Status    int    `json:"status"`
		Detail    string `json:"detail"`
		LatencyMS int64  `json:"latency_ms"`
	}
	if err != nil {
		writeJSON(w, http.StatusOK, checkResult{OK: false, Status: 0,
			Detail: "connect error: " + clip(err.Error(), 120), LatencyMS: latencyMS})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))

	res := checkResult{Status: resp.StatusCode, LatencyMS: latencyMS, OK: resp.StatusCode < 400}
	switch {
	case resp.StatusCode == 200:
		var list struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &list) == nil && len(list.Data) > 0 {
			res.Detail = strconv.Itoa(len(list.Data)) + " models"
		} else {
			res.Detail = http.StatusText(resp.StatusCode)
		}
	default:
		res.Detail = strings.TrimSpace(string(body))
		if strings.HasPrefix(res.Detail, "<") {
			res.Detail = "non-JSON error response" // HTML error page, not useful verbatim
		}
		res.Detail = clip(res.Detail, 120)
		if res.Detail == "" {
			res.Detail = http.StatusText(resp.StatusCode)
		}
	}
	writeJSON(w, http.StatusOK, res)
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func (a *Admin) handleDeleteKey(w http.ResponseWriter, r *http.Request) {
	kid, ok := pathID(r, "kid")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	if err := a.St.DeleteProviderKey(kid); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- egress proxies ----

// proxyView is the admin JSON for one proxy. The URL and its credentials are
// never included; scheme and host are the non-secret display copies.
type proxyView struct {
	ID               int64    `json:"id"`
	Name             string   `json:"name"`
	Scheme           string   `json:"scheme"`
	Host             string   `json:"host"`
	SkipTLSVerify    bool     `json:"skip_tls_verify"`
	Enabled          bool     `json:"enabled"`
	CreatedAt        int64    `json:"created_at"`
	Calls            int64    `json:"calls"`
	Errors           int64    `json:"errors"`
	CooldownRemainMS int64    `json:"cooldown_remain_ms"`
	UsedBy           []string `json:"used_by"`
}

func (a *Admin) handleListProxies(w http.ResponseWriter, r *http.Request) {
	rows, err := a.St.ListProxies()
	if err != nil {
		errJSON(w, err)
		return
	}
	// configured references, not just active pools: a disabled proxy that is
	// still pinned on providers must remain visible in the UI
	provs, err := a.St.ListProviders()
	if err != nil {
		errJSON(w, err)
		return
	}
	usedBy := map[int64][]string{}
	for _, p := range provs {
		for _, pid := range p.ProxyIDs {
			usedBy[pid] = append(usedBy[pid], p.Name)
		}
	}
	out := make([]proxyView, 0, len(rows))
	for _, row := range rows {
		st := a.Mgr.ProxyState(row.ID)
		v := proxyView{ID: row.ID, Name: row.Name, Scheme: row.Scheme, Host: row.Host,
			SkipTLSVerify: row.SkipTLSVerify, Enabled: row.Enabled, CreatedAt: row.CreatedAt,
			Calls: st.Calls, Errors: st.Errors, CooldownRemainMS: st.CooldownRemainMS,
			UsedBy: usedBy[row.ID]}
		if v.UsedBy == nil {
			v.UsedBy = []string{}
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *Admin) handleCreateProxy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name          string `json:"name"`
		URL           string `json:"url"`
		SkipTLSVerify *bool  `json:"skip_tls_verify"`
		Enabled       *bool  `json:"enabled"`
	}
	if !jsonBody(w, r, &req) {
		return
	}
	if req.Name == "" || strings.TrimSpace(req.URL) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name and url required"})
		return
	}
	u, err := egress.Parse(req.URL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	enc, err := a.Cipher.Encrypt([]byte(u.String())) // store the normalized form
	if err != nil {
		errJSON(w, err)
		return
	}
	p := &store.Proxy{Name: req.Name, Scheme: u.Scheme, Host: u.Host,
		SkipTLSVerify: req.SkipTLSVerify != nil && *req.SkipTLSVerify,
		URLEncrypted:  enc, Enabled: req.Enabled == nil || *req.Enabled}
	if err := a.St.CreateProxy(p); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// bulkImportLimit bounds one pasted list; the JSON body cap (1MB) is the
// hard ceiling, this keeps the report and DB writes proportional.
const bulkImportLimit = 1000

// handleBulkCreateProxies imports a pasted list of proxy URLs, one per line.
// Every line is validated and imported independently — partial success is
// the contract, so one bad or duplicate line never blocks the rest. Names
// are generated from scheme + address; an exact URL already in the registry
// (or earlier in the same list) is reported as a duplicate, and the same
// address with different credentials imports with a numeric name suffix.
func (a *Admin) handleBulkCreateProxies(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URLs          string `json:"urls"`
		SkipTLSVerify bool   `json:"skip_tls_verify"`
	}
	if !jsonBody(w, r, &req) {
		return
	}
	lines := strings.Split(req.URLs, "\n")
	if len(lines) > bulkImportLimit {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "at most " + strconv.Itoa(bulkImportLimit) + " lines per import"})
		return
	}
	nonBlank := 0
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			nonBlank++
		}
	}
	if nonBlank == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no proxy urls found"})
		return
	}
	rows, err := a.St.ListProxies()
	if err != nil {
		errJSON(w, err)
		return
	}
	// exact-URL duplicates against the registry: decrypt the stored URLs
	// (admin owns the cipher; proxies are operator-scale so this is cheap)
	knownURL := make(map[string]bool, len(rows))
	for _, row := range rows {
		if raw, err := a.Cipher.Decrypt(row.URLEncrypted); err == nil {
			knownURL[string(raw)] = true
		}
	}
	nameTaken := make(map[string]bool, len(rows))
	for _, row := range rows {
		nameTaken[row.Name] = true
	}

	type failure struct {
		Line  int    `json:"line"`
		URL   string `json:"url"`
		Error string `json:"error"`
	}
	created := []*store.Proxy{}
	var duplicates []string
	var failed []failure
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue // blank lines are not failures; line numbers stay physical
		}
		u, err := egress.Parse(line)
		if err != nil {
			failed = append(failed, failure{Line: i + 1, URL: line, Error: err.Error()})
			continue
		}
		normalized := u.String()
		if knownURL[normalized] {
			duplicates = append(duplicates, normalized)
			continue
		}
		enc, err := a.Cipher.Encrypt([]byte(normalized))
		if err != nil {
			failed = append(failed, failure{Line: i + 1, URL: line, Error: err.Error()})
			continue
		}
		name := u.Scheme + "-" + u.Host
		if nameTaken[name] {
			// same address with different credentials: import as a
			// separate row with a numeric suffix
			base, n := name, 2
			for nameTaken[name] {
				name = base + "-" + strconv.Itoa(n)
				n++
			}
		}
		p := &store.Proxy{Name: name, Scheme: u.Scheme, Host: u.Host,
			SkipTLSVerify: req.SkipTLSVerify, URLEncrypted: enc, Enabled: true}
		if err := a.St.CreateProxy(p); err != nil {
			failed = append(failed, failure{Line: i + 1, URL: line, Error: err.Error()})
			continue
		}
		knownURL[normalized] = true
		nameTaken[name] = true
		created = append(created, p)
	}
	if len(created) > 0 {
		if err := a.rebuild(); err != nil {
			errJSON(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"created":    created,
		"duplicates": duplicates,
		"failed":     failed,
	})
}

func (a *Admin) handleUpdateProxy(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	var req struct {
		Name          *string `json:"name"`
		URL           *string `json:"url"`
		SkipTLSVerify *bool   `json:"skip_tls_verify"`
		Enabled       *bool   `json:"enabled"`
	}
	if !jsonBody(w, r, &req) {
		return
	}
	rows, err := a.St.ListProxies()
	if err != nil {
		errJSON(w, err)
		return
	}
	var cur *store.Proxy
	for i := range rows {
		if rows[i].ID == id {
			cur = &rows[i]
			break
		}
	}
	if cur == nil {
		errJSON(w, store.ErrNotFound)
		return
	}
	// omitted fields keep their stored values; a nil URLEncrypted tells the
	// store to keep the sealed secret
	upd := store.Proxy{ID: id, Name: cur.Name, SkipTLSVerify: cur.SkipTLSVerify, Enabled: cur.Enabled}
	if req.Name != nil {
		upd.Name = strings.TrimSpace(*req.Name)
	}
	if upd.Name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name required"})
		return
	}
	if req.SkipTLSVerify != nil {
		upd.SkipTLSVerify = *req.SkipTLSVerify
	}
	if req.Enabled != nil {
		upd.Enabled = *req.Enabled
	}
	if req.URL != nil && strings.TrimSpace(*req.URL) != "" {
		u, err := egress.Parse(*req.URL)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		enc, err := a.Cipher.Encrypt([]byte(u.String()))
		if err != nil {
			errJSON(w, err)
			return
		}
		upd.Scheme, upd.Host, upd.URLEncrypted = u.Scheme, u.Host, enc
	}
	if err := a.St.UpdateProxy(&upd); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// scrubProxyIDs removes the given ids from every provider pool. Unknown ids
// are ignored at snapshot-build time anyway, but keeping the config clean
// avoids surprises. Best-effort: a provider that fails to update is skipped
// so one bad row cannot block proxy deletion.
func (a *Admin) scrubProxyIDs(ids map[int64]bool) {
	provs, err := a.St.ListProviders()
	if err != nil {
		return
	}
	for _, p := range provs {
		kept := make([]int64, 0, len(p.ProxyIDs))
		removed := false
		for _, pid := range p.ProxyIDs {
			if ids[pid] {
				removed = true
				continue
			}
			kept = append(kept, pid)
		}
		if removed {
			p.ProxyIDs = kept
			a.St.UpdateProvider(&p)
		}
	}
}

func (a *Admin) handleDeleteProxy(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	if err := a.St.DeleteProxy(id); err != nil {
		errJSON(w, err)
		return
	}
	a.scrubProxyIDs(map[int64]bool{id: true})
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleBulkDeleteProxies removes many proxies in one request: one store
// transaction, one provider-pool scrub pass, one snapshot rebuild. Ids that
// don't exist are reported as missing and change nothing.
func (a *Admin) handleBulkDeleteProxies(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if !jsonBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ids required"})
		return
	}
	rows, err := a.St.ListProxies()
	if err != nil {
		errJSON(w, err)
		return
	}
	exist := make(map[int64]bool, len(rows))
	for _, row := range rows {
		exist[row.ID] = true
	}
	doomed := make(map[int64]bool, len(req.IDs))
	var missing []int64
	for _, id := range req.IDs {
		if doomed[id] {
			continue // duplicate ids in the request count once
		}
		if exist[id] {
			doomed[id] = true
		} else {
			missing = append(missing, id)
		}
	}
	if len(doomed) > 0 {
		ids := make([]int64, 0, len(doomed))
		for id := range doomed {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		if _, err := a.St.DeleteProxiesByIDs(ids); err != nil {
			errJSON(w, err)
			return
		}
		a.scrubProxyIDs(doomed)
		if err := a.rebuild(); err != nil {
			errJSON(w, err)
			return
		}
	}
	if missing == nil {
		missing = []int64{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": len(doomed), "missing": missing})
}

// handleCheckProxy verifies the tunnel by issuing one GET through the proxy.
// Any HTTP response proves the tunnel works (401 from the target is still a
// working proxy); only connect errors fail. The decrypted URL never leaves
// the process.
func (a *Admin) handleCheckProxy(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if body, _ := io.ReadAll(io.LimitReader(r.Body, 4096)); len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, `{"error":"invalid json"}`, http.StatusBadRequest)
			return
		}
	}
	target := strings.TrimSpace(req.URL)
	if target == "" {
		target = "https://api.openai.com/v1/models"
	}
	tu, err := url.Parse(target)
	if err != nil || tu.Scheme == "" || tu.Host == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid target url"})
		return
	}
	rows, err := a.St.ListProxies()
	if err != nil {
		errJSON(w, err)
		return
	}
	var row *store.Proxy
	for i := range rows {
		if rows[i].ID == id {
			row = &rows[i]
			break
		}
	}
	if row == nil {
		errJSON(w, store.ErrNotFound)
		return
	}
	raw, err := a.Cipher.Decrypt(row.URLEncrypted)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not decrypt the stored proxy url"})
		return
	}
	// prefer the snapshot's cached client (the same one the hot path uses);
	// fall back to a fresh build for proxies missing from the snapshot
	var client *http.Client
	if snap := a.Mgr.Load(); snap != nil {
		client = snap.Proxies[id].Client
	}
	if client == nil {
		u, perr := egress.Parse(string(raw))
		if perr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "stored proxy url is invalid"})
			return
		}
		client, err = egress.Client(u, row.SkipTLSVerify)
		if err != nil {
			errJSON(w, err)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	reqUp, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid target url"})
		return
	}
	start := time.Now()
	resp, err := client.Do(reqUp)
	latencyMS := time.Since(start).Milliseconds()
	type checkResult struct {
		OK        bool   `json:"ok"`
		Status    int    `json:"status"`
		Detail    string `json:"detail"`
		LatencyMS int64  `json:"latency_ms"`
	}
	if err != nil {
		writeJSON(w, http.StatusOK, checkResult{OK: false, Status: 0,
			Detail: "connect error: " + clip(err.Error(), 160), LatencyMS: latencyMS})
		return
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	writeJSON(w, http.StatusOK, checkResult{OK: true, Status: resp.StatusCode,
		Detail: resp.Status, LatencyMS: latencyMS})
}

// ---- models (provider catalog) ----

func (a *Admin) handleListModels(w http.ResponseWriter, r *http.Request) {
	ms, err := a.St.ListModels()
	if err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ms)
}

func (a *Admin) handleListProviderModels(w http.ResponseWriter, r *http.Request) {
	pid, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	ms, err := a.St.ListProviderModels(pid)
	if err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ms)
}

func (a *Admin) handleCreateModel(w http.ResponseWriter, r *http.Request) {
	var m store.Model
	if !jsonBody(w, r, &m) {
		return
	}
	if m.ProviderID == 0 || m.Name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provider_id and name required"})
		return
	}
	if m.CacheReadPrice != nil && *m.CacheReadPrice < 0 || m.CacheWritePrice != nil && *m.CacheWritePrice < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cache prices must be nonnegative"})
		return
	}
	m.Enabled = true
	if err := a.St.CreateModel(&m); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func decodeCachePrice(raw json.RawMessage, price **float64) bool {
	return raw == nil || json.Unmarshal(raw, price) == nil && (*price == nil || **price >= 0)
}

func (a *Admin) handleUpdateModel(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	var update struct {
		store.Model
		CacheRead  json.RawMessage `json:"cache_read_price"`
		CacheWrite json.RawMessage `json:"cache_write_price"`
	}
	if !jsonBody(w, r, &update) {
		return
	}
	m := &update.Model
	m.ID = id
	if !decodeCachePrice(update.CacheRead, &m.CacheReadPrice) || !decodeCachePrice(update.CacheWrite, &m.CacheWritePrice) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cache prices must be nonnegative numbers or null"})
		return
	}
	if err := a.St.UpdateModelWithCachePrices(m, update.CacheRead != nil, update.CacheWrite != nil); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (a *Admin) handleDeleteModel(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	if err := a.St.DeleteModel(id); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// model fetch: call the provider's /v1/models with its first active key and
// upsert model rows (source='fetched').

type fetchModelsResp struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

func (a *Admin) handleFetchModels(w http.ResponseWriter, r *http.Request) {
	pid, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	snap := a.Mgr.Load()
	p := snap.Providers[pid]
	if p == nil {
		errJSON(w, store.ErrNotFound)
		return
	}
	nowMS := time.Now().UnixMilli()
	var key *state.Key
	for _, k := range p.Keys {
		if k.Available(nowMS) {
			key = k
			break
		}
	}
	if key == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no active key for provider"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL("/v1/models"), nil)
	if err != nil {
		errJSON(w, err)
		return
	}
	p.SetHeaders(req, key.Plaintext, nil)
	// follow the provider's egress pool (same path as the proxy hot path)
	fetchClient, _ := p.PickClient(time.Now().UnixMilli())
	if fetchClient == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "configured proxy pool has no usable members"})
		return
	}
	resp, err := fetchClient.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		writeJSON(w, resp.StatusCode, map[string]string{"error": "upstream /v1/models returned " + resp.Status})
		return
	}
	var fr fetchModelsResp
	if err := json.NewDecoder(resp.Body).Decode(&fr); err != nil {
		errJSON(w, err)
		return
	}
	var ms []store.Model
	for _, d := range fr.Data {
		if d.ID == "" {
			continue
		}
		ms = append(ms, store.Model{Name: d.ID, ProviderID: pid, Enabled: true})
	}
	created, err := a.St.UpsertFetchedModels(ms)
	if err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "created": created, "total": len(ms)})
}

// ---- combos ----

func (a *Admin) handleListCombos(w http.ResponseWriter, r *http.Request) {
	cs, err := a.St.ListCombos()
	if err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cs)
}

var strategies = map[string]bool{
	"failover": true, "fill_first": true, "round_robin": true, "weighted": true,
	"random": true, "least_used": true, "latency": true, "cost": true, "sticky": true,
}

// validCombo normalizes defaults and checks that every step references a
// model of its provider and keys that belong to that provider.
func (a *Admin) validCombo(c *store.Combo) string {
	if !strategies[c.Strategy] {
		return "unknown strategy"
	}
	if c.Name == "" || c.Serves == "" {
		return "name and serves required"
	}
	if len(c.Steps) == 0 {
		return "at least one step required"
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 3
	}
	if c.TimeoutMS <= 0 {
		c.TimeoutMS = 300000
	}
	if c.StickyTTL <= 0 {
		c.StickyTTL = 600
	}
	models, err := a.St.ListModels()
	if err != nil {
		return err.Error()
	}
	byID := make(map[int64]store.Model, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}
	keys, err := a.St.ListAllProviderKeyIDs()
	if err != nil {
		return err.Error()
	}
	for i := range c.Steps {
		st := &c.Steps[i]
		if st.Tier < 0 || st.KeyPolicy != "" && st.KeyPolicy != "weighted" && st.KeyPolicy != "ordered" {
			return "invalid tier or key policy"
		}
		m, ok := byID[st.ModelID]
		if !ok {
			return "step references unknown model"
		}
		if st.ProviderID == 0 {
			st.ProviderID = m.ProviderID
		}
		if m.ProviderID != st.ProviderID {
			return "step model does not belong to the selected provider"
		}
		for _, kid := range st.KeyIDs {
			pid, ok := keys[kid]
			if !ok || pid != st.ProviderID {
				return "step references a key of another provider"
			}
		}
		if st.Weight <= 0 {
			st.Weight = 1
		}
		st.Position = i
	}
	return ""
}

func (a *Admin) handleCreateCombo(w http.ResponseWriter, r *http.Request) {
	var c store.Combo
	if !jsonBody(w, r, &c) {
		return
	}
	if msg := a.validCombo(&c); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}
	c.Enabled = true
	if err := a.St.CreateCombo(&c); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (a *Admin) handleUpdateCombo(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	var c store.Combo
	if !jsonBody(w, r, &c) {
		return
	}
	c.ID = id
	if msg := a.validCombo(&c); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}
	if err := a.St.UpdateCombo(&c); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (a *Admin) handleDeleteCombo(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	if err := a.St.DeleteCombo(id); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleTestCombo shows the ordered candidate plan a request would take,
// with current per-step latency EWMA and key availability.
func (a *Admin) handleTestCombo(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	snap := a.Mgr.Load()
	combo := snap.Combos[id]
	if combo == nil {
		errJSON(w, store.ErrNotFound)
		return
	}
	rctx := &route.ReqCtx{Preview: true, SessionID: r.Header.Get("X-Session-ID")}
	plan := route.Order(combo, combo.Steps, rctx, a.Sticky)
	nowMS := time.Now().UnixMilli()
	type stepView struct {
		Tier        int     `json:"tier"`
		KeyPolicy   string  `json:"key_policy"`
		Unavailable string  `json:"unavailable,omitempty"`
		Position    int     `json:"position"`
		Model       string  `json:"model"`
		Provider    string  `json:"provider"`
		Protocol    string  `json:"protocol"`
		Keys        string  `json:"keys"`
		Weight      int64   `json:"weight"`
		EwmaTTFBMS  float64 `json:"ewma_ttfb_ms"`
		KeysActive  int     `json:"keys_active"`
		KeysCooled  int     `json:"keys_cooled"`
	}
	steps := make([]stepView, 0, len(plan))
	for i, s := range plan {
		v := stepView{Tier: s.Tier, KeyPolicy: s.KeyPolicy,
			Position: i + 1,
			Model:    s.Model.Name,
			Provider: s.Provider.Name, Protocol: s.Provider.Protocol,
			Keys:   fmt.Sprintf("%d/%d", len(s.Keys), len(s.Provider.Keys)),
			Weight: s.Weight, EwmaTTFBMS: s.Latency.Get(),
		}
		for _, k := range s.Keys {
			if k.Available(nowMS) && k.RateOK() {
				v.KeysActive++
			} else {
				v.KeysCooled++
			}
		}
		switch op := r.URL.Query().Get("operation"); {
		case (op == "responses" || op == "embeddings") && s.Provider.Protocol != "openai":
			v.Unavailable = "Requires OpenAI"
		case op == "count_tokens" && s.Provider.Protocol != "anthropic":
			v.Unavailable = "Requires Anthropic"
		case v.KeysActive == 0:
			v.Unavailable = "No eligible key"
		default:
			v.Unavailable = s.Provider.Runtime.Unavailable(s.Provider.MaxInflight, nowMS)
		}
		steps = append(steps, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"combo": map[string]any{"id": combo.ID, "name": combo.Name, "serves": combo.Serves, "strategy": combo.Strategy, "max_attempts": combo.MaxAttempts},
		"plan":  steps,
	})
}

// ---- endpoint keys ----

func (a *Admin) handleListEndpoints(w http.ResponseWriter, r *http.Request) {
	es, err := a.St.ListEndpointKeys()
	if err != nil {
		errJSON(w, err)
		return
	}
	snap := a.Mgr.Load()
	type epView struct {
		store.EndpointKey
		QuotaUsedTokens int64 `json:"quota_used_tokens"`
	}
	out := make([]epView, 0, len(es))
	for _, e := range es {
		v := epView{EndpointKey: e}
		if snap != nil {
			if se := snap.Endpoints[e.ID]; se != nil {
				v.QuotaUsedTokens = se.QuotaUsed.Load()
			}
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *Admin) handleVerifyEndpoint(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key string `json:"key"`
	}
	if !jsonBody(w, r, &body) {
		return
	}
	id, ok := pathID(r, "id")
	ep := a.Mgr.Load().KeyHash[crypto.HashKey(body.Key)]
	writeJSON(w, http.StatusOK, map[string]bool{"matches": ok && ep != nil && ep.Enabled && ep.ID == id})
}

func (a *Admin) handleRevealEndpoint(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id, ok := pathID(r, "id")
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid key ID"})
		return
	}
	encrypted, hash, err := a.St.EndpointSecret(id)
	if err != nil {
		errJSON(w, err)
		return
	}
	if encrypted == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Enter the original key once to enable copying."})
		return
	}
	raw, err := a.Cipher.Decrypt(encrypted)
	if err != nil || crypto.HashKey(string(raw)) != hash {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Could not decrypt the saved API key. Check the gateway master key."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"key": string(raw)})
}

func (a *Admin) handleSaveEndpointSecret(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid key ID"})
		return
	}
	var body struct {
		Key string `json:"key"`
	}
	if !jsonBody(w, r, &body) {
		return
	}
	encrypted, err := a.Cipher.Encrypt([]byte(body.Key))
	if err != nil {
		errJSON(w, err)
		return
	}
	match, err := a.St.SaveEndpointSecret(id, crypto.HashKey(body.Key), encrypted)
	if err != nil {
		errJSON(w, err)
		return
	}
	if !match {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "The value does not match the selected API key."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *Admin) handleExampleModels(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	snap := a.Mgr.Load()
	ep := snap.Endpoints[id]
	if !ok || ep == nil || !ep.Enabled {
		errJSON(w, store.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, exampleModelNames(snap, ep))
}

func exampleModelNames(snap *state.Snapshot, ep *state.Endpoint) []string {
	names := map[string]bool{}
	addCombo := func(c *state.Combo) {
		if !strings.Contains(c.Serves, "*") {
			names[c.Serves] = true
			return
		}
		matched := false
		for _, step := range c.Steps {
			if c.Matches(step.Model.Name) {
				names[step.Model.Name] = true
				matched = true
			}
		}
		if !matched {
			// A wildcard is a route pattern. Give callers a concrete alias.
			names[strings.ReplaceAll(c.Serves, "*", "example")] = true
		}
	}
	if len(ep.AllowedModels) != 0 {
		for name := range ep.AllowedModels {
			if snap.ResolveCombo(ep.DefaultComboID, name) != nil {
				names[name] = true
			}
		}
	} else if pinned := snap.Combos[ep.DefaultComboID]; pinned != nil {
		addCombo(pinned)
	} else {
		for _, c := range snap.Combos {
			addCombo(c)
		}
	}
	out := make([]string, 0, len(names))
	for name := range names {
		if name != "" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func (a *Admin) handleCreateEndpoint(w http.ResponseWriter, r *http.Request) {
	var e store.EndpointKey
	if !jsonBody(w, r, &e) {
		return
	}
	if e.Name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name required"})
		return
	}
	raw, err := crypto.GenEndpointKey()
	if err != nil {
		errJSON(w, err)
		return
	}
	e.KeyHash = crypto.HashKey(raw)
	e.KeyPrefix = raw[:8]
	e.Enabled = true
	e.KeyEncrypted, err = a.Cipher.Encrypt([]byte(raw))
	if err != nil {
		errJSON(w, err)
		return
	}
	if err := a.St.CreateEndpointKey(&e); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "key": raw, "endpoint": e})
}

func (a *Admin) handleUpdateEndpoint(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	es, err := a.St.ListEndpointKeys()
	if err != nil {
		errJSON(w, err)
		return
	}
	var cur *store.EndpointKey
	for i := range es {
		if es[i].ID == id {
			cur = &es[i]
			break
		}
	}
	if cur == nil {
		errJSON(w, store.ErrNotFound)
		return
	}
	var req struct {
		Name           *string  `json:"name"`
		RPMLimit       *int     `json:"rpm_limit"`
		TPMLimit       *int     `json:"tpm_limit"`
		QuotaTokens    *int64   `json:"quota_tokens"`
		AllowedModels  []string `json:"allowed_models"`
		DefaultComboID *int64   `json:"default_combo_id"`
		Enabled        *bool    `json:"enabled"`
	}
	if !jsonBody(w, r, &req) {
		return
	}
	if req.Name != nil {
		cur.Name = *req.Name
	}
	if req.RPMLimit != nil {
		cur.RPMLimit = *req.RPMLimit
	}
	if req.TPMLimit != nil {
		cur.TPMLimit = *req.TPMLimit
	}
	if req.QuotaTokens != nil {
		cur.QuotaTokens = *req.QuotaTokens
	}
	if req.AllowedModels != nil {
		cur.AllowedModels = req.AllowedModels
	}
	if req.DefaultComboID != nil {
		cur.DefaultComboID = *req.DefaultComboID
	}
	if req.Enabled != nil {
		cur.Enabled = *req.Enabled
	}
	if err := a.St.UpdateEndpointKey(cur); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cur)
}

func (a *Admin) handleDeleteEndpoint(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	if err := a.St.DeleteEndpointKey(id); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleBulkDeleteEndpoints removes many client keys in one request: one
// store transaction, one snapshot rebuild. Ids that don't exist are reported
// as missing and change nothing.
func (a *Admin) handleBulkDeleteEndpoints(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if !jsonBody(w, r, &req) {
		return
	}
	if len(req.IDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "ids required"})
		return
	}
	es, err := a.St.ListEndpointKeys()
	if err != nil {
		errJSON(w, err)
		return
	}
	exist := make(map[int64]bool, len(es))
	for _, e := range es {
		exist[e.ID] = true
	}
	doomed := make([]int64, 0, len(req.IDs))
	seen := map[int64]bool{}
	var missing []int64
	for _, id := range req.IDs {
		if seen[id] {
			continue // duplicate ids in the request count once
		}
		seen[id] = true
		if exist[id] {
			doomed = append(doomed, id)
		} else {
			missing = append(missing, id)
		}
	}
	if len(doomed) > 0 {
		if _, err := a.St.DeleteEndpointKeysByIDs(doomed); err != nil {
			errJSON(w, err)
			return
		}
		if err := a.rebuild(); err != nil {
			errJSON(w, err)
			return
		}
	}
	if missing == nil {
		missing = []int64{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": len(doomed), "missing": missing})
}

// ---- stats + health ----

func (a *Admin) handleStats(w http.ResponseWriter, r *http.Request) {
	a.Usage.ReadStats(func() { a.writeStats(w, r) })
}
func (a *Admin) writeStats(w http.ResponseWriter, r *http.Request) {
	rng := r.URL.Query().Get("range")
	now := time.Now().Unix()
	var from int64
	switch rng {
	case "15m":
		from = now - 900
	case "24h", "":
		from = now - 86400
	case "7d":
		from = now - 7*86400
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "range must be 15m|24h|7d"})
		return
	}
	rows, err := a.St.QueryUsage(from/60, now/60)
	if err != nil {
		errJSON(w, err)
		return
	}
	byModel, err := a.St.QueryUsageByModel(from/60, now/60)
	if err != nil {
		errJSON(w, err)
		return
	}
	byEndpoint, err := a.St.QueryUsageByEndpoint(from/60, now/60)
	if err != nil {
		errJSON(w, err)
		return
	}
	// merge the live (unflushed) per-dimension buckets on top of the flushed
	// SQLite rows, the same invariant as the per-minute merge below
	liveBuckets := a.Usage.LiveBuckets(from/60, now/60)
	lm := make(map[int64]int, len(byModel))
	for i, row := range byModel {
		lm[row.ModelID] = i
	}
	le := make(map[int64]int, len(byEndpoint))
	for i, row := range byEndpoint {
		le[row.EndpointID] = i
	}
	minutes := make(map[int64]int, len(rows))
	for i, row := range rows {
		minutes[row.Minute] = i
	}
	for _, b := range liveBuckets {
		mi, ok := lm[b.ModelID]
		if !ok {
			mi = len(byModel)
			lm[b.ModelID] = mi
			byModel = append(byModel, store.UsageByModelRow{ModelID: b.ModelID})
		}
		m := &byModel[mi]
		m.Requests += b.Requests
		m.Errors += b.Errors
		m.InputTokens += b.InTokens
		m.OutputTokens += b.OutTokens
		m.Cost += b.Cost
		ei, ok := le[b.EndpointID]
		if !ok {
			ei = len(byEndpoint)
			le[b.EndpointID] = ei
			byEndpoint = append(byEndpoint, store.UsageByEndpointRow{EndpointID: b.EndpointID})
		}
		e := &byEndpoint[ei]
		e.Requests += b.Requests
		e.Errors += b.Errors
		e.InputTokens += b.InTokens
		e.OutputTokens += b.OutTokens
		e.Cost += b.Cost
		i, ok := minutes[b.Minute]
		if !ok {
			i = len(rows)
			minutes[b.Minute] = i
			rows = append(rows, store.UsageRow{Minute: b.Minute})
		}
		row := &rows[i]
		row.Requests += b.Requests
		row.Errors += b.Errors
		row.InputTokens += b.InTokens
		row.OutputTokens += b.OutTokens
		row.Cost += b.Cost
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Minute < rows[j].Minute })
	// re-sort: live merges appended rows
	sort.Slice(byModel, func(i, j int) bool { return byModel[i].Requests > byModel[j].Requests })
	sort.Slice(byEndpoint, func(i, j int) bool { return byEndpoint[i].Requests > byEndpoint[j].Requests })
	// enrich breakdown rows with names from the live snapshot; roll models
	// up to providers server-side so the dashboard gets both dimensions.
	snap := a.Mgr.Load()
	type modelRow struct {
		store.UsageByModelRow
		ModelName    string `json:"model_name"`
		ProviderID   int64  `json:"provider_id"`
		ProviderName string `json:"provider_name"`
	}
	type providerRow struct {
		ID        int64   `json:"id"`
		Name      string  `json:"name"`
		Requests  int64   `json:"requests"`
		Errors    int64   `json:"errors"`
		InTokens  int64   `json:"input_tokens"`
		OutTokens int64   `json:"output_tokens"`
		Cost      float64 `json:"cost"`
	}
	modelsOut := make([]modelRow, 0, len(byModel))
	provAgg := map[int64]*providerRow{}
	for _, m := range byModel {
		row := modelRow{UsageByModelRow: m}
		if snap != nil {
			if sm := snap.Models[m.ModelID]; sm != nil {
				row.ModelName = sm.Name
				if p := snap.Providers[sm.ProviderID]; p != nil {
					row.ProviderID = p.ID
					row.ProviderName = p.Name
				}
			}
		}
		if row.ModelName == "" {
			row.ModelName = "#" + strconv.FormatInt(m.ModelID, 10)
		}
		modelsOut = append(modelsOut, row)
		if row.ProviderID != 0 {
			agg := provAgg[row.ProviderID]
			if agg == nil {
				agg = &providerRow{ID: row.ProviderID, Name: row.ProviderName}
				provAgg[row.ProviderID] = agg
			}
			agg.Requests += m.Requests
			agg.Errors += m.Errors
			agg.InTokens += m.InputTokens
			agg.OutTokens += m.OutputTokens
			agg.Cost += m.Cost
		}
	}
	byProvider := make([]providerRow, 0, len(provAgg))
	for _, p := range provAgg {
		byProvider = append(byProvider, *p)
	}
	sort.Slice(byProvider, func(i, j int) bool { return byProvider[i].Requests > byProvider[j].Requests })

	type endpointRow struct {
		store.UsageByEndpointRow
		Name        string `json:"name"`
		Enabled     bool   `json:"enabled"`
		QuotaUsed   int64  `json:"quota_used"`
		QuotaTokens int64  `json:"quota_tokens"`
	}
	endpointsOut := make([]endpointRow, 0, len(byEndpoint))
	for _, e := range byEndpoint {
		row := endpointRow{UsageByEndpointRow: e}
		if snap != nil {
			if ep := snap.Endpoints[e.EndpointID]; ep != nil {
				row.Name = ep.Name
				row.Enabled = ep.Enabled
				row.QuotaUsed = ep.QuotaUsed.Load()
				row.QuotaTokens = ep.QuotaTokens
			}
		}
		if row.Name == "" {
			row.Name = "#" + strconv.FormatInt(e.EndpointID, 10)
		}
		endpointsOut = append(endpointsOut, row)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"minutes":     rows,
		"by_model":    modelsOut,
		"by_provider": byProvider,
		"by_endpoint": endpointsOut,
	})
}

func (a *Admin) handleHealth(w http.ResponseWriter, r *http.Request) {
	snap := a.Mgr.Load()
	if snap == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ready": false})
		return
	}
	nowMS := time.Now().UnixMilli()
	type keyView struct {
		ID               int64  `json:"id"`
		ProviderID       int64  `json:"provider_id"`
		ProviderName     string `json:"provider_name"`
		Name             string `json:"name"`
		Status           string `json:"status"`
		CooldownRemainMS int64  `json:"cooldown_remain_ms"`
		Calls            int64  `json:"calls"`
		Errors           int64  `json:"errors"`
		LastStatus       int64  `json:"last_status"`
		LastErrMS        int64  `json:"last_err_ms"`
	}
	keys := make([]keyView, 0, len(snap.Keys))
	for _, k := range snap.Keys {
		calls, errs, lastStatus, lastErrMS := k.Health.CallStats()
		name := k.Name
		if name == "" {
			name = "#" + strconv.FormatInt(k.ID, 10)
		}
		pname := ""
		if p := snap.Providers[k.ProviderID]; p != nil {
			pname = p.Name
		}
		keys = append(keys, keyView{ID: k.ID, ProviderID: k.ProviderID, ProviderName: pname,
			Name: name, Status: k.Status,
			CooldownRemainMS: k.Health.CooldownRemaining(nowMS),
			Calls:            calls, Errors: errs, LastStatus: lastStatus, LastErrMS: lastErrMS})
	}
	// cooling keys first, then most errors
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].CooldownRemainMS > 0 != (keys[j].CooldownRemainMS > 0) {
			return keys[i].CooldownRemainMS > 0
		}
		if keys[i].Errors != keys[j].Errors {
			return keys[i].Errors > keys[j].Errors
		}
		return keys[i].Calls > keys[j].Calls
	})
	type proxyHealth struct {
		ID               int64    `json:"id"`
		Name             string   `json:"name"`
		Scheme           string   `json:"scheme"`
		Host             string   `json:"host"`
		SkipTLSVerify    bool     `json:"skip_tls_verify"`
		Enabled          bool     `json:"enabled"`
		Calls            int64    `json:"calls"`
		Errors           int64    `json:"errors"`
		CooldownRemainMS int64    `json:"cooldown_remain_ms"`
		UsedBy           []string `json:"used_by"`
	}
	proxies := make([]proxyHealth, 0, len(snap.Proxies))
	usedBy := map[int64][]string{}
	for _, p := range snap.Providers {
		for _, px := range p.Proxies {
			usedBy[px.ID] = append(usedBy[px.ID], p.Name)
		}
	}
	now := time.Now().UnixMilli()
	for _, px := range snap.Proxies {
		calls, errs := px.Breaker.Stats()
		v := proxyHealth{ID: px.ID, Name: px.Name, Scheme: px.Scheme, Host: px.Host,
			SkipTLSVerify: px.SkipTLSVerify, Enabled: px.Enabled, UsedBy: usedBy[px.ID],
			Calls: calls, Errors: errs,
			CooldownRemainMS: px.Breaker.CooldownRemainingMS(now)}
		if v.UsedBy == nil {
			v.UsedBy = []string{}
		}
		proxies = append(proxies, v)
	}
	sort.Slice(proxies, func(i, j int) bool {
		if proxies[i].CooldownRemainMS > 0 != (proxies[j].CooldownRemainMS > 0) {
			return proxies[i].CooldownRemainMS > 0
		}
		return proxies[i].Calls > proxies[j].Calls
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ready":     true,
		"providers": len(snap.Providers),
		"models":    len(snap.Models),
		"combos":    len(snap.Combos),
		"endpoints": len(snap.Endpoints),
		"keys":      keys,
		"proxies":   proxies,
	})
}

func (a *Admin) handleRecent(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.Usage.Recent())
}
