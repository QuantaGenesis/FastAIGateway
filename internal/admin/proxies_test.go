package admin

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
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
	// the "proxy" is a plain http server: Go's transport sends absolute-form
	// requests to it when configured as an http proxy, so it doubles as a
	// working proxy for the check
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		io.WriteString(w, "{}")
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
