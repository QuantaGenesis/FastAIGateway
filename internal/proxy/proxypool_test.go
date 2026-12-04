// Egress-proxy integration tests: the full path gateway -> proxy ->
// upstream against a local HTTP forward proxy and a minimal SOCKS5 server
// (RFC 1928 + RFC 1929), plus rotation and failure semantics.
package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fastgateway/internal/egress"
	"fastgateway/internal/store"
)

// ---- harness additions ----

func (h *harness) addProxy(name, rawURL string) *store.Proxy {
	u, err := egress.Parse(rawURL)
	if err != nil {
		h.t.Fatalf("test proxy url %q: %v", rawURL, err)
	}
	p := &store.Proxy{Name: name, Scheme: u.Scheme, Host: u.Host,
		URLEncrypted: []byte(rawURL), Enabled: true} // harness decrypt is identity
	if err := h.st.CreateProxy(p); err != nil {
		h.t.Fatal(err)
	}
	return p
}

func (h *harness) setProviderProxies(p *store.Provider, ids ...int64) {
	rows, err := h.st.ListProviders()
	if err != nil {
		h.t.Fatal(err)
	}
	for i := range rows {
		if rows[i].ID == p.ID {
			rows[i].ProxyIDs = ids
			if err := h.st.UpdateProvider(&rows[i]); err != nil {
				h.t.Fatal(err)
			}
			if err := h.rebuild(); err != nil {
				h.t.Fatal(err)
			}
			return
		}
	}
	h.t.Fatalf("provider %d not found", p.ID)
}

// updateProxy flips the per-proxy TLS-verification skip without resending
// the URL (the keep-secret edit path).
func (h *harness) updateProxy(p *store.Proxy, skipTLS bool) {
	upd := store.Proxy{ID: p.ID, Name: p.Name, SkipTLSVerify: skipTLS, Enabled: true}
	if err := h.st.UpdateProxy(&upd); err != nil {
		h.t.Fatal(err)
	}
	if err := h.rebuild(); err != nil {
		h.t.Fatal(err)
	}
}

// plainClient forwards without honoring proxy environment variables.
var plainClient = &http.Client{Transport: &http.Transport{}}

// httpForwardProxy answers as an HTTP forward proxy: it receives absolute-form
// requests, forwards them, and counts hits.
func httpForwardProxy(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		out, err := http.NewRequest(r.Method, r.URL.String(), r.Body)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		out.Header = r.Header.Clone()
		resp, err := plainClient.Do(out)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer resp.Body.Close()
		for k, vv := range resp.Header {
			for _, v := range vv {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// ---- minimal SOCKS5 server (RFC 1928, RFC 1929) ----

type socks5Server struct {
	ln       net.Listener
	user     string // empty = no auth required
	pass     string
	conns    atomic.Int64
	authSeen atomic.Value // string "user:pass"
}

func startSOCKS5(t *testing.T, user, pass string) *socks5Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &socks5Server{ln: ln, user: user, pass: pass}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return s
}

func (s *socks5Server) addr() string { return s.ln.Addr().String() }

func readN(c net.Conn, n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := io.ReadFull(c, b)
	return b, err
}

func (s *socks5Server) serve(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	// greeting: VER NMETHODS METHODS...
	hdr, err := readN(c, 2)
	if err != nil || hdr[0] != 5 {
		return
	}
	methods, err := readN(c, int(hdr[1]))
	if err != nil {
		return
	}
	offers := func(m byte) bool {
		for _, x := range methods {
			if x == m {
				return true
			}
		}
		return false
	}
	if s.user == "" {
		if !offers(0x00) {
			c.Write([]byte{5, 0xFF})
			return
		}
		c.Write([]byte{5, 0x00})
	} else {
		if !offers(0x02) {
			c.Write([]byte{5, 0xFF})
			return
		}
		c.Write([]byte{5, 0x02})
		// RFC 1929: VER ULEN UNAME PLEN PASSWD
		vh, err := readN(c, 2)
		if err != nil || vh[0] != 1 {
			c.Write([]byte{1, 0x01})
			return
		}
		uname, err := readN(c, int(vh[1]))
		if err != nil {
			return
		}
		pl, err := readN(c, 1)
		if err != nil {
			return
		}
		pword, err := readN(c, int(pl[0]))
		if err != nil {
			return
		}
		s.authSeen.Store(string(uname) + ":" + string(pword))
		if string(uname) != s.user || string(pword) != s.pass {
			c.Write([]byte{1, 0x01}) // any nonzero status fails auth
			return
		}
		c.Write([]byte{1, 0x00})
	}
	// request: VER CMD RSV ATYP ...
	h, err := readN(c, 4)
	if err != nil || h[0] != 5 || h[1] != 1 {
		c.Write([]byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	var host string
	switch h[3] {
	case 1: // IPv4
		b, err := readN(c, 4)
		if err != nil {
			return
		}
		host = net.IP(b).String()
	case 3: // FQDN
		l, err := readN(c, 1)
		if err != nil {
			return
		}
		b, err := readN(c, int(l[0]))
		if err != nil {
			return
		}
		host = string(b)
	case 4: // IPv6
		b, err := readN(c, 16)
		if err != nil {
			return
		}
		host = net.IP(b).String()
	default:
		c.Write([]byte{5, 8, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	pb, err := readN(c, 2)
	if err != nil {
		return
	}
	up, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(pb[0])<<8|int(pb[1]))))
	if err != nil {
		c.Write([]byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0}) // general failure
		return
	}
	defer up.Close()
	s.conns.Add(1)
	c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	c.SetDeadline(time.Time{})
	go io.Copy(up, c)
	io.Copy(c, up)
}

// ---- minimal SOCKS4/4a server ----

type socks4Server struct {
	ln     net.Listener
	user   string // when non-empty, userid must match
	conns  atomic.Int64
	sawUID atomic.Value // string
	sawDst atomic.Value // string: target host as received (IP or hostname)
}

func startSOCKS4(t *testing.T, requireUser string) *socks4Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &socks4Server{ln: ln, user: requireUser}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return s
}

func (s *socks4Server) addr() string { return s.ln.Addr().String() }

// readUntilNull reads a NUL-terminated field one byte at a time.
func readUntilNull(c net.Conn) (string, error) {
	var b []byte
	one := make([]byte, 1)
	for {
		if _, err := io.ReadFull(c, one); err != nil {
			return "", err
		}
		if one[0] == 0 {
			return string(b), nil
		}
		b = append(b, one[0])
	}
}

func (s *socks4Server) serve(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	// request: VN CD DSTPORT DSTIP USERID\0 [4a: HOSTNAME\0]
	hdr, err := readN(c, 4)
	if err != nil || hdr[0] != 4 || hdr[1] != 1 {
		c.Write([]byte{0, 91, 0, 0, 0, 0, 0, 0})
		return
	}
	ip, err := readN(c, 4)
	if err != nil {
		return
	}
	uid, err := readUntilNull(c)
	if err != nil {
		return
	}
	s.sawUID.Store(uid)
	host := net.IP(ip).String()
	if ip[0] == 0 && ip[1] == 0 && ip[2] == 0 && ip[3] != 0 { // SOCKS4a marker
		if host, err = readUntilNull(c); err != nil {
			return
		}
	}
	s.sawDst.Store(host)
	if s.user != "" && uid != s.user {
		c.Write([]byte{0, 93, 0, 0, 0, 0, 0, 0}) // userid mismatch
		return
	}
	port := int(hdr[2])<<8 | int(hdr[3])
	up, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		c.Write([]byte{0, 91, 0, 0, 0, 0, 0, 0})
		return
	}
	defer up.Close()
	s.conns.Add(1)
	if _, err := c.Write([]byte{0, 90, 0, 0, 0, 0, 0, 0}); err != nil { // granted
		return
	}
	c.SetDeadline(time.Time{})
	go io.Copy(up, c)
	io.Copy(c, up)
}

// ---- tests ----

func TestUpstreamThroughSOCKS4(t *testing.T) {
	h := newHarness(t)
	up, _ := stubOpenAI(t, nil)
	s4 := startSOCKS4(t, "")
	p := h.addProvider("socks4ed", up.URL, "openai", "k1")
	m := h.addModel("um", p.ID)
	h.addCombo("c", "svc", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	proxy := h.addProxy("s4", "socks4://"+s4.addr())
	h.setProviderProxies(p, proxy.ID)
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 through socks4, got %d: %s", resp.StatusCode, body)
	}
	if s4.conns.Load() == 0 {
		t.Fatal("the socks4 server never saw a connection")
	}
	// the provider base URL is a literal IPv4: no client-side DNS needed
	if got, _ := s4.sawDst.Load().(string); got == "" || net.ParseIP(got) == nil {
		t.Fatalf("socks4 must forward a resolved IPv4 target, got %q", got)
	}
}

func TestUpstreamThroughSOCKS4aHostname(t *testing.T) {
	h := newHarness(t)
	up, _ := stubOpenAI(t, nil)
	s4 := startSOCKS4(t, "proxyuser")
	// a hostname target: socks4a must carry it to the proxy (marker form),
	// and the userid must come from the URL credentials
	p := h.addProvider("socks4aed", strings.Replace(up.URL, "127.0.0.1", "localhost", 1), "openai", "k1")
	m := h.addModel("um", p.ID)
	h.addCombo("c", "svc", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	proxy := h.addProxy("s4a", "socks4a://proxyuser@"+s4.addr())
	h.setProviderProxies(p, proxy.ID)
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 through socks4a, got %d: %s", resp.StatusCode, body)
	}
	if got, _ := s4.sawDst.Load().(string); got != "localhost" {
		t.Fatalf("socks4a must send the hostname through the proxy, got %q", got)
	}
	if got, _ := s4.sawUID.Load().(string); got != "proxyuser" {
		t.Fatalf("socks4 userid = %q, want proxyuser", got)
	}
}

func TestUpstreamThroughHTTPProxy(t *testing.T) {
	h := newHarness(t)
	up, _ := stubOpenAI(t, nil)
	px, hits := httpForwardProxy(t)
	p := h.addProvider("proxied", up.URL, "openai", "k1")
	m := h.addModel("um", p.ID)
	h.addCombo("c", "svc", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	proxy := h.addProxy("httpx", "http://"+px.Listener.Addr().String())
	h.setProviderProxies(p, proxy.ID)
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 through the proxy, got %d: %s", resp.StatusCode, body)
	}
	if hits.Load() != 1 {
		t.Fatalf("proxy saw %d requests, want 1", hits.Load())
	}
	if !strings.Contains(body, "hello from um") {
		t.Fatalf("unexpected body: %s", body)
	}
}

func TestUpstreamThroughSOCKS5(t *testing.T) {
	h := newHarness(t)
	up, _ := stubOpenAI(t, nil)
	s5 := startSOCKS5(t, "", "")
	p := h.addProvider("socksed", up.URL, "openai", "k1")
	m := h.addModel("um", p.ID)
	h.addCombo("c", "svc", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	proxy := h.addProxy("socks", "socks5://"+s5.addr())
	h.setProviderProxies(p, proxy.ID)
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 through socks5, got %d: %s", resp.StatusCode, body)
	}
	if s5.conns.Load() == 0 {
		t.Fatal("the socks5 server never saw a connection")
	}
	if !strings.Contains(body, "hello from um") {
		t.Fatalf("unexpected body: %s", body)
	}
}

func TestUpstreamThroughSOCKS5WithCredentials(t *testing.T) {
	h := newHarness(t)
	up, _ := stubOpenAI(t, nil)
	s5 := startSOCKS5(t, "alice", "s3cret")
	p := h.addProvider("socksed", up.URL, "openai", "k1")
	m := h.addModel("um", p.ID)
	h.addCombo("c", "svc", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	proxy := h.addProxy("socks", "socks5://alice:s3cret@"+s5.addr())
	h.setProviderProxies(p, proxy.ID)
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 through authenticated socks5, got %d: %s", resp.StatusCode, body)
	}
	if got, _ := s5.authSeen.Load().(string); got != "alice:s3cret" {
		t.Fatalf("socks5 handshake saw credentials %q, want alice:s3cret", got)
	}
}

func TestSOCKS5BadCredentialsFailAndCool(t *testing.T) {
	h := newHarness(t)
	up, _ := stubOpenAI(t, nil)
	s5 := startSOCKS5(t, "alice", "s3cret")
	p := h.addProvider("socksed", up.URL, "openai", "k1")
	m := h.addModel("um", p.ID)
	h.addCombo("c", "svc", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	proxy := h.addProxy("socks", "socks5://alice:wrong@"+s5.addr())
	h.setProviderProxies(p, proxy.ID)
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 502 {
		t.Fatalf("bad socks credentials must surface as 502, got %d: %s", resp.StatusCode, body)
	}
	snap := h.mgr.Load()
	if st := h.mgr.ProxyState(proxy.ID); st.CooldownRemainMS == 0 || st.Errors == 0 {
		t.Fatalf("auth-failed proxy must be cooled, got %+v", st)
	}
	if snap.Proxies[proxy.ID] == nil {
		t.Fatal("proxy missing from snapshot")
	}
}

func TestProxyPoolRotation(t *testing.T) {
	h := newHarness(t)
	up, _ := stubOpenAI(t, nil)
	pA, hitsA := httpForwardProxy(t)
	pB, hitsB := httpForwardProxy(t)
	p := h.addProvider("proxied", up.URL, "openai", "k1")
	m := h.addModel("um", p.ID)
	h.addCombo("c", "svc", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	a := h.addProxy("a", "http://"+pA.Listener.Addr().String())
	b := h.addProxy("b", "http://"+pB.Listener.Addr().String())
	h.setProviderProxies(p, a.ID, b.ID)
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	for range 4 {
		resp, body := h.post(gs, "/v1/chat/completions", key,
			`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`)
		if resp.StatusCode != 200 {
			t.Fatalf("expected 200, got %d: %s", resp.StatusCode, body)
		}
	}
	if hitsA.Load() != 2 || hitsB.Load() != 2 {
		t.Fatalf("round-robin distribution: A=%d B=%d, want 2/2", hitsA.Load(), hitsB.Load())
	}
}

func TestDeadProxyFailsOverToNextStep(t *testing.T) {
	h := newHarness(t)
	up, _ := stubOpenAI(t, nil)
	pDead := h.addProvider("viaproxy", up.URL, "openai", "k1")
	pDirect := h.addProvider("direct", up.URL, "openai", "k2")
	mDead := h.addModel("uDead", pDead.ID)
	mDirect := h.addModel("uDirect", pDirect.ID)
	// port 1 on loopback: connection refused immediately
	dead := h.addProxy("dead", "http://127.0.0.1:1")
	h.setProviderProxies(pDead, dead.ID)
	h.addCombo("c", "svc", "failover",
		store.ComboStep{ProviderID: pDead.ID, ModelID: mDead.ID},
		store.ComboStep{ProviderID: pDirect.ID, ModelID: mDirect.ID})
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("expected failover to the direct step, got %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "uDirect") {
		t.Fatalf("expected the direct provider to answer, got %s", body)
	}
	if st := h.mgr.ProxyState(dead.ID); st.CooldownRemainMS == 0 {
		t.Fatal("the dead proxy must be cooled after a connect failure")
	}
}

func TestDeadProxySkippedAfterCooldownAcrossRequests(t *testing.T) {
	h := newHarness(t)
	up, _ := stubOpenAI(t, nil)
	pA, hitsA := httpForwardProxy(t)
	pB, hitsB := httpForwardProxy(t)
	p := h.addProvider("proxied", up.URL, "openai", "k1")
	m := h.addModel("um", p.ID)
	h.addCombo("c", "svc", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	dead := h.addProxy("dead", "http://127.0.0.1:1")
	a := h.addProxy("a", "http://"+pA.Listener.Addr().String())
	b := h.addProxy("b", "http://"+pB.Listener.Addr().String())
	// pool order: dead first — request 1 hits it and fails, then the rotation
	// walks on; after the full cycle the cooled member is skipped entirely
	h.setProviderProxies(p, dead.ID, a.ID, b.ID)
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	req := func() int {
		resp, _ := h.post(gs, "/v1/chat/completions", key,
			`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`)
		return resp.StatusCode
	}
	if got := req(); got != 502 {
		t.Fatalf("first request through the dead proxy: got %d, want 502", got)
	}
	for range 4 { // requests 2..5: cursor 1,2,3(→dead, cooled, skipped→a),...
		if got := req(); got != 200 {
			t.Fatalf("post-failure request: got %d, want 200", got)
		}
	}
	if hitsA.Load() != 3 || hitsB.Load() != 1 {
		t.Fatalf("cooled member must be skipped: A=%d B=%d, want 3/1", hitsA.Load(), hitsB.Load())
	}
	if st := h.mgr.ProxyState(dead.ID); st.CooldownRemainMS == 0 {
		t.Fatal("the dead proxy must still be cooled")
	}
}

// TestSelfSignedTLSThroughProxy reproduces a TLS-intercepting proxy (the
// curl -k case): the certificate seen through the socks tunnel is not
// issued for the target by a known authority, so strict verification fails
// with the same class of x509 error. The per-proxy skip flag is the curl -k
// equivalent and must make the tunnel usable without touching the URL.
func TestSelfSignedTLSThroughProxy(t *testing.T) {
	h := newHarness(t)
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"x","object":"chat.completion","model":%q,`+
			`"choices":[{"index":0,"message":{"role":"assistant","content":"tls ok"},"finish_reason":"stop"}],`+
			`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, body.Model)
	}))
	t.Cleanup(up.Close)
	s5 := startSOCKS5(t, "", "")
	p := h.addProvider("tlsprov", up.URL, "openai", "k1")
	m := h.addModel("um", p.ID)
	h.addCombo("c", "svc", "failover", store.ComboStep{ProviderID: p.ID, ModelID: m.ID})
	proxy := h.addProxy("mitm", "socks5://"+s5.addr())
	h.setProviderProxies(p, proxy.ID)
	key := h.addEndpoint("e", 0, 0, 0)
	gs := h.serve()

	// strict verification: the self-signed certificate fails the handshake
	resp, body := h.post(gs, "/v1/chat/completions", key,
		`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 502 || !strings.Contains(body, "tls: failed to verify certificate") {
		t.Fatalf("expected a TLS verification failure, got %d: %s", resp.StatusCode, body)
	}

	// flip the per-proxy skip flag; same tunnel, certificate accepted
	h.updateProxy(proxy, true)
	resp, body = h.post(gs, "/v1/chat/completions", key,
		`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 || !strings.Contains(body, "tls ok") {
		t.Fatalf("skip_tls_verify must accept the tunnel certificate, got %d: %s", resp.StatusCode, body)
	}

	// and back to strict: the rebuilt client verifies again
	h.updateProxy(proxy, false)
	resp, body = h.post(gs, "/v1/chat/completions", key,
		`{"model":"svc","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode == 200 || !strings.Contains(body, "tls: failed to verify certificate") {
		t.Fatalf("re-enabling verification must fail the certificate again, got %d: %s", resp.StatusCode, body)
	}
}

// The admin connectivity check must exercise the same tunnel the hot path
// uses. Tested here (proxy package) to reuse the SOCKS5 server.
func TestEgressCheckThroughProxyClient(t *testing.T) {
	// covered indirectly by admin tests; kept here as a smoke hook for the
	// shared client: the pool client of a provider is the proxy client.
	h := newHarness(t)
	up, _ := stubOpenAI(t, nil)
	px, hits := httpForwardProxy(t)
	p := h.addProvider("proxied", up.URL, "openai", "k1")
	proxy := h.addProxy("httpx", "http://"+px.Listener.Addr().String())
	h.setProviderProxies(p, proxy.ID)
	snap := h.mgr.Load()
	sp := snap.Providers[p.ID]
	if sp == nil {
		t.Fatal("provider missing from snapshot")
	}
	client, px2 := sp.PickClient(0)
	if px2 == nil || px2.ID != proxy.ID {
		t.Fatal("pool pick must return the configured proxy")
	}
	resp, err := client.Get(up.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if hits.Load() == 0 {
		t.Fatal("client must route through the proxy")
	}
	// and the JSON view of a proxy never contains the URL
	var probe map[string]any
	b, _ := json.Marshal(proxy)
	json.Unmarshal(b, &probe)
	for _, banned := range []string{"url", "URLEncrypted"} {
		if _, ok := probe[banned]; ok {
			t.Fatalf("proxy JSON exposes %q", banned)
		}
	}
}
