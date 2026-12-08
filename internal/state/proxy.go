// Egress proxies in the routing snapshot: the pool type, the failure
// breaker, and the per-attempt pick. Proxies attach to providers as an
// ordered pool (providers.proxy_ids); rotation state and breakers live in
// the manager's derived-state maps so they survive snapshot rebuilds.
package state

import (
	"bytes"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"fastgateway/internal/egress"
)

// Proxy is one egress proxy in the snapshot. URL is decrypted at build time
// and never leaves the process; Client is shared by every provider whose
// pool includes this proxy. SkipTLSVerify is carried for admin views; the
// flag itself is already baked into Client at build time.
type Proxy struct {
	ID            int64
	Name          string
	Scheme        string
	Host          string // credential-free host:port for display
	URL           string // decrypted; never serialized
	SkipTLSVerify bool
	Enabled       bool
	Breaker       *ProxyBreaker // shared across rebuilds
	Client        *http.Client
}

// ProxyBreaker tracks proxy liveness from observed connect failures. Only
// connect-phase failures (attempt status 0 while the request itself is still
// alive) cool the proxy: upstream 4xx/5xx responses prove the tunnel works
// and must not be attributed to the proxy. A success resets the streak.
type ProxyBreaker struct {
	// Connection settings that produced these samples, immutable after construction.
	encryptedURL []byte
	insecure     bool
	until        atomic.Int64 // cooldown expiry, unix ms; 0 = open
	failures     atomic.Int64 // consecutive connect failures
	calls        atomic.Int64
	errs         atomic.Int64
	lastErr      atomic.Int64 // unix ms of the last failure
}

const (
	proxyBaseCooldownMS = 10_000         // 10s, doubling per consecutive failure
	proxyMaxCooldownMS  = 10 * 60 * 1000 // cap 10min
	proxyMaxShift       = 6              // 10s << 6 = 640s > cap, so the cap binds
)

// Fail records one connect failure and extends the cooldown:
// 10s, 20s, 40s, ... capped at 10min.
func (b *ProxyBreaker) Fail(nowMS int64) {
	if b == nil {
		return
	}
	b.calls.Add(1)
	b.errs.Add(1)
	b.lastErr.Store(nowMS)
	n := b.failures.Add(1)
	d := int64(proxyBaseCooldownMS) << min(n-1, proxyMaxShift)
	if d > proxyMaxCooldownMS {
		d = proxyMaxCooldownMS
	}
	for {
		cur := b.until.Load()
		until := nowMS + d
		if cur >= until {
			return
		}
		if b.until.CompareAndSwap(cur, until) {
			return
		}
	}
}

// Success records one completed round trip: the failure streak ends and the
// cooldown clears (the tunnel demonstrably works again).
func (b *ProxyBreaker) Success() {
	if b == nil {
		return
	}
	b.calls.Add(1)
	b.failures.Store(0)
	b.until.Store(0)
}

func (b *ProxyBreaker) Cooled(nowMS int64) bool {
	return b != nil && b.until.Load() > nowMS
}

// CooldownRemainingMS reports the remaining cooldown (0 when open); admin view.
func (b *ProxyBreaker) CooldownRemainingMS(nowMS int64) int64 {
	if b == nil {
		return 0
	}
	if r := b.until.Load() - nowMS; r > 0 {
		return r
	}
	return 0
}

// Stats returns process-lifetime attempt counters for admin views.
func (b *ProxyBreaker) Stats() (calls, errors int64) {
	if b == nil {
		return 0, 0
	}
	// Fail increments calls before errors. Read errors first so a concurrent
	// failure cannot inflate the failure rate used for deletion.
	errors = b.errs.Load()
	return b.calls.Load(), errors
}

func (b *ProxyBreaker) matches(encryptedURL []byte, insecure bool) bool {
	return b != nil && b.insecure == insecure && bytes.Equal(b.encryptedURL, encryptedURL)
}

// ProxyConnectionStats ignores an old snapshot if a proxy was replaced or edited.
func (s *Snapshot) ProxyConnectionStats(id int64, encryptedURL []byte, insecure bool) (int64, int64) {
	if px := s.Proxies[id]; px != nil && px.Breaker.matches(encryptedURL, insecure) {
		return px.Breaker.Stats()
	}
	return 0, 0
}

// earliest returns the pool member whose cooldown expires first — the
// best-effort choice when every member is cooled. Cooldown is a heuristic,
// not a verdict; trying the soonest-to-recover member beats failing the
// request outright, and a configured pool must never silently fall back to
// direct egress.
func earliest(ps []*Proxy) *Proxy {
	var best *Proxy
	for _, px := range ps {
		if best == nil || px.Breaker.until.Load() < best.Breaker.until.Load() {
			best = px
		}
	}
	return best
}

func (p *Provider) EgressUnavailable() bool { return p.ProxyRequired && len(p.Proxies) == 0 }

// PickClient returns the client for one upstream attempt and the proxy it
// goes through (nil = direct). Members are taken by round-robin over the
// configured pool order, skipping cooled members; a fully cooled pool
// degrades to the member with the earliest expiry. The returned proxy is
// what the caller reports breaker outcomes against.
func (p *Provider) PickClient(nowMS int64) (*http.Client, *Proxy) {
	if p.EgressUnavailable() {
		return nil, nil
	}
	if len(p.Proxies) == 0 {
		return p.Client, nil
	}
	n := len(p.Proxies)
	if p.ProxyCursor == nil { // hand-built provider outside Build: no rotation
		px := earliest(p.Proxies)
		return px.Client, px
	}
	start := int((p.ProxyCursor.Add(1) - 1) % uint64(n))
	for off := range n {
		px := p.Proxies[(start+off)%n]
		if !px.Breaker.Cooled(nowMS) {
			return px.Client, px
		}
	}
	px := earliest(p.Proxies)
	return px.Client, px
}

// proxyClientEntry caches the http.Client built for one proxy id; url and
// insecure are the configuration the client was built from, so editing
// either rebuilds it (dropping the old idle connections).
type proxyClientEntry struct {
	url      string
	insecure bool
	client   *http.Client
}

// proxyClientLocked returns the cached client for proxy id, building it when
// absent or when the stored URL or TLS mode changed (the old client's idle
// connections are dropped so no stale tunnel outlives the edit). Callers
// must hold m.mu.
func (m *Manager) proxyClientLocked(id int64, u *url.URL, insecure bool) *http.Client {
	raw := u.String()
	if e, ok := m.proxyClients[id]; ok && e.url == raw && e.insecure == insecure {
		return e.client
	}
	client, err := egress.Client(u, insecure)
	if err != nil {
		return nil // unreachable: Build validates the URL before caching
	}
	if old, ok := m.proxyClients[id]; ok {
		old.client.CloseIdleConnections()
	}
	m.proxyClients[id] = proxyClientEntry{url: raw, insecure: insecure, client: client}
	return client
}

// ProxyState returns breaker counters for the admin health view.
type ProxyStateView struct {
	Calls            int64 `json:"calls"`
	Errors           int64 `json:"errors"`
	CooldownRemainMS int64 `json:"cooldown_remain_ms"`
}

func (m *Manager) ProxyState(id int64) ProxyStateView {
	m.mu.Lock()
	b := m.proxyBreakers[id]
	m.mu.Unlock()
	now := time.Now().UnixMilli()
	if b == nil {
		return ProxyStateView{}
	}
	calls, errs := b.Stats()
	return ProxyStateView{Calls: calls, Errors: errs, CooldownRemainMS: b.CooldownRemainingMS(now)}
}

// ClearProxyCooldown re-opens a proxy for traffic (admin action).
func (m *Manager) ClearProxyCooldown(id int64) {
	m.mu.Lock()
	b := m.proxyBreakers[id]
	m.mu.Unlock()
	if b != nil {
		b.until.Store(0)
		b.failures.Store(0)
	}
}
