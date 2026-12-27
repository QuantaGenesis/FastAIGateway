package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"fastgateway/internal/state"
	"fastgateway/internal/store"
)

func (a *Admin) handleFetchModels(w http.ResponseWriter, r *http.Request) {
	a.discoverModels(w, r, true)
}

func (a *Admin) handleRefreshModels(w http.ResponseWriter, r *http.Request) {
	a.discoverModels(w, r, false)
}

func (a *Admin) discoverModels(w http.ResponseWriter, r *http.Request, syncIDs bool) {
	pid, ok := pathID(r, "id")
	if !ok {
		http.Error(w, `{"error":"bad id"}`, http.StatusBadRequest)
		return
	}
	// A slow, older response must never overwrite a newer sync.
	if _, busy := a.modelFetches.LoadOrStore(pid, struct{}{}); busy {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "already fetching models for this provider"})
		return
	}
	defer a.modelFetches.Delete(pid)

	snap := a.Mgr.Load()
	p := snap.Providers[pid]
	if p == nil {
		errJSON(w, store.ErrNotFound)
		return
	}
	nowMS := time.Now().UnixMilli()
	var key *state.Key
	for _, k := range p.Keys {
		if k.Available(nowMS) {
			key = k
			break
		}
	}
	if key == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no active key for provider"})
		return
	}
	if p.EgressUnavailable() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "configured proxy pool has no usable members"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	catalog, err := fetchModelCatalog(ctx, p, key.Plaintext)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if latest := a.Mgr.Load(); latest != snap && !sameModelSource(latest, p, key) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Provider or key changed during fetch. Try again."})
		return
	}

	var result store.ModelSyncResult
	if syncIDs {
		result, err = a.St.SyncProviderModels(pid, catalog, r.URL.Query().Get("allow_empty") == "true")
	} else {
		result, err = a.St.RefreshProviderMetadata(pid, catalog)
	}
	if errors.Is(err, store.ErrEmptyCatalog) {
		writeJSON(w, http.StatusPreconditionFailed, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		errJSON(w, err)
		return
	}
	// A previous sync can commit before a routing rebuild fails. A retry must
	// still publish the catalog even if SQLite now has nothing left to change.
	changed := result.Created > 0 || result.Deleted > 0 || result.Updated > 0
	if changed || !catalogPublished(a.Mgr.Load(), pid, catalog, result, syncIDs) {
		if err := a.rebuild(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Models saved but routing failed to refresh. Fetch again to retry."})
			return
		}
	}
	writeJSON(w, http.StatusOK, struct {
		OK bool `json:"ok"`
		store.ModelSyncResult
	}{true, result})
}

func catalogPublished(snap *state.Snapshot, pid int64, catalog map[string]store.ModelMetadata, result store.ModelSyncResult, syncIDs bool) bool {
	count, matched := 0, 0
	for _, m := range snap.Models {
		if m.ProviderID != pid {
			continue
		}
		count++
		report, listed := catalog[m.Name]
		if listed {
			matched++
		}
		if (listed || syncIDs) && report != m.ModelMetadata {
			return false
		}
	}
	if !syncIDs {
		return matched == result.Matched
	}
	return count == result.Total+result.ManualKept && matched == result.Total
}

func sameModelSource(snap *state.Snapshot, p *state.Provider, key *state.Key) bool {
	current, k := snap.Providers[p.ID], snap.Keys[key.ID]
	return current != nil && current.BaseURL == p.BaseURL && current.Protocol == p.Protocol &&
		current.AuthHeader == p.AuthHeader && maps.Equal(current.ExtraHeaders, p.ExtraHeaders) &&
		k != nil && k.ProviderID == p.ID && k.Status == "active" && k.Plaintext == key.Plaintext
}

type modelPage struct {
	Data    []providerModel `json:"data"`
	HasMore bool            `json:"has_more"`
	LastID  string          `json:"last_id"`
	Error   any             `json:"error"`

	// Some compatible providers signal a partial list outside has_more.
	Total         int    `json:"total"`
	Next          string `json:"next"`
	NextCursor    string `json:"next_cursor"`
	NextPageToken string `json:"next_page_token"`
}

// Fetch every page with the same credentials before opening a write transaction.
// Only the cursor is taken from upstream, never a new destination URL.
func fetchModelCatalog(ctx context.Context, p *state.Provider, key string) (map[string]store.ModelMetadata, error) {
	param := "after"
	if p.Protocol == "anthropic" {
		param = "after_id"
	}
	catalog := make(map[string]store.ModelMetadata)
	seen := make(map[string]bool)
	cursor := ""
	total := 0
	remaining := int64(32 << 20)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.URL("/v1/models"), nil)
		if err != nil {
			return nil, errors.New("bad upstream URL")
		}
		if cursor != "" {
			q := req.URL.Query()
			q.Set(param, cursor)
			req.URL.RawQuery = q.Encode()
		}
		p.SetHeaders(req, key, nil)
		client, _ := p.PickClient(time.Now().UnixMilli())
		page, err := readModelPage(client, req, &remaining)
		if err != nil {
			return nil, err
		}
		if len(page.Data) == 0 && (page.HasMore || cursor != "") {
			return nil, errors.New("unexpected empty page in upstream model list")
		}
		for i := range page.Data {
			model := &page.Data[i]
			name := strings.TrimSpace(model.ID)
			if name == "" {
				return nil, errors.New("upstream model list contains an empty ID")
			}
			previous, duplicate := catalog[name]
			catalog[name] = model.metadata(previous, duplicate)
		}
		total = max(total, page.Total)
		if !page.HasMore {
			if len(catalog) < total || page.Next != "" || page.NextCursor != "" || page.NextPageToken != "" {
				return nil, errors.New("incomplete upstream model list")
			}
			return catalog, ctx.Err()
		}
		cursor = page.LastID
		if strings.TrimSpace(cursor) == "" || seen[cursor] {
			return nil, errors.New("missing or repeated cursor in upstream model list")
		}
		seen[cursor] = true
	}
}

func readModelPage(client *http.Client, req *http.Request, remaining *int64) (modelPage, error) {
	var page modelPage
	resp, err := client.Do(req)
	if err != nil {
		return page, fmt.Errorf("upstream /v1/models: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return page, fmt.Errorf("upstream /v1/models returned %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, *remaining+1))
	if err != nil {
		return page, fmt.Errorf("reading upstream model list: %w", err)
	}
	*remaining -= int64(len(body))
	if *remaining < 0 {
		return page, errors.New("upstream model list exceeds 32 MiB")
	}
	if !utf8.Valid(body) || json.Unmarshal(body, &page) != nil || page.Error != nil || page.Data == nil {
		return page, errors.New("invalid upstream model list")
	}
	return page, nil
}
