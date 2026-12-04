package egress

import (
	"crypto/tls"
	"net/http"
	"net/url"
	"testing"
)

func TestParse(t *testing.T) {
	cases := []struct {
		name, in, want string
		fail           bool
	}{
		{name: "empty is no proxy", in: "", want: ""},
		{name: "whitespace is no proxy", in: "   ", want: ""},
		{name: "http with port", in: "http://proxy.internal:8080", want: "http://proxy.internal:8080"},
		{name: "http default port", in: "http://proxy.internal", want: "http://proxy.internal:80"},
		{name: "https default port", in: "https://proxy.corp", want: "https://proxy.corp:443"},
		{name: "https with port", in: "HTTPS://proxy.corp:8443", want: "https://proxy.corp:8443"},
		{name: "socks5 default port", in: "socks5://10.0.0.5", want: "socks5://10.0.0.5:1080"},
		{name: "socks5h with port", in: "socks5h://host.example:1080", want: "socks5h://host.example:1080"},
		{name: "socks5 with credentials", in: "socks5://user:pass@10.0.0.5:1080", want: "socks5://user:pass@10.0.0.5:1080"},
		{name: "socks4 default port", in: "socks4://45.74.31.41", want: "socks4://45.74.31.41:1080"},
		{name: "socks4 with port", in: "socks4://183.106.215.208:1080", want: "socks4://183.106.215.208:1080"},
		{name: "socks4a with port", in: "SOCKS4A://proxy.example:9050", want: "socks4a://proxy.example:9050"},
		{name: "http with credentials", in: "http://u:p@127.0.0.1:3128", want: "http://u:p@127.0.0.1:3128"},
		{name: "ipv6 host", in: "http://[::1]:8080", want: "http://[::1]:8080"},
		{name: "trailing slash ok", in: "http://proxy.internal:8080/", want: "http://proxy.internal:8080"},
		{name: "bad scheme", in: "ftp://proxy.internal", fail: true},
		{name: "no scheme", in: "proxy.internal:1080", fail: true},
		{name: "missing host", in: "http://", fail: true},
		{name: "port zero", in: "http://proxy.internal:0", fail: true},
		{name: "port too high", in: "http://proxy.internal:65536", fail: true},
		{name: "port not a number", in: "http://proxy.internal:http", fail: true},
		{name: "path rejected", in: "http://proxy.internal:8080/path", fail: true},
		{name: "query rejected", in: "http://proxy.internal:8080?x=1", fail: true},
		{name: "fragment rejected", in: "http://proxy.internal:8080#f", fail: true},
		{name: "garbage", in: "::://%%%", fail: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Parse(c.in)
			if c.fail {
				if err == nil {
					t.Fatalf("Parse(%q) = %v, want error", c.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%q): %v", c.in, err)
			}
			var want *url.URL
			if c.want != "" {
				w, err := url.Parse(c.want)
				if err != nil {
					t.Fatal(err)
				}
				want = w
			}
			if (got == nil) != (want == nil) {
				t.Fatalf("Parse(%q) = %v, want %v", c.in, got, want)
			}
			if got != nil && got.String() != want.String() {
				t.Fatalf("Parse(%q) = %q, want %q", c.in, got.String(), want.String())
			}
		})
	}
}

func TestClientRejectsUnsupportedScheme(t *testing.T) {
	u, err := Parse("socks4x://proxy.internal")
	if err == nil || u != nil {
		t.Fatal("socks4x must be rejected by Parse")
	}
	if _, err := Client(&url.URL{Scheme: "socks4x", Host: "x:1"}, false); err == nil {
		t.Fatal("Client must reject an unsupported scheme")
	}
}

func TestClientInsecureFlag(t *testing.T) {
	u, _ := Parse("socks5://127.0.0.1:1080")
	secure, err := Client(u, false)
	if err != nil {
		t.Fatal(err)
	}
	insecure, err := Client(u, true)
	if err != nil {
		t.Fatal(err)
	}
	st := secure.Transport.(*http.Transport)
	it := insecure.Transport.(*http.Transport)
	if st.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("secure client must verify certificates")
	}
	if !it.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("insecure client must skip verification")
	}
	if st.TLSClientConfig.MinVersion != tls.VersionTLS12 || it.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatal("TLS 1.2 minimum must be preserved either way")
	}
}
