package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"fastgateway/internal/egress"
)

const defaultProxyCheckTarget = "https://api.openai.com/v1/models"
const proxyCheckWorkers = 8

type proxyCheckResult struct {
	ID        int64  `json:"id,omitempty"`
	OK        bool   `json:"ok"`
	Status    int    `json:"status"`
	Detail    string `json:"detail"`
	LatencyMS int64  `json:"latency_ms"`
}

func proxyCheckTarget(raw string) (string, error) {
	target := strings.TrimSpace(raw)
	if target == "" {
		return defaultProxyCheckTarget, nil
	}
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", errors.New("target must be an HTTP or HTTPS URL with a host")
	}
	return target, nil
}

func (a *Admin) proxyCheckClient(id int64) (*http.Client, error) {
	if snap := a.Mgr.Load(); snap != nil {
		if px := snap.Proxies[id]; px != nil && px.Client != nil {
			return px.Client, nil
		}
	}
	encrypted, skipTLS, err := a.St.ProxyConnection(id)
	if err != nil {
		return nil, err
	}
	raw, err := a.Cipher.Decrypt(encrypted)
	if err != nil {
		return nil, errors.New("could not decrypt the stored proxy URL")
	}
	u, err := egress.Parse(string(raw))
	if err != nil || u == nil {
		return nil, errors.New("stored proxy URL is invalid")
	}
	return egress.Client(u, skipTLS)
}

func (a *Admin) checkProxy(ctx context.Context, id int64, target string) (proxyCheckResult, error) {
	result := proxyCheckResult{ID: id}
	client, err := a.proxyCheckClient(id)
	if err != nil {
		return result, err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return result, err
	}
	start := time.Now()
	resp, err := client.Do(req)
	result.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		result.Detail = "connect error: " + clip(err.Error(), 160)
		if errors.Is(err, egress.ErrConnectForbidden) {
			result.Status = http.StatusForbidden
			result.Detail = egress.ErrConnectForbidden.Error()
		}
		return result, nil
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	result.OK = resp.StatusCode != http.StatusForbidden
	result.Status = resp.StatusCode
	result.Detail = resp.Status
	return result, nil
}

func (a *Admin) handleCheckProxy(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad id"})
		return
	}
	var body struct {
		URL string `json:"url"`
	}
	// Older clients send an empty body to use the default target.
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil || (len(data) > 0 && json.Unmarshal(data, &body) != nil) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	target, err := proxyCheckTarget(body.URL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	result, err := a.checkProxy(r.Context(), id, target)
	if err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// Stream one result per completed check so a slow proxy cannot hold up other rows.
func (a *Admin) handleBulkCheckProxies(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs []int64 `json:"ids"`
		URL string  `json:"url"`
	}
	if !jsonBody(w, r, &body) {
		return
	}
	if len(body.IDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "select at least one proxy"})
		return
	}
	target, err := proxyCheckTarget(body.URL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	jobs := make(chan int64, len(body.IDs))
	seen := make(map[int64]bool, len(body.IDs))
	for _, id := range body.IDs {
		if !seen[id] {
			seen[id] = true
			jobs <- id
		}
	}
	close(jobs)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	out := make(chan proxyCheckResult)
	var workers sync.WaitGroup
	for range min(proxyCheckWorkers, len(seen)) {
		workers.Go(func() {
			for id := range jobs {
				if ctx.Err() != nil {
					return
				}
				result, err := a.checkProxy(ctx, id, target)
				if err != nil {
					result.Detail = err.Error()
				}
				select {
				case out <- result:
				case <-ctx.Done():
					return
				}
			}
		})
	}
	go func() { workers.Wait(); close(out) }()

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	enc := json.NewEncoder(w)
	controller := http.NewResponseController(w)
	for result := range out {
		if enc.Encode(result) != nil || controller.Flush() != nil {
			return
		}
	}
}
