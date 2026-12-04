package state

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"fastgateway/internal/egress"
)

func newTestProxy(id int64, b *ProxyBreaker) *Proxy {
	return &Proxy{ID: id, Name: "p", Scheme: "http", Host: "127.0.0.1:1",
		Enabled: true, Breaker: b, Client: &http.Client{}}
}

func TestProxyBreakerBackoff(t *testing.T) {
	var b ProxyBreaker
	now := int64(1_000_000)
	if b.Cooled(now) {
		t.Fatal("a fresh breaker must be open")
	}
	b.Fail(now)
	if !b.Cooled(now) {
		t.Fatal("one failure must cool the proxy")
	}
	if r := b.CooldownRemainingMS(now); r != 10_000 {
		t.Fatalf("first cooldown = %dms, want 10000ms", r)
	}
	b.Fail(now)
	b.Fail(now)
	if r := b.CooldownRemainingMS(now); r != 40_000 {
		t.Fatalf("third cooldown = %dms, want 40000ms", r)
	}
	// cap: 10s << 10 would exceed the 10min cap
	for range 20 {
		b.Fail(now)
	}
	if r := b.CooldownRemainingMS(now); r > 10*60*1000 {
		t.Fatalf("cooldown %dms exceeds the 10min cap", r)
	}
	b.Success()
	if b.Cooled(now) || b.CooldownRemainingMS(now) != 0 {
		t.Fatal("success must clear the cooldown")
	}
	calls, errs := b.Stats()
	if calls != 24 || errs != 23 {
		t.Fatalf("stats (%d,%d), want (24,23)", calls, errs)
	}
}

func TestPickClientRotation(t *testing.T) {
	a, b := &ProxyBreaker{}, &ProxyBreaker{}
	pool := []*Proxy{newTestProxy(1, a), newTestProxy(2, b)}
	p := &Provider{Client: &http.Client{}, Proxies: pool, ProxyCursor: &atomic.Uint64{}}
	now := time.Now().UnixMilli()

	var got []*Proxy
	for range 4 {
		_, px := p.PickClient(now)
		got = append(got, px)
	}
	want := []*Proxy{pool[0], pool[1], pool[0], pool[1]}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pick %d = proxy %d, want %d", i, got[i].ID, want[i].ID)
		}
	}

	// a cooled member is skipped, rotation continues past it
	b.Fail(now)
	seen := map[int64]int{}
	for range 4 {
		_, px := p.PickClient(now)
		seen[px.ID]++
	}
	if seen[2] != 0 || seen[1] != 4 {
		t.Fatalf("cooled member must be skipped, got %v", seen)
	}

	// every member cooled: best effort picks the earliest expiry
	a.Fail(now)
	c := &ProxyBreaker{}
	c.until.Store(now + 1) // expires first
	pool = append(pool, newTestProxy(3, c))
	p.Proxies = pool
	_, px := p.PickClient(now)
	if px.ID != 3 {
		t.Fatalf("fully cooled pool must pick the earliest expiry, got %d", px.ID)
	}
}

func TestPickClientDirectWithoutPool(t *testing.T) {
	p := &Provider{Client: &http.Client{}}
	c, px := p.PickClient(0)
	if px != nil || c != p.Client {
		t.Fatal("no pool must yield the direct client")
	}
}

func TestPickClientWithoutCursor(t *testing.T) {
	// hand-built providers (tests) may lack a cursor: still route via the pool
	a := &ProxyBreaker{}
	p := &Provider{Client: &http.Client{}, Proxies: []*Proxy{newTestProxy(1, a)}}
	c, px := p.PickClient(0)
	if px == nil || px.ID != 1 || c != px.Client {
		t.Fatal("cursorless provider must use its pool member")
	}
}

func TestProxyClientCacheRebuildsOnTLSModeChange(t *testing.T) {
	m := NewManager()
	u, err := egress.Parse("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	c1 := m.proxyClientLocked(7, u, false)
	c2 := m.proxyClientLocked(7, u, false)
	if c1 != c2 {
		t.Fatal("identical configuration must reuse the cached client")
	}
	c3 := m.proxyClientLocked(7, u, true)
	if c3 == c2 {
		t.Fatal("a TLS-mode change must rebuild the client")
	}
	if it := c3.Transport.(*http.Transport); !it.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("the rebuilt client must skip verification")
	}
	if st := c2.Transport.(*http.Transport); st.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("the secure client must be untouched")
	}
}
