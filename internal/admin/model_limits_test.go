package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"fastgateway/internal/proxy"
	"fastgateway/internal/store"
)

func TestFetchModelLimitsEndToEnd(t *testing.T) {
	var upstream atomic.Value
	upstream.Store(`{"data":[{"id":"GLM-5.4","context_length":1048576,
		"top_provider":{"context_length":1048576,"max_completion_tokens":128000}}]}`)
	a, mux, p := newModelFetchAdmin(t, "openai", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, upstream.Load())
	})
	gw := proxy.Gateway{State: a.Mgr}
	gw.Register(mux)
	fetch := func(created, updated int) {
		t.Helper()
		resp := doReq(t, mux, "POST", fmt.Sprintf("/providers/%d/models/fetch", p.ID), "", true, 200)
		var got store.ModelSyncResult
		if err := json.Unmarshal(resp.Body.Bytes(), &got); err != nil || got.Created != created || got.Updated != updated {
			t.Fatalf("fetch: %s", resp.Body)
		}
	}
	check := func(context, output int) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/models", nil))
		var got struct{ Data []map[string]any }
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Data) != 1 || got.Data[0]["id"] != "fpt-glm" {
			t.Fatalf("model list: %s", rec.Body)
		}
		for k, want := range map[string]int{"context_length": context, "max_completion_tokens": output} {
			v, present := got.Data[0][k]
			if present != (want > 0) || present && v != float64(want) {
				t.Fatalf("%s: want %d (omit zero), got %s", k, want, rec.Body)
			}
		}
	}

	fetch(1, 0)
	ms, err := a.St.ListProviderModels(p.ID)
	if err != nil || len(ms) != 1 {
		t.Fatalf("provider models: %v, %v", ms, err)
	}
	m := ms[0]
	path := fmt.Sprintf("/models/%d", m.ID)
	doReq(t, mux, "POST", "/combos", fmt.Sprintf(`{"name":"glm","serves":"fpt-glm","strategy":"failover","steps":[{"model_id":%d}]}`, m.ID), true, 200)
	check(1048576, 128000)
	before := a.Mgr.Load()
	fetch(0, 0)
	if before != a.Mgr.Load() {
		t.Fatal("unchanged limits rebuilt routing")
	}

	// Simulate a sync that committed before a failed routing rebuild.
	upstream.Store(`{"data":[{"id":"GLM-5.4","context_window":200000,"max_output_tokens":20000}]}`)
	if _, err := a.St.SyncProviderModels(p.ID, map[string]store.ModelMetadata{"GLM-5.4": {ProviderLimits: store.ModelLimits{ContextWindow: 200000, MaxOutputTokens: 20000}}}, false); err != nil {
		t.Fatal(err)
	}
	fetch(0, 0)
	check(200000, 20000)
	doReq(t, mux, "PUT", path+"/limits", `{"context_window":120000,"max_output_tokens":0}`, true, 200)
	check(120000, 20000)
	// Price-only edits must leave overrides alone and cannot spoof provider data.
	doReq(t, mux, "PUT", path, fmt.Sprintf(`{"provider_id":%d,"name":"GLM-5.4","enabled":true,"input_price":1.5,"provider_limits":{"max_output_tokens":42}}`, p.ID), true, 200)
	check(120000, 20000)
	upstream.Store(`{"data":[{"id":"GLM-5.4","max_model_len":256000,"max_completion_tokens":30000}]}`)
	fetch(0, 1)
	check(120000, 30000)
	doReq(t, mux, "PUT", path+"/limits", `{"context_window":0,"max_output_tokens":0}`, true, 200)
	check(256000, 30000)
	doReq(t, mux, "PUT", path+"/limits", `{"context_window":8192,"max_output_tokens":0}`, true, 200)
	check(8192, 8192)
	doReq(t, mux, "PUT", path+"/limits", `{"context_window":0,"max_output_tokens":4096}`, true, 200)
	upstream.Store(`{"data":[{"id":"GLM-5.4"}]}`)
	fetch(0, 1)
	check(0, 4096)
	doReq(t, mux, "PUT", path+"/limits", `{"context_window":0,"max_output_tokens":0}`, true, 200)
	check(0, 0)
	ms, err = a.St.ListProviderModels(p.ID)
	if err != nil || len(ms) != 1 || ms[0].ID != m.ID || ms[0].InputPrice != 1.5 || ms[0].Source != "fetched" {
		t.Fatalf("catalog after limits and price edits: %+v, %v", ms, err)
	}
}

func TestFetchLimitsNormalizesMetadataAcrossPages(t *testing.T) {
	a, mux, p := newModelFetchAdmin(t, "openai", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("after") == "" {
			fmt.Fprint(w, `{"data":[
				{"id":" a ","context_length":1048576,"max_model_len":"65536","max_output_tokens":16384},
				{"id":"b","context_length":null,"context_window":" 8192 ","top_provider":{"max_completion_tokens":"512"}},
				{"id":"c","context_window":true,"max_model_len":-1,"max_output_tokens":1.5,"max_completion_tokens":"unknown","top_provider":[]}
			],"has_more":true,"last_id":"c"}`)
			return
		}
		fmt.Fprint(w, `{"data":[
			{"id":"a","context_length":80000,"max_completion_tokens":4096},
			{"id":"c","context_length":999999999999999999999999,"max_output_tokens":0},
			{"id":"d","top_provider":{"context_length":4096,"max_completion_tokens":2048}}
		]}`)
	})
	doReq(t, mux, "POST", fmt.Sprintf("/providers/%d/models/fetch", p.ID), "", true, 200)
	want := map[string]store.ModelLimits{
		"a": {ContextWindow: 65536, MaxOutputTokens: 4096},
		"b": {ContextWindow: 8192, MaxOutputTokens: 512},
		"c": {},
		"d": {ContextWindow: 4096, MaxOutputTokens: 2048},
	}
	ms, err := a.St.ListProviderModels(p.ID)
	if err != nil || len(ms) != len(want) {
		t.Fatalf("models: %+v, %v", ms, err)
	}
	for _, m := range ms {
		if l, ok := want[m.Name]; !ok || m.ProviderLimits != l || m.Limits() != l {
			t.Errorf("limits for %q: %+v, want %+v", m.Name, m.ProviderLimits, l)
		}
	}
}

func TestModelLimitValidation(t *testing.T) {
	a, mux, p := newModelFetchAdmin(t, "openai", func(http.ResponseWriter, *http.Request) {})
	base := fmt.Sprintf(`"provider_id":%d,"name":"manual","enabled":true`, p.ID)
	doReq(t, mux, "POST", "/models", "{"+base+`,"context_window":-5}`, true, 400)
	res := doReq(t, mux, "POST", "/models", "{"+base+`,"context_window":8192,"max_output_tokens":1000}`, true, 200)
	var m store.Model
	if err := json.Unmarshal(res.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/models/%d/limits", m.ID)
	valid := `{"context_window":4096,"max_output_tokens":256}`
	doReq(t, mux, "PUT", path, valid, false, 401)
	doReq(t, mux, "PUT", "/models/9999/limits", valid, true, 404)
	for _, body := range []string{
		`{}`, `{"context_window":0}`, `{"context_window":null,"max_output_tokens":1}`,
		`{"context_window":1,"max_output_tokens":2}`, `{"context_window":1.5,"max_output_tokens":0}`,
		`{"context_window":0,"max_output_tokens":-1}`, `{"context_window":2147483648,"max_output_tokens":0}`,
	} {
		doReq(t, mux, "PUT", path, body, true, 400)
	}
	if got := a.Mgr.Load().Models[m.ID]; got.ContextWindow != 8192 || got.MaxOutputTokens != 1000 {
		t.Fatalf("invalid update changed limits: %+v", got)
	}
}

func TestRefreshOnlyMatchingModels(t *testing.T) {
	var upstream atomic.Value
	upstream.Store(`{"data":[
		{"id":"a","context_length":1000,"architecture":{"input_modalities":["image","text"]}},
		{"id":"b","context_window":2048,"input":["text"]}]}`)
	a, mux, p := newModelFetchAdmin(t, "openai", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, upstream.Load())
	})
	prefix := fmt.Sprintf("/providers/%d/models/", p.ID)
	doReq(t, mux, "POST", prefix+"fetch", "", true, 200)
	models, err := a.St.ListProviderModels(p.ID)
	if err != nil || len(models) != 2 || !models[0].ImageInput || !models[0].TextInput {
		t.Fatalf("initial discovery: %+v %v", models, err)
	}
	one, two := models[0], models[1]
	doReq(t, mux, "PUT", fmt.Sprintf("/models/%d/limits", one.ID), `{"context_window":4000,"max_output_tokens":0}`, true, 200)
	doReq(t, mux, "POST", "/combos", fmt.Sprintf(`{"name":"mix","serves":"mix","strategy":"failover","steps":[{"model_id":%d},{"model_id":%d,"tier":1}]}`, one.ID, two.ID), true, 200)
	doReq(t, mux, "POST", "/combos", fmt.Sprintf(`{"name":"single","serves":"single","strategy":"failover","steps":[{"model_id":%d}]}`, one.ID), true, 200)
	gw := proxy.Gateway{State: a.Mgr}
	gw.Register(mux)
	checkInputs := func(single string) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/models", nil))
		var got struct {
			Data []struct {
				ID    string
				Input json.RawMessage `json:"input_modalities"`
			}
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Data) != 2 ||
			got.Data[0].ID != "mix" || string(got.Data[0].Input) != `["text"]` ||
			got.Data[1].ID != "single" || string(got.Data[1].Input) != single {
			t.Fatalf("unexpected inputs: %s", rec.Body)
		}
	}
	checkInputs(`["text","image"]`)
	refresh := prefix + "refresh"
	doReq(t, mux, "POST", refresh, "", false, 401)
	upstream.Store(`{"data":[
		{"id":"a","limits":{"max_input_tokens":8000,"max_output_tokens":192},"input_modalities":["text"]},
		{"id":"brand-new","context_length":32000}]}`)
	for i := 0; i < 2; i++ {
		before := a.Mgr.Load()
		rec := doReq(t, mux, "POST", refresh, "", true, 200)
		var result store.ModelSyncResult
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result != (store.ModelSyncResult{Total: 2, Matched: 1, Updated: 1 - i}) {
			t.Fatalf("refresh #%d: %s", i, rec.Body)
		}
		if (a.Mgr.Load() == before) != (i == 1) {
			t.Fatal("wrong snapshot invalidation")
		}
	}
	checkInputs(`["text"]`)
	models, err = a.St.ListProviderModels(p.ID)
	if err != nil || len(models) != 2 || models[1] != two || models[0].ID != one.ID || models[0].ContextWindow != 4000 ||
		models[0].ProviderLimits.ContextWindow != 8192 || models[0].Limits().MaxOutputTokens != 192 {
		t.Fatalf("refresh modified unrelated rows or lost override: %+v %v", models, err)
	}
	snap := a.Mgr.Load()
	if len(snap.ResolveCombo(0, "mix").Steps) != 2 {
		t.Fatal("refresh removed fallback")
	}
	upstream.Store(`{"data":[]}`)
	doReq(t, mux, "POST", refresh+"?allow_empty=true", "", true, 200)
	upstream.Store(`{"data":[{"id":"a","context_length":9000}],"has_more":true}`)
	doReq(t, mux, "POST", refresh, "", true, 502)
	if snap != a.Mgr.Load() {
		t.Fatal("empty or failed metadata refresh changed routes")
	}
}

func TestComboDiscoveryBreakdown(t *testing.T) {
	a, mux, p := newModelFetchAdmin(t, "openai", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[
			{"id":"a","context_length":1048576,"max_output_tokens":128000,"input":["text","image"]},
			{"id":"b","context_length":65536,"input":["text"]}]}`)
	})
	doReq(t, mux, "POST", fmt.Sprintf("/providers/%d/models/fetch", p.ID), "", true, 200)
	models, err := a.St.ListProviderModels(p.ID)
	if err != nil || len(models) != 2 {
		t.Fatalf("models: %v %v", models, err)
	}
	one, two := models[0], models[1]
	doReq(t, mux, "PUT", fmt.Sprintf("/models/%d/limits", two.ID), `{"context_window":32768,"max_output_tokens":0}`, true, 200)
	doReq(t, mux, "POST", "/combos", fmt.Sprintf(`{"name":"first","serves":"alias","strategy":"failover","steps":[{"model_id":%d},{"model_id":%d,"tier":1}]}`, one.ID, two.ID), true, 200)
	doReq(t, mux, "POST", "/combos", fmt.Sprintf(`{"name":"other","serves":"alias","strategy":"failover","steps":[{"model_id":%d}]}`, two.ID), true, 200)
	list := func(path string) []comboView {
		t.Helper()
		rec := doReq(t, mux, "GET", path, "", true, 200)
		var got []comboView
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got) != 2 {
			t.Fatalf("combo views: %s", rec.Body)
		}
		return got
	}
	if list("/combos")[0].Discovery != nil {
		t.Fatal("breakdown must be opt-in")
	}
	views := list("/combos?discovery=true")
	d := views[0].Discovery
	if d == nil || d.ContextWindow != 32768 || d.MaxOutputTokens != 0 || len(d.InputModalities) != 1 ||
		d.InputModalities[0] != "text" || len(d.Steps) != 2 || d.ShadowedBy != "" {
		t.Fatalf("mixed combo: %+v", d)
	}
	first, fallback := d.Steps[views[0].Steps[0].ID], d.Steps[views[0].Steps[1].ID]
	if !first.ImageInput || first.MaxOutputTokens != 128000 || fallback.ImageInput || fallback.ContextWindow != 32768 ||
		views[1].Discovery == nil || views[1].Discovery.ShadowedBy != "first" {
		t.Fatalf("step reports: %+v %+v, duplicate: %+v", first, fallback, views[1].Discovery)
	}
	two.Enabled = false
	if err := a.St.UpdateModel(&two); err != nil {
		t.Fatal(err)
	}
	if err := a.rebuild(); err != nil {
		t.Fatal(err)
	}
	views = list("/combos?discovery=true")
	d = views[0].Discovery
	if d == nil || d.ContextWindow != 1048576 || len(d.InputModalities) != 2 || len(d.Steps) != 1 ||
		len(views[0].Steps) != 2 || views[1].Discovery != nil {
		t.Fatalf("inactive steps must only be excluded from discovery: %+v", views)
	}
}

func TestDiscoveryAlternateMetadata(t *testing.T) {
	for _, tc := range []struct {
		row             string
		context, output int
		images          bool
	}{
		{`{"metadata":{"context_window":"4096","input_modalities":["TEXT","IMAGE"]},"max_tokens":256}`, 4096, 256, true},
		{`{"max_model_len":4096,"limits":{"max_input_tokens":8192,"max_output_tokens":1024},"max_tokens":16}`, 4096, 1024, false},
		{`{"limits":{"max_input_tokens":2147483647,"max_output_tokens":1024},"input_modalities":"image"}`, 0, 1024, false},
		{`{"metadata":null,"architecture":"unrelated","limits":[],"context_length":"8192"}`, 8192, 0, false},
		{`{"input_modalities":["text"],"architecture":{"input_modalities":["text","image"]}}`, 0, 0, false},
		{`{"input_modalities":["text"],"input":["text","image"]}`, 0, 0, false},
		{`{"input_modalities":null,"input":["text","image"]}`, 0, 0, true},
	} {
		var model providerModel
		if err := json.Unmarshal([]byte(tc.row), &model); err != nil {
			t.Fatal(err)
		}
		got := model.metadata(store.ModelMetadata{}, false)
		if got.ProviderLimits.ContextWindow != tc.context || got.ProviderLimits.MaxOutputTokens != tc.output || got.ImageInput != tc.images {
			t.Errorf("%s -> %+v", tc.row, got)
		}
	}
}
