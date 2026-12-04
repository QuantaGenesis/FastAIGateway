// Package egress validates and builds outbound (upstream) proxy clients.
// Proxy URLs are accepted in full URL form, e.g.
//
//	http://user:pass@proxy.internal:8080
//	https://proxy.corp:8443
//	socks5://user:pass@10.0.0.5:1080
//	socks5h://host:1080       (DNS resolved through the proxy)
//
// Validation is strict, following the rules popularized by new-api: the
// scheme must be http, https, socks5, or socks5h; a host is required; the
// port (when present) must be in 1..65535; and paths, queries, and fragments
// are rejected because no proxy protocol can use them.
package egress

import (
	"crypto/tls"
	"fmt"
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
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("proxy URL must use http, https, socks5, or socks5h")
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
		default: // socks5, socks5h
			u.Host = net.JoinHostPort(u.Hostname(), "1080")
		}
	}
	return u, nil
}

// forwardDialer bounds the connect time to the proxy so a dead proxy fails
// fast enough for the failover loop to be useful; a bare http.Transport has
// no dial timeout of its own.
var forwardDialer = &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}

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
