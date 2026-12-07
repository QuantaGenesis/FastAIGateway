// Package egress validates and builds outbound (upstream) proxy clients.
// Proxy URLs are accepted in full URL form, e.g.
//
//	http://user:pass@proxy.internal:8080
//	https://proxy.corp:8443
//	socks5://user:pass@10.0.0.5:1080
//	socks5h://host:1080       (DNS resolved through the proxy)
//	socks4://host:1080        (classic SOCKS4; DNS resolved locally)
//	socks4a://host:1080       (SOCKS4a; hostname sent through the proxy)
//
// Validation is strict, following the rules popularized by new-api: the
// scheme must be http, https, socks5, socks5h, socks4, or socks4a; a host is
// required; the port (when present) must be in 1..65535; and paths, queries,
// and fragments are rejected because no proxy protocol can use them.
package egress

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

// Parse validates a proxy URL and returns it normalized: lowercase scheme,
// default port applied (http 80, https 443, socks5/socks5h 1080), and any
// userinfo preserved. Empty input returns (nil, nil): "no proxy".
func Parse(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL")
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h", "socks4", "socks4a":
	default:
		return nil, fmt.Errorf("proxy URL must use http, https, socks5, socks5h, socks4, or socks4a")
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("proxy URL must include a host")
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("proxy URL port must be between 1 and 65535")
		}
	}
	// A path/query/fragment can never affect proxy dialing; accepting it
	// would only store garbage that later fails at connect time.
	if esc := u.EscapedPath(); esc != "" && esc != "/" {
		return nil, fmt.Errorf("proxy URL must not include a path")
	}
	if u.RawQuery != "" || u.ForceQuery {
		return nil, fmt.Errorf("proxy URL must not include a query")
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return nil, fmt.Errorf("proxy URL must not include a fragment")
	}
	u.Path, u.RawPath, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", "", "", false, "", ""
	if u.Port() == "" {
		switch u.Scheme {
		case "http":
			u.Host = net.JoinHostPort(u.Hostname(), "80")
		case "https":
			u.Host = net.JoinHostPort(u.Hostname(), "443")
		default: // socks4, socks4a, socks5, socks5h
			u.Host = net.JoinHostPort(u.Hostname(), "1080")
		}
	}
	return u, nil
}

// forwardDialer bounds the connect time to the proxy so a dead proxy fails
// fast enough for the failover loop to be useful; a bare http.Transport has
// no dial timeout of its own.
var forwardDialer = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}

// ---- SOCKS4 / SOCKS4a (golang.org/x/net implements only SOCKS5) ----

// socks4Dialer speaks the original SOCKS protocol (version 4) plus the
// SOCKS4a hostname extension. SOCKS4 has no password field: URL credentials
// use only the username as the handshake userid.
//
//	remote=false (socks4):  the target hostname is resolved LOCALLY and the
//	                        IPv4 address is sent to the proxy — the DNS
//	                        lookup leaves through the host, not the proxy.
//	remote=true  (socks4a): the hostname is sent to the proxy after the
//	                        userid (marker address 0.0.0.1), so the proxy
//	                        resolves it.
type socks4Dialer struct {
	proxyAddr string
	user      string
	remote    bool
	forward   *net.Dialer
}

const socks4HandshakeTimeout = 10 * time.Second

var socks4Replies = map[byte]string{
	91: "request rejected or failed",
	92: "request rejected: identd unreachable",
	93: "request rejected: userid mismatch",
}

func (d *socks4Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("socks4: invalid target %q", address)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("socks4: invalid target port %q", portText)
	}
	conn, err := d.forward.DialContext(ctx, network, d.proxyAddr)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(socks4HandshakeTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	conn.SetDeadline(deadline)
	if err := d.handshake(ctx, conn, host, port); err != nil {
		conn.Close()
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

func (d *socks4Dialer) handshake(ctx context.Context, conn net.Conn, host string, port int) error {
	req := make([]byte, 0, 10+len(d.user)+len(host))
	req = append(req, 4, 1, byte(port>>8), byte(port)) // VN=4, CD=CONNECT
	if ip := net.ParseIP(host); ip != nil {
		ip4 := ip.To4()
		if ip4 == nil {
			return fmt.Errorf("socks4: IPv6 targets are not supported")
		}
		req = append(req, ip4...)
		req = append(req, d.user...)
		req = append(req, 0)
	} else if d.remote {
		// SOCKS4a: the 0.0.0.1 marker address tells the proxy a
		// null-terminated hostname follows the userid
		req = append(req, 0, 0, 0, 1)
		req = append(req, d.user...)
		req = append(req, 0)
		req = append(req, host...)
		req = append(req, 0)
	} else {
		// classic SOCKS4 carries an IPv4 address only: resolve locally
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return fmt.Errorf("socks4: resolve %s: %w", host, err)
		}
		for _, ip := range ips {
			if ip4 := ip.IP.To4(); ip4 != nil {
				req = append(req, ip4...)
				req = append(req, d.user...)
				req = append(req, 0)
				break
			}
		}
		if len(req) == 4 {
			return fmt.Errorf("socks4: no IPv4 address for %s", host)
		}
	}
	if _, err := conn.Write(req); err != nil {
		return err
	}
	var resp [8]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return err
	}
	if resp[1] != 90 {
		if msg, ok := socks4Replies[resp[1]]; ok {
			return fmt.Errorf("socks4: %s", msg)
		}
		return fmt.Errorf("socks4: request rejected (code %d)", resp[1])
	}
	return nil
}

// ErrConnectForbidden preserves the HTTP status when a proxy refuses the tunnel.
var ErrConnectForbidden = errors.New("proxy CONNECT returned 403 Forbidden")

// Client builds an http.Client whose egress goes through the proxy u, with
// the same transport tuning as the direct-path client in internal/state.
//
// insecure skips certificate verification for every TLS handshake this
// transport performs — both to an https proxy and, through the tunnel, to
// the target. That is what a TLS-intercepting (MITM) proxy needs: it
// re-presents the target's hostname with its own certificate, which can
// never validate against public roots. The caller must treat the flag as
// a deliberate trust decision: with it, anything able to intercept the
// tunnel can impersonate the upstream and read the provider API key.
func Client(u *url.URL, insecure bool) (*http.Client, error) {
	tlsConf := &tls.Config{MinVersion: tls.VersionTLS12}
	if insecure {
		tlsConf.InsecureSkipVerify = true // opt-in per proxy, see doc above
	}
	t := &http.Transport{
		MaxIdleConns:        200,
		MaxIdleConnsPerHost: 100,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
		TLSClientConfig:     tlsConf,
		DialContext:         forwardDialer.DialContext,
	}
	switch u.Scheme {
	case "http", "https":
		t.Proxy = http.ProxyURL(u)
		t.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, res *http.Response) error {
			if res.StatusCode == http.StatusForbidden {
				return ErrConnectForbidden
			}
			return nil
		}
	case "socks5", "socks5h":
		// SOCKS tunnels at the dial layer, not the HTTP layer: with
		// Transport.Proxy set the transport would speak HTTP CONNECT
		// to the SOCKS server, so it must stay nil here.
		dialer, err := proxy.FromURL(u, forwardDialer)
		if err != nil {
			return nil, err
		}
		ctxDialer, ok := dialer.(proxy.ContextDialer)
		if !ok {
			return nil, fmt.Errorf("socks dialer does not support context cancellation")
		}
		t.DialContext = ctxDialer.DialContext
	case "socks4", "socks4a":
		t.Proxy = nil // same dial-layer tunneling as socks5
		user := ""
		if u.User != nil {
			user = u.User.Username() // SOCKS4 has no password field
		}
		t.DialContext = (&socks4Dialer{proxyAddr: u.Host, user: user,
			remote: u.Scheme == "socks4a", forward: forwardDialer}).DialContext
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
	return &http.Client{
		Transport: t,
		// upstreams never redirect; keep the direct-path behavior of
		// handing redirects back as responses
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}
