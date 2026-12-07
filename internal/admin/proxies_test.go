package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fastgateway/internal/crypto"
	"fastgateway/internal/state"
	"fastgateway/internal/store"
)

func authorizeTestSession(t *testing.T, a *Admin) {
	t.Helper()
	const hash = "test-session-hash"
	if err := a.St.SetAdminPasswordHash(hash); err != nil {
		t.Fatal(err)
	}
	a.sessions["admin-test"] = adminSession{expires: time.Now().Add(time.Minute), passwordHash: hash}
}

func newTestAdmin(t *testing.T) (*Admin, *store.Store, *http.ServeMux) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cipher, err := crypto.NewCipher(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	a := New(st, state.NewManager(), nil, cipher, nil)
	authorizeTestSession(t, a)
	mux := http.NewServeMux()
	a.Register(mux)
	return a, st, mux
}

func doReq(t *testing.T, mux *http.ServeMux, method, path, body string, authed bool, status int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/admin/api"+path, strings.NewReader(body))
	if authed {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin-test"})
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != status {
		t.Fatalf("%s %s returned %d, want %d (body: %s)", method, path, rec.Code, status, rec.Body.String())
	}
	return rec
}

func TestPasswordChangeInvalidatesIssuedSession(t *testing.T) {
	_, st, mux := newTestAdmin(t)
	doReq(t, mux, "GET", "/me", "", true, http.StatusOK)
	if err := st.SetAdminPasswordHash("rotated-test-hash"); err != nil {
		t.Fatal(err)
	}
	doReq(t, mux, "GET", "/me", "", true, http.StatusUnauthorized)
}

func TestAddProviderProxies(t *testing.T) {
	_, st, mux := newTestAdmin(t)
	p := store.Provider{Name: "provider", BaseURL: "http://upstream.invalid", Protocol: "openai", Enabled: true}
	if err := st.CreateProvider(&p); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for i := range 4 {
		rec := doReq(t, mux, "POST", "/proxies", fmt.Sprintf(`{"name":"p%d","url":"http://proxy.invalid","enabled":%t}`, i, i != 3), true, 200)
		var px store.Proxy
		if err := json.Unmarshal(rec.Body.Bytes(), &px); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, px.ID)
	}
	path := fmt.Sprintf("/providers/%d/proxies", p.ID)
	add := func(status int, chosen ...int64) {
		body, _ := json.Marshal(map[string][]int64{"proxy_ids": chosen})
		doReq(t, mux, "POST", path, string(body), true, status)
	}
	add(200, ids[1])
	add(409, ids[2], ids[3]) // disabled member rejects the whole batch
	add(409, ids[2], 9999)
	add(200, ids[0], ids[1], ids[2])
	add(200, ids[0], ids[2]) // retry
	add(400)
	doReq(t, mux, "POST", path, `{"proxy_ids":[1]}`, false, 401)
	got, err := st.ListProviders()
	if err != nil || len(got) != 1 || !slices.Equal(got[0].ProxyIDs, []int64{ids[1], ids[0], ids[2]}) || got[0].BaseURL != p.BaseURL {
		t.Fatalf("unexpected provider after appending proxies: %v, %v", got, err)
	}
}

func TestClearProviderProxies(t *testing.T) {
	a, st, mux := newTestAdmin(t)
	const count = 100
	var urls []string
	for i := range count {
		urls = append(urls, fmt.Sprintf("http://proxy-%d.invalid:8080", i))
	}
	doReq(t, mux, "POST", "/proxies/bulk", `{"urls":`+strconv.Quote(strings.Join(urls, "\n"))+`}`, true, 200)
	proxies, err := st.ListProxies()
	if err != nil || len(proxies) != count {
		t.Fatalf("imported %d proxies: %v", len(proxies), err)
	}
	var ids []int64
	for _, px := range proxies {
		ids = append(ids, px.ID)
	}
	target := store.Provider{Name: "target", Protocol: "openai", BaseURL: "http://target.invalid", Enabled: true, ProxyIDs: ids}
	other := store.Provider{Name: "other", Protocol: "openai", BaseURL: "http://other.invalid", Enabled: true, ProxyIDs: ids}
	for _, p := range []*store.Provider{&target, &other} {
		if err := st.CreateProvider(p); err != nil {
			t.Fatal(err)
		}
	}
	path := fmt.Sprintf("/providers/%d/proxies", target.ID)
	doReq(t, mux, "DELETE", path, "", false, 401)
	doReq(t, mux, "DELETE", "/providers/9999/proxies", "", true, 404)
	doReq(t, mux, "DELETE", path, "", true, 200)
	snap := a.Mgr.Load()
	cleared := snap.Providers[target.ID]
	if cleared == nil || cleared.ProxyRequired || len(cleared.Proxies) != 0 {
		t.Fatal("cleared provider should use direct egress")
	}
	shared := snap.Providers[other.ID]
	if shared == nil || !shared.ProxyRequired || len(shared.Proxies) != count || len(snap.Proxies) != count {
		t.Fatal("expected all shared proxies to remain routable through the other provider")
	}
	doReq(t, mux, "DELETE", path, "", true, 200) // retry on an empty pool
}

func TestProxyCRUDAndViews(t *testing.T) {
	_, st, mux := newTestAdmin(t)

	// invalid scheme and malformed urls are rejected
	doReq(t, mux, "POST", "/proxies", `{"name":"x","url":"ftp://h:21"}`, true, 400)
	doReq(t, mux, "POST", "/proxies", `{"name":"x","url":"http://h:99999"}`, true, 400)
	doReq(t, mux, "POST", "/proxies", `{"name":"x","url":"http://h:1/path"}`, true, 400)
	doReq(t, mux, "POST", "/proxies", `{"name":"","url":"http://h:80"}`, true, 400)
	doReq(t, mux, "POST", "/proxies", `{"name":"x"}`, true, 400)

	created := doReq(t, mux, "POST", "/proxies",
		`{"name":"eu-egress","url":"socks5://u:secret@10.0.0.5:1080","skip_tls_verify":true}`, true, 200)
	var p store.Proxy
	if json.Unmarshal(created.Body.Bytes(), &p) != nil {
		t.Fatal("create must return proxy JSON")
	}
	if p.Scheme != "socks5" || p.Host != "10.0.0.5:1080" || p.URLEncrypted != nil || p.ID == 0 {
		t.Fatalf("unexpected proxy view: %+v", p)
	}
	if !p.SkipTLSVerify {
		t.Fatal("skip_tls_verify must round-trip on create")
	}
	if strings.Contains(created.Body.String(), "secret") || strings.Contains(created.Body.String(), "u:") {
		t.Fatal("create response leaked credentials")
	}
	// the stored secret must be the normalized URL and decrypt cleanly
	rows, err := st.ListProxies()
	if err != nil || len(rows) != 1 {
		t.Fatalf("list: %v %v", rows, err)
	}
	if raw, _ := aDecrypt(t, rows[0].URLEncrypted); raw != "socks5://u:secret@10.0.0.5:1080" {
		t.Fatalf("stored url = %q", raw)
	}

	// list view: no secrets, empty used_by
	listed := doReq(t, mux, "GET", "/proxies", "", true, 200).Body.String()
	for _, banned := range []string{"secret", "socks5://", `"url"`} {
		if strings.Contains(listed, banned) {
			t.Fatalf("list view leaked %q: %s", banned, listed)
		}
	}
	if !strings.Contains(listed, `"used_by":[]`) {
		t.Fatalf("list view must include used_by: %s", listed)
	}

	// rename + disable without resending the URL keeps the secret
	doReq(t, mux, "PUT", "/proxies/"+strconv.FormatInt(p.ID, 10),
		`{"name":"eu-egress-2","enabled":false}`, true, 200)
	rows, _ = st.ListProxies()
	if rows[0].Name != "eu-egress-2" || rows[0].Enabled {
		t.Fatalf("update did not apply: %+v", rows[0])
	}
	if raw, _ := aDecrypt(t, rows[0].URLEncrypted); raw != "socks5://u:secret@10.0.0.5:1080" {
		t.Fatal("update without url must keep the stored secret")
	}
	if !rows[0].SkipTLSVerify {
		t.Fatal("update without skip_tls_verify must keep the stored flag")
	}
	// toggling the flag without the URL also keeps the secret
	doReq(t, mux, "PUT", "/proxies/"+strconv.FormatInt(p.ID, 10),
		`{"skip_tls_verify":false}`, true, 200)
	rows, _ = st.ListProxies()
	if rows[0].SkipTLSVerify {
		t.Fatal("skip flag update did not apply")
	}
	if raw, _ := aDecrypt(t, rows[0].URLEncrypted); raw != "socks5://u:secret@10.0.0.5:1080" {
		t.Fatal("skip flag update must keep the stored secret")
	}
	// the flag is visible in list views
	listed = doReq(t, mux, "GET", "/proxies", "", true, 200).Body.String()
	if !strings.Contains(listed, `"skip_tls_verify":false`) {
		t.Fatalf("list view must include the flag: %s", listed)
	}
	// a bad replacement URL is rejected and changes nothing
	doReq(t, mux, "PUT", "/proxies/"+strconv.FormatInt(p.ID, 10),
		`{"url":"garbage://"}`, true, 400)

	// provider create pins the proxy; unknown ids are rejected
	pv := doReq(t, mux, "POST", "/providers",
		`{"name":"prov","base_url":"http://up.invalid","protocol":"openai","proxy_ids":[`+strconv.FormatInt(p.ID, 10)+`]}`, true, 200)
	var createdProv store.Provider
	if json.Unmarshal(pv.Body.Bytes(), &createdProv) != nil || len(createdProv.ProxyIDs) != 1 {
		t.Fatalf("provider create must accept proxy_ids: %s", pv.Body.String())
	}
	doReq(t, mux, "POST", "/providers",
		`{"name":"prov2","base_url":"http://up.invalid","proxy_ids":[999]}`, true, 400)

	// list shows the provider as a user of the proxy
	listed = doReq(t, mux, "GET", "/proxies", "", true, 200).Body.String()
	if !strings.Contains(listed, `"used_by":["prov"]`) {
		t.Fatalf("proxy list must report the provider: %s", listed)
	}

	// deleting the proxy scrubs it from the provider pool
	doReq(t, mux, "DELETE", "/proxies/"+strconv.FormatInt(p.ID, 10), "", true, 200)
	provs, _ := st.ListProviders()
	if len(provs) != 1 || len(provs[0].ProxyIDs) != 0 {
		t.Fatalf("proxy delete must scrub provider pools: %+v", provs)
	}
	doReq(t, mux, "DELETE", "/proxies/12345", "", true, 404)

	// auth guard
	doReq(t, mux, "GET", "/proxies", "", false, 401)
	doReq(t, mux, "POST", "/proxies", `{"name":"x","url":"http://h"}`, false, 401)
}

const userProxyList = "socks5://10.1.0.1:6461\n" +
	"http://10.1.0.2:4145\n" +
	"socks4://10.1.0.3:1080\n" +
	"socks5://10.1.0.4:10919\n" +
	"https://10.1.0.5:1080\n"

func TestBulkCreateProxies(t *testing.T) {
	_, st, mux := newTestAdmin(t)

	// first import: every line of the list is valid and new
	rec := doReq(t, mux, "POST", "/proxies/bulk",
		`{"urls":`+strconv.Quote(userProxyList)+`}`, true, 200)
	var res struct {
		Created    []store.Proxy `json:"created"`
		Duplicates []string      `json:"duplicates"`
		Failed     []struct {
			Line  int    `json:"line"`
			URL   string `json:"url"`
			Error string `json:"error"`
		} `json:"failed"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil {
		t.Fatalf("bad response: %s", rec.Body.String())
	}
	if len(res.Created) != 5 || len(res.Duplicates) != 0 || len(res.Failed) != 0 {
		t.Fatalf("created=%d dup=%d failed=%d, want 5/0/0 (%s)", len(res.Created), len(res.Duplicates), len(res.Failed), rec.Body.String())
	}
	byScheme := map[string]bool{}
	for _, p := range res.Created {
		byScheme[p.Scheme] = true
		if p.Name == "" || p.URLEncrypted != nil || !p.Enabled || p.SkipTLSVerify {
			t.Fatalf("unexpected created row: %+v", p)
		}
	}
	for _, s := range []string{"socks5", "http", "socks4", "https"} {
		if !byScheme[s] {
			t.Fatalf("scheme %s missing from import: %+v", s, byScheme)
		}
	}
	rows, _ := st.ListProxies()
	if len(rows) != 5 {
		t.Fatalf("registry holds %d proxies, want 5", len(rows))
	}

	// re-import: everything is now an exact duplicate
	rec = doReq(t, mux, "POST", "/proxies/bulk",
		`{"urls":`+strconv.Quote(userProxyList)+`}`, true, 200)
	json.Unmarshal(rec.Body.Bytes(), &res)
	if len(res.Created) != 0 || len(res.Duplicates) != 5 || len(res.Failed) != 0 {
		t.Fatalf("re-import: created=%d dup=%d failed=%d, want 0/5/0", len(res.Created), len(res.Duplicates), len(res.Failed))
	}

	// mixed list: invalid line reported with its physical line number,
	// blanks ignored, existing line reported as duplicate
	mixed := "socks5://10.0.0.1:1080\n" +
		"\n" +
		"ftp://bad.example:21\n" +
		"not a url\n" +
		"socks5://10.1.0.1:6461\n"
	rec = doReq(t, mux, "POST", "/proxies/bulk", `{"urls":`+strconv.Quote(mixed)+`}`, true, 200)
	json.Unmarshal(rec.Body.Bytes(), &res)
	if len(res.Created) != 1 || res.Created[0].Name != "socks5-10.0.0.1:1080" {
		t.Fatalf("mixed import created=%+v", res.Created)
	}
	if len(res.Duplicates) != 1 || res.Duplicates[0] != "socks5://10.1.0.1:6461" {
		t.Fatalf("mixed import duplicates=%v", res.Duplicates)
	}
	if len(res.Failed) != 2 {
		t.Fatalf("mixed import failed=%+v", res.Failed)
	}
	if res.Failed[0].Line != 3 || res.Failed[1].Line != 4 {
		t.Fatalf("failures must carry physical line numbers, got %+v", res.Failed)
	}

	// same address, different credentials: imported with a name suffix
	rec = doReq(t, mux, "POST", "/proxies/bulk",
		`{"urls":"socks5://user:pass@10.1.0.1:6461"}`, true, 200)
	json.Unmarshal(rec.Body.Bytes(), &res)
	if len(res.Created) != 1 || res.Created[0].Name != "socks5-10.1.0.1:6461-2" {
		t.Fatalf("same-address import must use a name suffix, got %+v", res.Created)
	}

	// the imported socks4 row is fully functional in the registry
	rows, _ = st.ListProxies()
	for _, p := range rows {
		if p.Scheme == "socks4" && p.Host != "10.1.0.3:1080" {
			t.Fatalf("socks4 row malformed: %+v", p)
		}
	}

	doReq(t, mux, "POST", "/proxies/bulk", `{"urls":""}`, true, 400)
	doReq(t, mux, "POST", "/proxies/bulk", `{"urls":"   \n \n"}`, true, 400)
	doReq(t, mux, "POST", "/proxies/bulk", `{"urls":"x"}`, false, 401)
}

func TestBulkDeleteProxies(t *testing.T) {
	_, st, mux := newTestAdmin(t)

	// three proxies; the first is pinned on a provider pool
	var ids []int64
	for i, name := range []string{"p1", "p2", "p3"} {
		rec := doReq(t, mux, "POST", "/proxies",
			`{"name":"`+name+`","url":"http://10.0.0.`+strconv.Itoa(i+1)+`:8080"}`, true, 200)
		var p store.Proxy
		if json.Unmarshal(rec.Body.Bytes(), &p) != nil || p.ID == 0 {
			t.Fatalf("create %s: %s", name, rec.Body.String())
		}
		ids = append(ids, p.ID)
	}
	doReq(t, mux, "POST", "/providers",
		`{"name":"prov","base_url":"http://up.invalid","proxy_ids":[`+strconv.FormatInt(ids[0], 10)+`]}`, true, 200)

	// bulk delete two known ids plus one unknown; the pinned proxy goes too
	rec := doReq(t, mux, "POST", "/proxies/bulk-delete",
		`{"ids":[`+strconv.FormatInt(ids[0], 10)+`,`+strconv.FormatInt(ids[2], 10)+`,999]}`, true, 200)
	var res struct {
		Deleted int64   `json:"deleted"`
		Missing []int64 `json:"missing"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil || res.Deleted != 2 || len(res.Missing) != 1 || res.Missing[0] != 999 {
		t.Fatalf("bulk delete response: %s", rec.Body.String())
	}
	rows, err := st.ListProxies()
	if err != nil || len(rows) != 1 || rows[0].ID != ids[1] {
		t.Fatalf("registry after bulk delete: %+v (%v)", rows, err)
	}
	provs, _ := st.ListProviders()
	if len(provs) != 1 || len(provs[0].ProxyIDs) != 0 {
		t.Fatalf("bulk delete must scrub provider pools: %+v", provs)
	}

	// duplicate ids in the request count once and delete exactly once
	rec = doReq(t, mux, "POST", "/proxies/bulk-delete",
		`{"ids":[`+strconv.FormatInt(ids[1], 10)+`,`+strconv.FormatInt(ids[1], 10)+`]}`, true, 200)
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil || res.Deleted != 1 {
		t.Fatalf("duplicate ids must delete once: %s", rec.Body.String())
	}
	rows, _ = st.ListProxies()
	if len(rows) != 0 {
		t.Fatalf("registry must be empty: %+v", rows)
	}

	// guards: empty and missing ids are rejected; auth is required
	doReq(t, mux, "POST", "/proxies/bulk-delete", `{}`, true, 400)
	doReq(t, mux, "POST", "/proxies/bulk-delete", `{"ids":[]}`, true, 400)
	doReq(t, mux, "POST", "/proxies/bulk-delete", `{"ids":"nope"}`, true, 400)
	doReq(t, mux, "POST", "/proxies/bulk-delete", `{"ids":[1]}`, false, 401)
}

func TestProxyCheck(t *testing.T) {
	_, _, mux := newTestAdmin(t)
	if target, err := proxyCheckTarget(" "); err != nil || target != "https://api.openai.com/v1/models" {
		t.Fatalf("default check target = %q, %v", target, err)
	}
	// the "proxy" is a plain http server: Go's transport sends absolute-form
	// requests to it when configured as an http proxy, so it doubles as a
	// working proxy for the check
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodConnect && r.Host == "api.openai.com:443":
			w.WriteHeader(http.StatusForbidden)
		case r.URL.String() == "http://checktarget.invalid/ping":
			w.WriteHeader(http.StatusOK)
		case r.URL.String() == "http://checktarget.invalid/blocked?probe=1":
			w.WriteHeader(http.StatusForbidden)
		case r.URL.String() == "http://checktarget.invalid/login":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			t.Errorf("unexpected probe %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(target.Close)

	created := doReq(t, mux, "POST", "/proxies",
		`{"name":"local","url":"http://`+strings.TrimPrefix(target.URL, "http://")+`"}`, true, 200)
	var p store.Proxy
	json.Unmarshal(created.Body.Bytes(), &p)

	rec := doReq(t, mux, "POST", "/proxies/"+strconv.FormatInt(p.ID, 10)+"/check",
		`{"url":"http://checktarget.invalid/ping"}`, true, 200)
	var res struct {
		OK        bool   `json:"ok"`
		Status    int    `json:"status"`
		Detail    string `json:"detail"`
		LatencyMS int64  `json:"latency_ms"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil || !res.OK || res.Status != 200 {
		t.Fatalf("check through working proxy = %+v (%s)", res, rec.Body.String())
	}
	path := "/proxies/" + strconv.FormatInt(p.ID, 10) + "/check"
	for _, tc := range []struct {
		body   string
		ok     bool
		status int
	}{
		{`{"url":"http://checktarget.invalid/blocked?probe=1"}`, false, 403},
		{`{}`, false, 403}, // default HTTPS target, forbidden at CONNECT
		{`{"url":"http://checktarget.invalid/login"}`, true, 401},
	} {
		rec := doReq(t, mux, "POST", path, tc.body, true, 200)
		if json.Unmarshal(rec.Body.Bytes(), &res) != nil || res.OK != tc.ok || res.Status != tc.status ||
			!strings.Contains(res.Detail, http.StatusText(tc.status)) {
			t.Errorf("check %s: got %s", tc.body, rec.Body)
		}
	}

	// a dead proxy reports a connect error, not a 500
	dead := doReq(t, mux, "POST", "/proxies",
		`{"name":"dead","url":"http://127.0.0.1:1"}`, true, 200)
	var dp store.Proxy
	json.Unmarshal(dead.Body.Bytes(), &dp)
	rec = doReq(t, mux, "POST", "/proxies/"+strconv.FormatInt(dp.ID, 10)+"/check", `{}`, true, 200)
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil || res.OK {
		t.Fatalf("check through dead proxy must fail: %s", rec.Body.String())
	}
	if !strings.Contains(res.Detail, "connect error") {
		t.Fatalf("check detail = %q", res.Detail)
	}

	doReq(t, mux, "POST", "/proxies/999/check", `{}`, true, 404)
	doReq(t, mux, "POST", "/proxies/"+strconv.FormatInt(p.ID, 10)+"/check", `{"url":"::::"}`, true, 400)
	doReq(t, mux, "POST", path, `{"url":"ftp://checktarget.invalid/path"}`, true, 400)
}

func TestBulkProxyCheck(t *testing.T) {
	_, _, mux := newTestAdmin(t)
	doReq(t, mux, "POST", "/proxies/bulk-check", `{"ids":[1]}`, false, 401)
	doReq(t, mux, "POST", "/proxies/bulk-check", `{"ids":[]}`, true, 400)
	doReq(t, mux, "POST", "/proxies/bulk-check", `{"ids":[1],"url":"file:///tmp"}`, true, 400)

	const count = proxyCheckWorkers + 3
	var active atomic.Int32
	var release sync.Once
	ready := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		if n == proxyCheckWorkers {
			release.Do(func() { close(ready) })
		}
		if n > proxyCheckWorkers {
			t.Errorf("batch exceeded worker limit: %d", n)
		}
		select {
		case <-ready:
		case <-time.After(3 * time.Second):
			t.Error("batch did not start the checks concurrently")
		}
		if r.URL.String() != "http://probe.invalid/test" {
			t.Errorf("unexpected target %v", r.URL)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	var ids []int64
	for i := range count {
		row := doReq(t, mux, "POST", "/proxies", fmt.Sprintf(`{"name":"probe-%d","url":%q}`, i, proxy.URL), true, 200)
		var p store.Proxy
		if err := json.Unmarshal(row.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.ID)
	}
	body, _ := json.Marshal(map[string]any{"ids": append(ids, ids[0]), "url": "http://probe.invalid/test"})
	rec := doReq(t, mux, "POST", "/proxies/bulk-check", string(body), true, 200)
	if !rec.Flushed {
		t.Fatal("batch results were not flushed")
	}
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	if len(lines) != count {
		t.Fatalf("expected %d distinct results, got %d", count, len(lines))
	}
	seen := make(map[int64]bool)
	for _, line := range lines {
		var result proxyCheckResult
		if err := json.Unmarshal([]byte(line), &result); err != nil || result.OK || result.Status != 403 || seen[result.ID] {
			t.Fatalf("unexpected result %s", line)
		}
		seen[result.ID] = true
	}
	for _, id := range ids {
		if !seen[id] {
			t.Fatalf("missing result for proxy %d", id)
		}
	}
}

func aDecrypt(t *testing.T, enc []byte) (string, error) {
	t.Helper()
	c, err := crypto.NewCipher(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := c.Decrypt(enc)
	return string(raw), err
}
