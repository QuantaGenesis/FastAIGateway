package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"fastgateway/internal/store"
)

func newModelFetchAdmin(t *testing.T, protocol string, handler http.HandlerFunc) (*Admin, *http.ServeMux, store.Provider) {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	a, st, mux := newTestAdmin(t)
	p := store.Provider{Name: "provider", Protocol: protocol, BaseURL: upstream.URL + "/v1", Enabled: true}
	if err := st.CreateProvider(&p); err != nil {
		t.Fatal(err)
	}
	enc, err := a.Cipher.Encrypt([]byte("test-key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProviderKeys(p.ID, []store.KeyEntry{{Enc: enc, Weight: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := a.rebuild(); err != nil {
		t.Fatal(err)
	}
	return a, mux, p
}

func TestFetchModelsReconcilesProvider(t *testing.T) {
	a, mux, p := newModelFetchAdmin(t, "openai", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("wrong discovery request to %s", r.URL)
		}
		switch r.URL.Query().Get("after") {
		case "":
			fmt.Fprint(w, `{"data":[{"id":"new"},{"id":"paused"}],"has_more":true,"last_id":"paused"}`)
		case "paused":
			fmt.Fprint(w, `{"data":[{"id":"keep"},{"id":"new"}],"has_more":false}`)
		default:
			t.Errorf("unexpected cursor %s", r.URL)
		}
	})
	other := store.Provider{Name: "other", Protocol: "openai", BaseURL: "https://other.invalid", Enabled: true}
	if err := a.St.CreateProvider(&other); err != nil {
		t.Fatal(err)
	}
	free, write := 0.0, 5.0
	keep := store.Model{ProviderID: p.ID, Name: "keep", Enabled: true, InputPrice: 2, OutputPrice: 4,
		CacheReadPrice: &free, CacheWritePrice: &write, ContextWindow: 8192}
	paused := store.Model{ProviderID: p.ID, Name: "paused", Source: "fetched", Enabled: false}
	manual := store.Model{ProviderID: p.ID, Name: "promo", Enabled: true, InputPrice: 0.1}
	old := store.Model{ProviderID: p.ID, Name: "old", Source: "fetched", Enabled: true}
	unrelated := store.Model{ProviderID: other.ID, Name: old.Name, Enabled: true}
	for _, m := range []*store.Model{&keep, &paused, &unrelated, &manual, &old} {
		if err := a.St.CreateModel(m); err != nil {
			t.Fatal(err)
		}
	}
	mixed := store.Combo{Name: "mixed", Serves: "public", Strategy: "failover", Enabled: true,
		Steps: []store.ComboStep{{ProviderID: p.ID, ModelID: old.ID}, {ProviderID: p.ID, ModelID: keep.ID, Weight: 3}}}
	single := store.Combo{Name: "single", Serves: "retired", Strategy: "failover", Enabled: true,
		Steps: []store.ComboStep{{ProviderID: p.ID, ModelID: old.ID}}}
	promo := store.Combo{Name: "promo", Serves: "special", Strategy: "failover", Enabled: true,
		Steps: []store.ComboStep{{ProviderID: p.ID, ModelID: manual.ID}}}
	for _, c := range []*store.Combo{&mixed, &single, &promo} {
		if err := a.St.CreateCombo(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.rebuild(); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/providers/%d/models/fetch", p.ID)
	doReq(t, mux, "POST", path, "", false, 401)
	var newID int64
	for i, want := range []store.ModelSyncResult{
		{Total: 3, Matched: 2, Created: 1, Deleted: 1, ManualKept: 1, RemovedSteps: 2}, {Total: 3, Matched: 3, ManualKept: 1},
	} {
		before := a.Mgr.Load()
		res := doReq(t, mux, "POST", path, "", true, 200)
		var got struct {
			OK bool `json:"ok"`
			store.ModelSyncResult
		}
		if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil || !got.OK || got.ModelSyncResult != want {
			t.Fatalf("sync %d: %s, want %+v", i, res.Body, want)
		}
		ms, err := a.St.ListProviderModels(p.ID)
		if err != nil || len(ms) != 4 || !reflect.DeepEqual(ms[0], keep) || !reflect.DeepEqual(ms[2], paused) || !reflect.DeepEqual(ms[3], manual) {
			t.Fatalf("retained models changed: %+v, %v", ms, err)
		}
		m := ms[1]
		if m.Name != "new" || !m.Enabled || m.Source != "fetched" || m.ID <= old.ID || i > 0 && m.ID != newID {
			t.Fatalf("new model: %+v", m)
		}
		newID = m.ID
		snap := a.Mgr.Load()
		if i > 0 && snap != before {
			t.Fatal("unchanged catalog caused a routing rebuild")
		}
		if len(snap.Models) != 5 || snap.Models[unrelated.ID] == nil || snap.Models[newID] == nil ||
			snap.Models[manual.ID] == nil || snap.Models[old.ID] != nil || snap.Combos[single.ID] != nil {
			t.Fatalf("unexpected routing snapshot after sync %d", i)
		}
		if c := snap.Combos[promo.ID]; c == nil || len(c.Steps) != 1 || c.Steps[0].Model.ID != manual.ID {
			t.Fatalf("manual model lost its route: %+v", c)
		}
		if c := snap.Combos[mixed.ID]; c == nil || len(c.Steps) != 1 || c.Steps[0].Model.ID != keep.ID || c.Steps[0].Weight != 3 {
			t.Fatalf("retained route: %+v", c)
		}
	}
	combos, err := a.St.ListCombos()
	if err != nil || len(combos) != 3 || len(combos[0].Steps) != 1 || len(combos[1].Steps) != 0 || len(combos[2].Steps) != 1 {
		t.Fatalf("expected only obsolete steps to be removed: %+v, %v", combos, err)
	}
}

func TestManualMarkSurvivesListingAndPriceEdits(t *testing.T) {
	a, mux, p := newModelFetchAdmin(t, "openai", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"standard"}]}`)
	})
	if _, err := a.St.SyncProviderModels(p.ID, map[string]store.ModelMetadata{"promo": {}}, false); err != nil {
		t.Fatal(err)
	}
	models, err := a.St.ListProviderModels(p.ID)
	if err != nil || len(models) != 1 {
		t.Fatalf("initial catalog: %+v, %v", models, err)
	}
	m := models[0]
	path := fmt.Sprintf("/models/%d", m.ID)
	source := path + "/source"
	doReq(t, mux, "PUT", source, `{"source":"manual"}`, false, 401)
	doReq(t, mux, "PUT", source, `{"source":"other"}`, true, 400)
	doReq(t, mux, "PUT", "/models/99999/source", `{"source":"manual"}`, true, 404)
	doReq(t, mux, "PUT", source, `{"source":"manual"}`, true, 200)

	// A price edit from an older tab can still carry source=fetched.
	m.InputPrice = 0.25
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	doReq(t, mux, "PUT", path, string(body), true, 200)
	if result, err := a.St.SyncProviderModels(p.ID, map[string]store.ModelMetadata{"promo": {}, "standard": {}}, false); err != nil || result.Created != 1 || result.ManualKept != 0 {
		t.Fatalf("overlapping provider list: %+v, %v", result, err)
	}
	fetch := fmt.Sprintf("/providers/%d/models/fetch", p.ID)
	doReq(t, mux, "POST", fetch, "", true, 200)
	m.Source = "manual"
	models, err = a.St.ListProviderModels(p.ID)
	if err != nil || len(models) != 2 || !reflect.DeepEqual(models[0], m) {
		t.Fatalf("manual model lost after it disappeared upstream: %+v, %v", models, err)
	}
	doReq(t, mux, "PUT", source, `{"source":"fetched"}`, true, 200)
	doReq(t, mux, "POST", fetch, "", true, 200)
	if ms, err := a.St.ListProviderModels(p.ID); err != nil || len(ms) != 1 || ms[0].Name != "standard" {
		t.Fatalf("model did not resume syncing: %+v, %v", ms, err)
	}
}

func TestFetchModelsAnthropicPagination(t *testing.T) {
	a, mux, p := newModelFetchAdmin(t, "anthropic", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "test-key" || r.Header.Get("Anthropic-Version") == "" {
			t.Error("missing Anthropic headers")
		}
		if r.URL.Query().Get("after_id") == "a&b" {
			fmt.Fprint(w, `{"data":[{"id":"b"}],"has_more":false}`)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"a&b"}],"has_more":true,"last_id":"a&b"}`)
	})
	doReq(t, mux, "POST", fmt.Sprintf("/providers/%d/models/fetch", p.ID), "", true, 200)
	if len(a.Mgr.Load().Models) != 2 {
		t.Error("did not sync both pages")
	}
}

func TestFetchModelsPublishesPreviouslyCommittedChanges(t *testing.T) {
	a, mux, p := newModelFetchAdmin(t, "openai", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"new"}]}`)
	})
	if _, err := a.St.SyncProviderModels(p.ID, map[string]store.ModelMetadata{"old": {}}, false); err != nil {
		t.Fatal(err)
	}
	if err := a.rebuild(); err != nil {
		t.Fatal(err)
	}
	// Simulate a committed transaction followed by a failed snapshot rebuild.
	if _, err := a.St.SyncProviderModels(p.ID, map[string]store.ModelMetadata{"new": {}}, false); err != nil {
		t.Fatal(err)
	}
	doReq(t, mux, "POST", fmt.Sprintf("/providers/%d/models/fetch", p.ID), "", true, 200)
	snap := a.Mgr.Load()
	ms, err := a.St.ListProviderModels(p.ID)
	if err != nil || len(ms) != 1 || len(snap.Models) != 1 || snap.Models[ms[0].ID] == nil {
		t.Fatalf("retry did not refresh routing: %+v, %v", ms, err)
	}
}

func TestFetchModelsRejectsIncompleteLists(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"no data", `{}`},
		{"null data", `{"data":null}`},
		{"error envelope", `{"error":{"message":"unavailable"},"data":[{"id":"partial"}]}`},
		{"malformed entry", `{"data":[{"id":"partial"},{}]}`},
		{"blank id", `{"data":[{"id":"partial"},{"id":" "}]}`},
		{"truncated", `{"data":[{"id":"partial"}`},
		{"extra response", `{"data":[{"id":"partial"}]}{}`},
		{"missing cursor", `{"data":[{"id":"partial"}],"has_more":true}`},
		{"truncated list", `{"data":[{"id":"second"}],"total":3}`},
		{"unsupported cursor", `{"data":[{"id":"second"}],"next_cursor":"more"}`},
		{"repeating cursor", `{"data":[{"id":"partial"}],"has_more":true,"last_id":"partial"}`},
		{"empty next page", `{"data":[]}`},
		{"failed next page", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, mux, p := newModelFetchAdmin(t, "openai", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("after") == "" {
					fmt.Fprint(w, `{"data":[{"id":"partial"}],"has_more":true,"last_id":"partial"}`)
				} else if tc.body == "" {
					http.Error(w, "upstream authentication failed", 401)
				} else {
					fmt.Fprint(w, tc.body)
				}
			})
			m := store.Model{ProviderID: p.ID, Name: "original", Source: "fetched", Enabled: true}
			if err := a.St.CreateModel(&m); err != nil {
				t.Fatal(err)
			}
			if err := a.rebuild(); err != nil {
				t.Fatal(err)
			}
			before := a.Mgr.Load()
			doReq(t, mux, "POST", fmt.Sprintf("/providers/%d/models/fetch?allow_empty=true", p.ID), "", true, 502)
			ms, err := a.St.ListProviderModels(p.ID)
			if err != nil || !reflect.DeepEqual(ms, []store.Model{m}) || a.Mgr.Load() != before {
				t.Fatalf("failed sync changed the catalog: %+v, %v", ms, err)
			}
		})
	}
}

func TestFetchModelsEmptyRequiresConfirmation(t *testing.T) {
	a, mux, p := newModelFetchAdmin(t, "openai", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[]}`)
	})
	path := fmt.Sprintf("/providers/%d/models/fetch", p.ID)
	m := store.Model{ProviderID: p.ID, Name: "old", Source: "fetched", Enabled: true}
	if err := a.St.CreateModel(&m); err != nil {
		t.Fatal(err)
	}
	res := doReq(t, mux, "POST", "/models", fmt.Sprintf(`{"provider_id":%d,"name":"promo"}`, p.ID), true, 200)
	var manual store.Model
	if err := json.Unmarshal(res.Body.Bytes(), &manual); err != nil || manual.Source != "manual" {
		t.Fatalf("manual model: %s", res.Body)
	}
	doReq(t, mux, "POST", path, "", true, 412)
	if ms, err := a.St.ListProviderModels(p.ID); err != nil || len(ms) != 2 || a.Mgr.Load().Models[m.ID] == nil {
		t.Fatalf("cleared without confirmation: %+v, %v", ms, err)
	}
	doReq(t, mux, "POST", path+"?allow_empty=true", "", true, 200)
	if snap := a.Mgr.Load(); len(snap.Models) != 1 || snap.Models[manual.ID] == nil {
		t.Error("confirmed empty list must remove only fetched models")
	}
	// A manual-only catalog has nothing to prune and needs no confirmation.
	before := a.Mgr.Load()
	doReq(t, mux, "POST", path, "", true, 200)
	if a.Mgr.Load() != before {
		t.Fatal("manual-only catalog changed")
	}
}

func TestFetchModelsConcurrentChanges(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	a, mux, p := newModelFetchAdmin(t, "openai", func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"stale"}]}`)
	})
	path := fmt.Sprintf("/providers/%d/models/fetch", p.ID)
	req := httptest.NewRequest("POST", "/admin/api"+path, nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin-test"})
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		mux.ServeHTTP(rec, req)
	}()
	select {
	case <-entered:
	case <-done:
		t.Fatalf("first request did not reach provider: %s", rec.Body)
	}
	doReq(t, mux, "POST", path, "", true, 409)
	p.BaseURL = "https://new.invalid"
	if err := a.St.UpdateProvider(&p); err != nil {
		t.Fatal(err)
	}
	if err := a.rebuild(); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-done
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale response: %d %s", rec.Code, rec.Body)
	}
	if ms, err := a.St.ListProviderModels(p.ID); err != nil || len(ms) != 0 {
		t.Fatalf("stale results applied after provider changed: %+v, %v", ms, err)
	}
}
