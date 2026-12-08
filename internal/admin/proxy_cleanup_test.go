package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"fastgateway/internal/state"
	"fastgateway/internal/store"
)

func TestProxyAutoDeleteSettings(t *testing.T) {
	_, _, mux := newTestAdmin(t)
	path := "/proxies/auto-delete"
	doReq(t, mux, "GET", path, "", false, 401)
	doReq(t, mux, "PUT", path, `{"enabled":true,"min_success_percent":60}`, false, 401)
	read := func(want store.ProxyAutoDelete) {
		t.Helper()
		var got store.ProxyAutoDelete
		if err := json.Unmarshal(doReq(t, mux, "GET", path, "", true, 200).Body.Bytes(), &got); err != nil || got != want {
			t.Fatalf("settings: %+v, %v; want %+v", got, err, want)
		}
	}
	read(store.ProxyAutoDelete{MinSuccessPercent: 60})
	doReq(t, mux, "PUT", path, `{"enabled":true,"min_success_percent":75}`, true, 200)
	for _, body := range []string{`{}`, `{"enabled":false}`, `{"min_success_percent":70}`,
		`{"enabled":true,"min_success_percent":-1}`, `{"enabled":true,"min_success_percent":101}`, `{"enabled":true,"min_success_percent":0.5}`} {
		doReq(t, mux, "PUT", path, body, true, 400)
	}
	read(store.ProxyAutoDelete{Enabled: true, MinSuccessPercent: 75})
}

func runCleanupTick(a *Admin) {
	stop, done := make(chan struct{}), make(chan struct{})
	ticks := make(chan time.Time)
	go func() {
		defer close(done)
		a.RunProxyAutoDelete(stop, ticks)
	}()
	ticks <- time.Now()
	close(stop)
	<-done
}

func TestProxyAutoDeleteSkipsReconfiguredProxy(t *testing.T) {
	a, st, mux := newTestAdmin(t)
	doReq(t, mux, "POST", "/proxies", `{"name":"proxy","url":"http://old.invalid"}`, true, 200)
	doReq(t, mux, "PUT", "/proxies/auto-delete", `{"enabled":true,"min_success_percent":100}`, true, 200)
	proxies, err := st.ListProxies()
	if err != nil || len(proxies) != 1 {
		t.Fatalf("proxy list: %+v, %v", proxies, err)
	}
	p := proxies[0]
	br := a.Mgr.Load().Proxies[p.ID].Breaker
	for range 101 {
		br.Fail(0)
	}
	// Simulate the gap between committing a TLS edit and publishing its snapshot.
	p.URLEncrypted = nil
	p.SkipTLSVerify = true
	if err := st.UpdateProxy(&p); err != nil {
		t.Fatal(err)
	}
	runCleanupTick(a)
	if err := a.rebuild(); err != nil {
		t.Fatal(err)
	}
	px := a.Mgr.Load().Proxies[p.ID]
	if px == nil || px.Breaker == br {
		t.Fatal("an edited proxy was deleted or inherited the old connection history")
	}
	if calls, errs := px.Breaker.Stats(); calls != 0 || errs != 0 {
		t.Fatal("replacement counters should start at zero")
	}
}

func TestProxyAutoDeleteThresholdAndEgress(t *testing.T) {
	a, st, mux := newTestAdmin(t)
	addProxy := func(name string) int64 {
		t.Helper()
		response := doReq(t, mux, "POST", "/proxies", fmt.Sprintf(`{"name":%q,"url":"http://%s.invalid"}`, name, name), true, 200)
		var p store.Proxy
		if err := json.Unmarshal(response.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		return p.ID
	}
	small, equal, bad := addProxy("small"), addProxy("equal"), addProxy("bad")
	addProvider := func(name string, ids ...int64) store.Provider {
		p := store.Provider{Name: name, BaseURL: "http://example.invalid", Protocol: "openai", Enabled: true, ProxyIDs: ids}
		if err := st.CreateProvider(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	blocked := addProvider("blocked", bad)
	mixed := addProvider("mixed", equal, bad, small)
	direct := addProvider("direct")
	if err := a.rebuild(); err != nil {
		t.Fatal(err)
	}
	mark := func(id int64, successes, failures int) {
		b := a.Mgr.Load().Proxies[id].Breaker
		for range successes {
			b.Success()
		}
		for range failures {
			b.Fail(time.Now().UnixMilli())
		}
	}
	mark(small, 0, 100)
	mark(equal, 63, 42) // exactly 60%
	mark(bad, 60, 41)   // 101 calls, just below 60%
	runCleanupTick(a)
	if got, _ := st.ListProxies(); len(got) != 3 {
		t.Fatal("disabled policy removed proxies")
	}
	path := "/proxies/auto-delete"
	doReq(t, mux, "PUT", path, `{"enabled":true,"min_success_percent":59}`, true, 200)
	runCleanupTick(a)
	if got, _ := st.ListProxies(); len(got) != 3 {
		t.Fatal("custom threshold ignored")
	}
	doReq(t, mux, "PUT", path, `{"enabled":true,"min_success_percent":60}`, true, 200)
	runCleanupTick(a)
	snap := a.Mgr.Load()
	if snap.Proxies[bad] != nil || len(snap.Proxies) != 2 || snap.Providers[direct.ID].EgressUnavailable() {
		t.Fatal("unexpected registry or disruption to a direct provider")
	}
	if ps := snap.Providers[mixed.ID].Proxies; len(ps) != 2 || ps[0].ID != equal || ps[1].ID != small {
		t.Fatal("surviving pool order changed")
	}
	assertBlocked := func(m *state.Manager) {
		t.Helper()
		p := m.Load().Providers[blocked.ID]
		if client, _ := p.PickClient(time.Now().UnixMilli()); client != nil || !p.EgressUnavailable() {
			t.Fatal("auto-delete allowed a direct connection")
		}
	}
	assertBlocked(a.Mgr)
	providers, err := st.ListProviders()
	if err != nil || !providers[0].ProxyPoolBlocked || len(providers[0].ProxyIDs) != 0 || !slices.Equal(providers[1].ProxyIDs, []int64{equal, small}) {
		t.Fatalf("stored pools: %+v, %v", providers, err)
	}
	// A fresh manager has no in-memory state. The block survives a rebuild
	// and editing unrelated provider fields.
	a.Mgr = state.NewManager()
	p := providers[0]
	p.ProxyPoolBlocked, p.Name = false, "renamed"
	if err := st.UpdateProvider(&p); err != nil {
		t.Fatal(err)
	}
	if err := a.rebuild(); err != nil {
		t.Fatal(err)
	}
	assertBlocked(a.Mgr)
	addPath := fmt.Sprintf("/providers/%d/proxies", blocked.ID)
	doReq(t, mux, "POST", addPath, fmt.Sprintf(`{"proxy_ids":[%d]}`, small), true, 200)
	if _, px := a.Mgr.Load().Providers[blocked.ID].PickClient(0); px == nil || px.ID != small {
		t.Fatal("replacement proxy not selected")
	}
	directPath := fmt.Sprintf("/providers/%d/direct", blocked.ID)
	doReq(t, mux, "POST", directPath, "", true, http.StatusConflict)
	mark(small, 0, 101)
	doReq(t, mux, "PUT", path, `{"enabled":false,"min_success_percent":60}`, true, 200)
	runCleanupTick(a)
	if a.Mgr.Load().Proxies[small] == nil {
		t.Fatal("disabling the rule did not stop deletion")
	}
	doReq(t, mux, "PUT", path, `{"enabled":true,"min_success_percent":60}`, true, 200)
	runCleanupTick(a)
	assertBlocked(a.Mgr)
	doReq(t, mux, "POST", directPath, "", false, 401)
	doReq(t, mux, "POST", directPath, "", true, 200)
	if client, px := a.Mgr.Load().Providers[blocked.ID].PickClient(0); client == nil || px != nil {
		t.Fatal("explicit direct connection not restored")
	}
	if replacement := addProxy("replacement"); replacement <= bad {
		t.Fatal("replacement reused a deleted proxy ID")
	}
	stale := fmt.Sprintf(`{"ids":[%d,%d]}`, bad, bad)
	resp := doReq(t, mux, "POST", "/proxies/bulk-delete", stale, true, 200)
	var report struct {
		Deleted int
		Missing []int64
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &report); err != nil || report.Deleted != 0 || !slices.Equal(report.Missing, []int64{bad}) {
		t.Fatalf("stale deletion: %+v, %v", report, err)
	}
}
