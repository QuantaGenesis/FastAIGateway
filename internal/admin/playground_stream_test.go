package admin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPlaygroundStreamDelivery(t *testing.T) {
	const first = ": keep-alive\r\n\r\ndata: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\r\n\r\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"Xin \"}}]}\r\n\r\n"
	const last = "data: {\"choices\":[{\"delta\":{\"content\":\"chào!\"}}]}\n\ndata: [DONE]\n\n"
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model     string
			Stream    bool
			MaxTokens int `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || !in.Stream || in.Model != "stub-model" || in.MaxTokens != 4096 ||
			r.Header.Get("Accept") != "text/event-stream" || r.Header.Get("Authorization") != "Bearer sk-first" {
			t.Errorf("unexpected upstream request %+v, err %v", in, err)
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		io.WriteString(w, first)
		w.(http.Flusher).Flush()
		select {
		case <-release:
			io.WriteString(w, last)
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	a, _, mux, _ := newPlaygroundAdmin(t)
	_, _, combo, pin, _ := playgroundFixture(t, mux, up.URL)
	ep, raw := playgroundKey(t, mux)
	server := httptest.NewServer(mux)
	defer server.Close()
	payload := fmt.Sprintf(`{"combo_id":%d,"provider_key_id":%d,"endpoint_key_id":%d,"stream":true,"max_tokens":4096}`, combo, pin, ep)
	req, err := http.NewRequest("POST", server.URL+"/admin/api/playground/chat", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin-test"})
	req.Header.Set("Accept", "application/x-ndjson")
	client := server.Client()
	client.Timeout = 5 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatal(resp.Status, resp.Header.Get("Content-Type"))
	}
	dec := json.NewDecoder(resp.Body)
	var event struct{ Chunk string }
	if err := dec.Decode(&event); err != nil || event.Chunk != first {
		t.Fatalf("first write %q, err %v", event.Chunk, err)
	}
	// The second half is deliberately withheld until the browser has the first.
	close(release)
	rest, result := readPlaygroundStream(t, dec)
	if !result.Stream || !result.OK || result.Status != 200 || result.PinnedKeyID != pin || len(result.Attempts) != 1 ||
		rest != last || result.ResponseBody != first+last || result.Attempts[0].ResponseBody != first+last {
		t.Fatalf("wrong report %+v", result)
	}
	serialized, _ := json.Marshal(result)
	if strings.Contains(string(serialized), raw) || strings.Contains(string(serialized), "sk-first") {
		t.Fatal("exposed credentials")
	}
	if recent := a.Usage.Recent(); len(recent) != 1 || !recent[0].Stream {
		t.Fatalf("usage %+v", recent)
	}
}

func TestPlaygroundStreamReport(t *testing.T) {
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n"
	const failure = "data: {\"error\":{\"type\":\"rate_limit_error\",\"message\":\"provider busy\"}}\n\n"
	for _, tc := range []struct {
		name, body        string
		wantOK, truncated bool
	}{
		{"interrupted", delta + failure, false, false},
		{"large", strings.Repeat(delta, 1600) + "data: [DONE]\n\n", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, tc.body)
			}))
			defer up.Close()
			_, _, mux, _ := newPlaygroundAdmin(t)
			_, _, combo, _, _ := playgroundFixture(t, mux, up.URL)
			ep, _ := playgroundKey(t, mux)
			req := fmt.Sprintf(`{"combo_id":%d,"endpoint_key_id":%d,"stream":true}`, combo, ep)
			rec := doReq(t, mux, "POST", "/playground/chat", req, true, 200)
			var result playgroundView
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if result.OK != tc.wantOK || result.Status != 200 || len(result.Attempts) != 1 ||
				result.Truncated != tc.truncated || result.Attempts[0].Truncated != tc.truncated {
				t.Fatal("incorrect completion or truncation status")
			}
			want := tc.body[:min(len(tc.body), 64<<10)]
			if result.ResponseBody != want || result.Attempts[0].ResponseBody != want {
				t.Fatal("wrong raw response preview")
			}
			if !tc.wantOK && (result.Attempts[0].Status != 429 || result.Attempts[0].Err != "provider busy") {
				t.Fatal("lost stream error")
			}
		})
	}
}

func TestPlaygroundStreamFailover(t *testing.T) {
	const failed = ": first attempt\n\ndata: {\"error\":{\"type\":\"rate_limit_error\",\"message\":\"busy\"}}\n\n"
	const success = "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			io.WriteString(w, failed)
			return
		}
		io.WriteString(w, success)
	}))
	defer up.Close()
	_, _, mux, _ := newPlaygroundAdmin(t)
	_, _, combo, _, _ := playgroundFixture(t, mux, up.URL)
	ep, _ := playgroundKey(t, mux)
	payload := fmt.Sprintf(`{"combo_id":%d,"endpoint_key_id":%d,"stream":true}`, combo, ep)
	req := httptest.NewRequest("POST", "/admin/api/playground/chat", strings.NewReader(payload))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin-test"})
	req.Header.Set("Accept", "application/x-ndjson")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	chunks, result := readPlaygroundStream(t, json.NewDecoder(rec.Body))
	if !result.OK || chunks != success || result.ResponseBody != success ||
		len(result.Attempts) != 2 || result.Attempts[0].Status != 429 ||
		result.Attempts[0].ResponseBody != failed || result.Attempts[1].ResponseBody != success {
		t.Fatalf("incorrect stream after failover: chunks %q, report %+v", chunks, result)
	}
}

func readPlaygroundStream(t *testing.T, dec *json.Decoder) (string, *playgroundView) {
	t.Helper()
	var chunks strings.Builder
	var result *playgroundView
	for result == nil {
		var line struct {
			Chunk  string
			Result *playgroundView
		}
		if err := dec.Decode(&line); err != nil {
			t.Fatal(err)
		}
		chunks.WriteString(line.Chunk)
		result = line.Result
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		t.Fatalf("expected exactly one terminal report, got %v", err)
	}
	return chunks.String(), result
}

func TestPlaygroundMaxTokens(t *testing.T) {
	up, log := stubUpstream(t, stubReply)
	_, _, mux, _ := newPlaygroundAdmin(t)
	_, _, combo, _, _ := playgroundFixture(t, mux, up.URL)
	ep, _ := playgroundKey(t, mux)
	base := fmt.Sprintf(`{"combo_id":%d,"endpoint_key_id":%d,"stream":false`, combo, ep)
	for _, value := range []string{"0", "-1", "1.2"} {
		doReq(t, mux, "POST", "/playground/chat", base+`,"max_tokens":`+value+"}", true, 400)
	}
	doReq(t, mux, "POST", "/playground/chat", base+`,"max_tokens":4096}`, true, 200)
	doReq(t, mux, "POST", "/playground/chat", base+"}", true, 200)
	_, bodies, _ := log.snapshot()
	if len(bodies) != 2 || !strings.Contains(bodies[0], `"stream":false`) || !strings.Contains(bodies[0], `"max_tokens":4096`) || strings.Contains(bodies[1], "max_tokens") {
		t.Fatalf("upstream requests: %v", bodies)
	}
}
