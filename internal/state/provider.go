package state

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// ProviderState is shared by all models and keys on the same upstream URL.
type ProviderState struct {
	mu               sync.Mutex
	active, failures int
	openUntil        int64
	probing          bool
}

func (s *ProviderState) Acquire(limit int, now int64) (allowed, probe bool) {
	if s == nil {
		return true, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit > 0 && s.active >= limit || s.openUntil > now || s.probing {
		return false, false
	}
	probe = s.openUntil != 0
	s.probing = probe
	s.active++
	return true, probe
}

func (s *ProviderState) Unavailable(limit int, now int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.openUntil > now || s.probing {
		return "Provider cooldown"
	}
	if limit > 0 && s.active >= limit {
		return "Provider at capacity"
	}
	return ""
}

// observed is false for a cancelled client or a candidate without a usable key.
func (s *ProviderState) Release(probe, observed, failed bool, now int64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active--
	if probe {
		s.probing = false
	} else if s.openUntil != 0 {
		return
	}
	if !observed {
		return
	}
	if !failed {
		s.failures = 0
		s.openUntil = 0
		return
	}
	s.failures++
	if probe || s.failures >= 5 {
		s.openUntil = now + int64((10*time.Second)/time.Millisecond)
	}
}
func (p *Provider) URL(path string) string {
	base := strings.TrimRight(p.BaseURL, "/")
	if strings.HasSuffix(base, "/v1") {
		path = strings.TrimPrefix(path, "/v1")
	}
	return base + path
}

// SetHeaders is used by inference, key checks, and model discovery.
func (p *Provider) SetHeaders(req *http.Request, key string, client http.Header) {
	if p.Protocol == "anthropic" {
		req.Header.Set("Anthropic-Version", "2023-06-01")
		for _, h := range []string{"Anthropic-Version", "Anthropic-Beta"} {
			if v := client.Values(h); len(v) > 0 {
				req.Header[h] = v
			}
		}
	}
	if p.Protocol == "openai" && client != nil {
		for _, h := range []string{"Openai-Beta", "Idempotency-Key"} {
			if v := client.Values(h); len(v) > 0 {
				req.Header[h] = v
			}
		}
	}
	switch {
	case p.AuthHeader != "":
		name, prefix, ok := strings.Cut(p.AuthHeader, ":")
		if ok {
			req.Header.Set(strings.TrimSpace(name), strings.TrimSpace(prefix)+" "+key)
		} else {
			req.Header.Set(p.AuthHeader, key)
		}
	case p.Protocol == "anthropic":
		req.Header.Set("X-Api-Key", key)
	default:
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range p.ExtraHeaders {
		req.Header.Set(k, v)
	}
}
