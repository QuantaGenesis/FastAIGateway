// Package state holds the immutable routing snapshot swapped via atomic
// pointer. The proxy reads one snapshot per request and never takes a lock;
// admin mutations rebuild and swap. Mutable health/latency/limiter/quota
// objects live outside the snapshot and are shared by pointer identity so
// they survive rebuilds.
//
// v2: a combo is a list of steps; each step selects a provider, one of its
// catalog models, and an optional subset of its keys. The client-visible
// model name is combos.serves (exact or '*' glob); models are a pure
// upstream catalog and carry no public name.
package state

import (
	"crypto/tls"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fastgateway/internal/egress"
	"fastgateway/internal/health"
	"fastgateway/internal/ratelimit"
	"fastgateway/internal/store"
)

// ---- snapshot types (read-only on the hot path except embedded atomics) ----

type Key struct {
	ID         int64
	ProviderID int64
	Name       string
	Plaintext  string // decrypted once at build; never serialized
	Weight     int64
	Status     string // active|disabled
	Health     *health.KeyHealth
	RPM        *ratelimit.Limiter
	TPM        *ratelimit.Limiter
}

func (k *Key) Available(nowMS int64) bool {
	return k.Status == "active" && !k.Health.Cooled(nowMS)
}

// RateOK screens the key against its RPM/TPM windows without consuming
// anything. A key at its limit is treated like a cooled key. nil limiters
// (keys hand-built outside Build) count as unlimited.
func (k *Key) RateOK() bool {
	if k.RPM != nil && !k.RPM.CanAllow(1) {
		return false
	}
	if k.TPM != nil && !k.TPM.CanAllow(1) {
		return false
	}
	return true
}

// TakeRPM consumes one RPM unit for an actual upstream attempt. Returns
// false (consuming nothing) when the key is at its RPM limit.
func (k *Key) TakeRPM() bool {
	if k.RPM == nil {
		return true
	}
	return k.RPM.Allow(1)
}

type Provider struct {
	MaxInflight   int
	Runtime       *ProviderState
	ID            int64
	Name          string
	BaseURL       string
	Protocol      string // openai|anthropic
	AuthHeader    string
	ExtraHeaders  map[string]string
	Enabled       bool
	Keys          []*Key // all keys of the provider, ordered by id
	Client        *http.Client
	ProxyRequired bool           // provider has assigned proxy IDs, including disabled members
	Proxies       []*Proxy       // usable egress pool in configured order
	ProxyCursor   *atomic.Uint64 // pool round-robin cursor, shared across rebuilds
}

// HasKey reports whether any usable key exists in the full provider pool.
func (p *Provider) HasKey(excluded func(int64) bool, nowMS int64) bool {
	for _, k := range p.Keys {
		if k.Available(nowMS) && !excluded(k.ID) {
			return true
		}
	}
	return false
}

// Model is a provider catalog entry. Name is what the provider expects.
type Model struct {
	ID                              int64
	Name                            string
	ProviderID                      int64
	Provider                        *Provider
	Enabled                         bool
	InputPrice                      float64 // per 1M tokens
	OutputPrice                     float64
	CacheReadPrice, CacheWritePrice *float64
	ContextWindow, MaxOutputTokens  int
	store.ModelMetadata             // raw report, for detecting an unpublished sync
}

// Step is one combo candidate: a provider, one of its models, and a key
// subset (nil = all of the provider's keys). Key selection is a weighted
// round-robin over the subset, lock-free via one atomic cursor.
type Step struct {
	KeyPolicy string
	Tier      int
	ID        int64
	Provider  *Provider
	Model     *Model
	Keys      []*Key // step pool; equals Provider.Keys when the step pins no keys
	Weight    int64
	Latency   *health.MemberLatency // EWMA TTFB, keyed (comboID, stepID)
	UseCount  *atomic.Int64         // least_used counter
	prefixSum []int64               // weighted RR over the step's OWN key subset
	Cursor    atomic.Uint64
}

// PickKey returns the next usable key from the step's pool by weighted
// round-robin, skipping disabled, cooled-down, and rate-limited keys and any
// key for which excluded returns true. The picked key's RPM window is charged
// for the attempt; the caller settles TPM from actual usage. Lock-free; nil
// when nothing is usable.
func (s *Step) PickKey(excluded func(int64) bool, nowMS, estimate int64) *Key {
	n := len(s.Keys)
	if n == 0 {
		return nil
	}
	start := 0
	if s.KeyPolicy != "ordered" {
		cursor := s.Cursor.Add(1) - 1
		total := s.totalWeight()
		if total > 0 {
			start = pickWeighted(s.prefixSum, int64(cursor%uint64(total)))
		} else {
			start = int(cursor % uint64(n))
		}
	}
	for offset := range n {
		k := s.Keys[(start+offset)%n]
		if !k.Available(nowMS) || excluded(k.ID) || !k.TPM.Reserve(estimate) {
			continue
		}
		if k.TakeRPM() {
			return k
		}
		k.TPM.Settle(estimate, 0)
	}
	return nil
}

// HasKey reports whether the step has any usable key in its pool.
func (s *Step) HasKey(excluded func(int64) bool, nowMS int64) bool {
	for _, k := range s.Keys {
		if k.Available(nowMS) && !excluded(k.ID) && k.RateOK() {
			return true
		}
	}
	return false
}

// InitPool recomputes the weighted round-robin prefix sums from the step's
// key subset. Called by Build and by tests constructing steps by hand.
func (s *Step) InitPool() {
	s.prefixSum = s.prefixSum[:0]
	if len(s.Keys) == 0 {
		return
	}
	var largest int64
	for _, k := range s.Keys {
		largest = max(largest, k.Weight)
	}
	var shift uint
	for largest>>shift > math.MaxInt64/int64(len(s.Keys)) {
		shift++
	}
	var sum int64
	for _, k := range s.Keys {
		sum += max(1, k.Weight>>shift)
		s.prefixSum = append(s.prefixSum, sum)
	}
}

func (s *Step) totalWeight() int64 {
	if len(s.prefixSum) == 0 {
		return 0
	}
	return s.prefixSum[len(s.prefixSum)-1]
}

// pickWeighted: target in [0,total); prefixSum[i] is the sum of weights 0..i.
// idx is the first i with prefixSum[i] > target. Combined with the
// monotonically increasing cursor this yields smooth weighted round-robin.
func pickWeighted(prefix []int64, target int64) int {
	lo, hi := 0, len(prefix)-1
	for lo <= hi {
		mid := (lo + hi) / 2
		if prefix[mid] > target {
			if mid == 0 || prefix[mid-1] <= target {
				return mid
			}
			hi = mid - 1
		} else {
			lo = mid + 1
		}
	}
	return -1
}

type Combo struct {
	ID              int64
	Name            string
	Serves          string
	Strategy        string
	MaxAttempts     int
	TimeoutMS       int
	StickyTTL       int
	Limits          store.ModelLimits // safe across all enabled steps
	InputModalities []string
	Steps           []*Step       // sorted by position
	Cursor          atomic.Uint64 // round_robin cursor
}

// ServesGlob reports whether the combo's serves pattern matches the
// requested model name. Exact names short-circuit.
func (c *Combo) Matches(model string) bool {
	if c.Serves == model {
		return true
	}
	return matchGlob(c.Serves, model)
}

// matchGlob implements '*' wildcards (no path separators involved).
func matchGlob(pattern, name string) bool {
	if !strings.Contains(pattern, "*") {
		return pattern == name
	}
	parts := strings.Split(pattern, "*")
	if !strings.HasPrefix(name, parts[0]) {
		return false
	}
	name = name[len(parts[0]):]
	if n := len(parts) - 1; n > 0 {
		last := parts[n]
		if len(name) < len(last) || !strings.HasSuffix(name, last) {
			return false
		}
		name = name[:len(name)-len(last)]
		parts = parts[1:n]
	}
	for _, p := range parts {
		if p == "" {
			continue
		}
		i := strings.Index(name, p)
		if i < 0 {
			return false
		}
		name = name[i+len(p):]
	}
	return true
}

type Endpoint struct {
	ID             int64
	Name           string
	RPMLimit       int
	TPMLimit       int
	QuotaTokens    int64
	QuotaUsed      *atomic.Int64 // shared across rebuilds
	Inflight       *atomic.Int64 // shared across rebuilds
	AllowedModels  map[string]bool
	DefaultComboID int64
	Enabled        bool
	RPM            *ratelimit.Limiter
	TPM            *ratelimit.Limiter
}

type Snapshot struct {
	Providers      map[int64]*Provider
	Models         map[int64]*Model
	Keys           map[int64]*Key
	Proxies        map[int64]*Proxy
	Endpoints      map[int64]*Endpoint
	KeyHash        map[string]*Endpoint // sha256 hex -> endpoint
	Combos         map[int64]*Combo
	CombosByServes map[string][]*Combo // exact serves match, deterministic by id
	ComboPatterns  []*Combo            // serves contains '*'; longest pattern first
	ComboServes    []string            // distinct exact serves of enabled combos, sorted
}

// ResolveCombo applies the endpoint pin, then exact names and wildcard routes.
func (s *Snapshot) ResolveCombo(defaultComboID int64, model string) *Combo {
	if defaultComboID != 0 {
		if c := s.Combos[defaultComboID]; c != nil {
			return c
		}
	}
	if cs := s.CombosByServes[model]; len(cs) > 0 {
		return cs[0] // deterministic: snapshot order (by id)
	}
	for _, c := range s.ComboPatterns { // sorted longest-pattern-first
		if c.Matches(model) {
			return c
		}
	}
	return nil
}

// ---- manager ----

type clientEntry struct {
	runtime *ProviderState
	baseURL string
	client  *http.Client
}

type Manager struct {
	buildMu sync.Mutex
	ptr     atomic.Pointer[Snapshot]

	mu            sync.Mutex // guards the derived-state maps below (admin path only)
	keyHealth     map[int64]*health.KeyHealth
	stepLatency   map[[2]int64]*health.MemberLatency // (comboID, stepID)
	stepUseCount  map[[2]int64]*atomic.Int64         // (comboID, stepID)
	keyRPM        map[int64]*ratelimit.Limiter
	keyTPM        map[int64]*ratelimit.Limiter
	epRPM         map[int64]*ratelimit.Limiter
	epTPM         map[int64]*ratelimit.Limiter
	epQuota       map[int64]*atomic.Int64
	epInflight    map[int64]*atomic.Int64
	clients       map[int64]clientEntry
	proxyBreakers map[int64]*ProxyBreaker
	proxyClients  map[int64]proxyClientEntry
	provProxyCur  map[int64]*atomic.Uint64
}

func NewManager() *Manager {
	return &Manager{
		keyHealth:     map[int64]*health.KeyHealth{},
		stepLatency:   map[[2]int64]*health.MemberLatency{},
		stepUseCount:  map[[2]int64]*atomic.Int64{},
		keyRPM:        map[int64]*ratelimit.Limiter{},
		keyTPM:        map[int64]*ratelimit.Limiter{},
		epRPM:         map[int64]*ratelimit.Limiter{},
		epTPM:         map[int64]*ratelimit.Limiter{},
		epQuota:       map[int64]*atomic.Int64{},
		epInflight:    map[int64]*atomic.Int64{},
		clients:       map[int64]clientEntry{},
		proxyBreakers: map[int64]*ProxyBreaker{},
		proxyClients:  map[int64]proxyClientEntry{},
		provProxyCur:  map[int64]*atomic.Uint64{},
	}
}

func (m *Manager) Load() *Snapshot { return m.ptr.Load() }

func (m *Manager) Health(keyID int64) *health.KeyHealth {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.keyHealth[keyID]
	if h == nil {
		h = &health.KeyHealth{}
		m.keyHealth[keyID] = h
	}
	return h
}

// HealthView returns a debug view of key cooldowns (admin only).
type KeyHealthView struct {
	KeyID            int64 `json:"key_id"`
	CooldownUntilMS  int64 `json:"cooldown_until_ms"`
	CooldownRemainMS int64 `json:"cooldown_remain_ms"`
}

func (m *Manager) healthOf(keyID int64) *health.KeyHealth {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.keyHealth[keyID]
}

func (m *Manager) HealthSnapshot() []KeyHealthView {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UnixMilli()
	var out []KeyHealthView
	for id, h := range m.keyHealth {
		if until := h.CooldownUntilMS.Load(); until > now {
			out = append(out, KeyHealthView{KeyID: id, CooldownUntilMS: until, CooldownRemainMS: until - now})
		}
	}
	return out
}

// ClearCooldown clears a key's cooldown (used by the prober / admin).
func (m *Manager) ClearCooldown(keyID int64) {
	if h := m.healthOf(keyID); h != nil {
		h.Clear()
	}
}

// client returns a cached http.Client for the provider. Callers that
// already hold m.mu (Build) use clientLocked directly.
func (m *Manager) client(p store.Provider) *http.Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.clientLocked(p)
}

func (m *Manager) clientLocked(p store.Provider) *http.Client {
	if e, ok := m.clients[p.ID]; ok && e.baseURL == p.BaseURL {
		return e.client
	}
	c := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			MaxIdleConns:        200,
			MaxIdleConnsPerHost: 100,
			MaxConnsPerHost:     0,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
			ForceAttemptHTTP2:   true,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		},
	}
	m.clients[p.ID] = clientEntry{runtime: &ProviderState{}, baseURL: p.BaseURL, client: c}
	return c
}

// Build loads everything from the store and installs a new snapshot.
// Called at boot and after every admin mutation.
func (m *Manager) Build(st *store.Store, decrypt func([]byte) (string, error)) error {
	m.buildMu.Lock()
	defer m.buildMu.Unlock()
	providers, err := st.ListProviders()
	if err != nil {
		return err
	}
	keyRows, encs, err := st.ListAllProviderKeys()
	if err != nil {
		return err
	}
	models, err := st.ListModels()
	if err != nil {
		return err
	}
	combos, err := st.ListCombos()
	if err != nil {
		return err
	}
	endpoints, err := st.ListEndpointKeys()
	if err != nil {
		return err
	}
	proxies, err := st.ListProxies()
	if err != nil {
		return err
	}
	quotaUsed, err := st.TokensUsedByEndpoint()
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	snap := &Snapshot{
		Providers:      map[int64]*Provider{},
		Models:         map[int64]*Model{},
		Keys:           map[int64]*Key{},
		Proxies:        map[int64]*Proxy{},
		Endpoints:      map[int64]*Endpoint{},
		KeyHash:        map[string]*Endpoint{},
		Combos:         map[int64]*Combo{},
		CombosByServes: map[string][]*Combo{},
	}

	// egress proxies: decrypt into memory once; clients are cached per id
	// and shared by every provider pool that references the proxy
	breakers := make(map[int64]*ProxyBreaker, len(proxies))
	for _, pr := range proxies {
		br := m.proxyBreakers[pr.ID]
		if !br.matches(pr.URLEncrypted, pr.SkipTLSVerify) {
			br = &ProxyBreaker{encryptedURL: pr.URLEncrypted, insecure: pr.SkipTLSVerify}
		}
		breakers[pr.ID] = br
		px := &Proxy{ID: pr.ID, Name: pr.Name, Scheme: pr.Scheme, Host: pr.Host,
			SkipTLSVerify: pr.SkipTLSVerify, Enabled: pr.Enabled, Breaker: br}
		pt, err := decrypt(pr.URLEncrypted)
		if err == nil {
			if u, perr := egress.Parse(pt); perr == nil {
				px.URL, px.Client = u.String(), m.proxyClientLocked(pr.ID, u, pr.SkipTLSVerify)
			}
		}
		// undecryptable or invalid rows stay out of the snapshot's routable
		// set but keep their breaker so admin views still render
		if px.Client != nil {
			snap.Proxies[pr.ID] = px
		}
	}

	m.proxyBreakers = breakers
	for id, entry := range m.proxyClients {
		if snap.Proxies[id] == nil {
			entry.client.CloseIdleConnections()
			delete(m.proxyClients, id)
		}
	}

	// providers
	for _, p := range providers {
		client := m.clientLocked(p)
		cur := m.provProxyCur[p.ID]
		if cur == nil {
			cur = &atomic.Uint64{}
			m.provProxyCur[p.ID] = cur
		}
		prov := &Provider{MaxInflight: p.MaxInflight, Runtime: m.clients[p.ID].runtime,
			ID: p.ID, Name: p.Name, BaseURL: p.BaseURL, Protocol: p.Protocol,
			AuthHeader: p.AuthHeader, ExtraHeaders: p.ExtraHeaders, Enabled: p.Enabled,
			Client: client, ProxyCursor: cur, ProxyRequired: p.ProxyPoolBlocked || len(p.ProxyIDs) > 0,
		}
		for _, pid := range p.ProxyIDs {
			if px := snap.Proxies[pid]; px != nil && px.Enabled {
				prov.Proxies = append(prov.Proxies, px)
			}
		}
		snap.Providers[p.ID] = prov
	}

	// keys (grouped per provider)
	keysByProv := map[int64][]*Key{}
	for i, kr := range keyRows {
		h := m.keyHealth[kr.ID]
		if h == nil {
			h = &health.KeyHealth{}
			m.keyHealth[kr.ID] = h
		}
		// Reuse the cached limiter only while the configured limit is
		// unchanged; a limit change replaces the limiter so admin edits
		// apply without a restart (window state resets, which is the
		// expected meaning of a limit change).
		rpm := m.keyRPM[kr.ID]
		if rpm == nil || rpm.Limit() != kr.RPMLimit {
			rpm = ratelimit.New(kr.RPMLimit, 60)
			m.keyRPM[kr.ID] = rpm
		}
		tpm := m.keyTPM[kr.ID]
		if tpm == nil || tpm.Limit() != kr.TPMLimit {
			tpm = ratelimit.New(kr.TPMLimit, 60)
			m.keyTPM[kr.ID] = tpm
		}
		pt, err := decrypt(encs[i])
		if err != nil {
			kr.Status = "disabled"
		}
		k := &Key{
			ID: kr.ID, ProviderID: kr.ProviderID, Name: kr.Name, Plaintext: pt,
			Weight: int64(kr.Weight), Status: kr.Status, Health: h, RPM: rpm, TPM: tpm,
		}
		if kr.Weight <= 0 {
			k.Weight = 1
		}
		snap.Keys[kr.ID] = k
		keysByProv[kr.ProviderID] = append(keysByProv[kr.ProviderID], k)
	}
	for id, p := range snap.Providers {
		p.Keys = keysByProv[id]
	}

	// models (provider catalog)
	for _, mr := range models {
		limits := mr.Limits()
		snap.Models[mr.ID] = &Model{
			ID: mr.ID, Name: mr.Name,
			ProviderID: mr.ProviderID, Provider: snap.Providers[mr.ProviderID],
			Enabled: mr.Enabled, InputPrice: mr.InputPrice, OutputPrice: mr.OutputPrice,
			CacheReadPrice: mr.CacheReadPrice, CacheWritePrice: mr.CacheWritePrice,
			ContextWindow: limits.ContextWindow, MaxOutputTokens: limits.MaxOutputTokens, ModelMetadata: mr.ModelMetadata,
		}
	}

	// combos + steps
	servesSet := map[string]bool{}
	for _, cr := range combos {
		if !cr.Enabled {
			continue
		}
		cs := &Combo{
			ID: cr.ID, Name: cr.Name, Serves: cr.Serves, Strategy: cr.Strategy,
			MaxAttempts: cr.MaxAttempts, TimeoutMS: cr.TimeoutMS, StickyTTL: cr.StickyTTL,
		}
		if cs.MaxAttempts < 1 {
			cs.MaxAttempts = 1
		}
		if cs.TimeoutMS <= 0 {
			cs.TimeoutMS = 300000
		}
		if cs.StickyTTL <= 0 {
			cs.StickyTTL = 600
		}
		for _, sr := range cr.Steps {
			model := snap.Models[sr.ModelID]
			provider := snap.Providers[sr.ProviderID]
			if model == nil || !model.Enabled || provider == nil || !provider.Enabled {
				continue
			}
			lat := m.stepLatency[[2]int64{cr.ID, sr.ID}]
			if lat == nil {
				lat = &health.MemberLatency{}
				m.stepLatency[[2]int64{cr.ID, sr.ID}] = lat
			}
			uc := m.stepUseCount[[2]int64{cr.ID, sr.ID}]
			if uc == nil {
				uc = &atomic.Int64{}
				m.stepUseCount[[2]int64{cr.ID, sr.ID}] = uc
			}
			w := int64(sr.Weight)
			if w <= 0 {
				w = 1
			}
			st := &Step{KeyPolicy: sr.KeyPolicy, Tier: sr.Tier, ID: sr.ID, Provider: provider, Model: model, Weight: w, Latency: lat, UseCount: uc}
			if len(sr.KeyIDs) > 0 {
				for _, kid := range sr.KeyIDs {
					if k := snap.Keys[kid]; k != nil && k.ProviderID == provider.ID {
						st.Keys = append(st.Keys, k)
					}
				}
			} else {
				st.Keys = provider.Keys
			}
			st.InitPool()
			cs.Steps = append(cs.Steps, st)
		}
		if len(cs.Steps) == 0 {
			continue // nothing routable
		}
		// A failover can reach any enabled step. Zero (unknown) on even
		// one step suppresses just that advertised field for the combo.
		first := cs.Steps[0].Model
		textInput, imageInput := first.TextInput, first.ImageInput
		cs.Limits = store.ModelLimits{ContextWindow: first.ContextWindow, MaxOutputTokens: first.MaxOutputTokens}
		for _, step := range cs.Steps[1:] {
			cs.Limits.ContextWindow = min(cs.Limits.ContextWindow, step.Model.ContextWindow)
			cs.Limits.MaxOutputTokens = min(cs.Limits.MaxOutputTokens, step.Model.MaxOutputTokens)
			textInput = textInput && step.Model.TextInput
			imageInput = imageInput && step.Model.ImageInput
		}
		if textInput {
			cs.InputModalities = append(cs.InputModalities, "text")
		}
		if imageInput {
			cs.InputModalities = append(cs.InputModalities, "image")
		}
		snap.Combos[cs.ID] = cs
		if strings.Contains(cs.Serves, "*") {
			snap.ComboPatterns = append(snap.ComboPatterns, cs)
		} else {
			snap.CombosByServes[cs.Serves] = append(snap.CombosByServes[cs.Serves], cs)
			servesSet[cs.Serves] = true
		}
	}
	// longest pattern wins; ties broken by id for determinism
	sort.Slice(snap.ComboPatterns, func(i, j int) bool {
		a, b := snap.ComboPatterns[i], snap.ComboPatterns[j]
		if len(a.Serves) != len(b.Serves) {
			return len(a.Serves) > len(b.Serves)
		}
		return a.ID < b.ID
	})
	for s := range servesSet {
		snap.ComboServes = append(snap.ComboServes, s)
	}
	sort.Strings(snap.ComboServes)

	// endpoint keys
	for _, er := range endpoints {
		// Same limit-change rule as provider keys above.
		rpm := m.epRPM[er.ID]
		if rpm == nil || rpm.Limit() != er.RPMLimit {
			rpm = ratelimit.New(er.RPMLimit, 60)
			m.epRPM[er.ID] = rpm
		}
		tpm := m.epTPM[er.ID]
		if tpm == nil || tpm.Limit() != er.TPMLimit {
			tpm = ratelimit.New(er.TPMLimit, 60)
			m.epTPM[er.ID] = tpm
		}
		q := m.epQuota[er.ID]
		if q == nil {
			q = &atomic.Int64{}
			q.Store(quotaUsed[er.ID])
			m.epQuota[er.ID] = q
		}
		fl := m.epInflight[er.ID]
		if fl == nil {
			fl = &atomic.Int64{}
			m.epInflight[er.ID] = fl
		}
		allowed := map[string]bool{}
		for _, mn := range er.AllowedModels {
			allowed[mn] = true
		}
		es := &Endpoint{
			ID: er.ID, Name: er.Name, RPMLimit: er.RPMLimit, TPMLimit: er.TPMLimit,
			QuotaTokens: er.QuotaTokens, QuotaUsed: q, Inflight: fl, AllowedModels: allowed,
			DefaultComboID: er.DefaultComboID, Enabled: er.Enabled, RPM: rpm, TPM: tpm,
		}
		snap.Endpoints[er.ID] = es
		snap.KeyHash[er.KeyHash] = es
	}

	m.ptr.Store(snap)
	return nil
}
