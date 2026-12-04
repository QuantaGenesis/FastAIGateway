package admin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"fastgateway/internal/crypto"
	"fastgateway/internal/state"
	"fastgateway/internal/store"
)

func TestEndpointSecretLifecycle(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cipher, err := crypto.NewCipher(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	admin := New(st, state.NewManager(), nil, cipher, nil)
	admin.sessions["admin-test"] = time.Now().Add(time.Minute)
	mux := http.NewServeMux()
	admin.Register(mux)
	request := func(method, suffix, body string, authed bool, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/admin/api/endpoint-keys"+suffix, strings.NewReader(body))
		if authed {
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin-test"})
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s returned %d, want %d", method, suffix, rec.Code, status)
		}
		return rec
	}
	created := request("POST", "", `{"name":"new key"}`, true, 200)
	var result struct {
		Key      string
		Endpoint store.EndpointKey
	}
	if json.Unmarshal(created.Body.Bytes(), &result) != nil || !result.Endpoint.CanCopy || result.Key == "" || created.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("creation must return the recoverable key without caching")
	}
	id := result.Endpoint.ID
	path := "/" + strconv.FormatInt(id, 10)
	enc, hash, err := st.EndpointSecret(id)
	if err != nil || hash != crypto.HashKey(result.Key) || len(enc) == 0 || bytes.Contains(enc, []byte(result.Key)) {
		t.Fatal("expected a hash and an encrypted copy")
	}
	list := request("GET", "", "", true, 200).Body.String()
	for _, secret := range []string{result.Key, hash, base64.StdEncoding.EncodeToString(enc)} {
		if strings.Contains(list, secret) {
			t.Fatal("list endpoint exposed secret material")
		}
	}
	request("POST", path+"/reveal", "", false, 401)
	request("PUT", path+"/secret", `{}`, false, 401)
	request("PUT", path, `{"enabled":false}`, true, 200)
	checkKey := func(path, want string) {
		t.Helper()
		rec := request("POST", path+"/reveal", "", true, 200)
		var got struct{ Key string }
		if rec.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Key != want {
			t.Fatal("could not retrieve the original key with cache disabled")
		}
	}
	checkKey(path, result.Key)

	const original = "fg-legacy-fixture"
	legacy := store.EndpointKey{Name: "legacy", KeyHash: crypto.HashKey(original), KeyPrefix: original[:8], Enabled: true}
	if err := st.CreateEndpointKey(&legacy); err != nil {
		t.Fatal(err)
	}
	legacyPath := "/" + strconv.FormatInt(legacy.ID, 10)
	request("POST", legacyPath+"/reveal", "", true, 409)
	request("PUT", legacyPath+"/secret", `{"key":"fg-legacy-wrong"}`, true, 400)
	request("POST", legacyPath+"/reveal", "", true, 409)
	for i := 0; i < 2; i++ {
		request("PUT", legacyPath+"/secret", `{"key":"fg-legacy-fixture"}`, true, 200)
	}
	checkKey(legacyPath, original)
	request("DELETE", legacyPath, "", true, 200)
	request("POST", legacyPath+"/reveal", "", true, 404)
	request("PUT", legacyPath+"/secret", `{"key":"fg-legacy-fixture"}`, true, 400)
}

func TestBulkDeleteEndpointKeys(t *testing.T) {
	_, st, mux := newTestAdmin(t)

	var ids []int64
	for i := 0; i < 3; i++ {
		rec := doReq(t, mux, "POST", "/endpoint-keys", `{"name":"k`+strconv.Itoa(i)+`"}`, true, 200)
		var res struct {
			Endpoint store.EndpointKey `json:"endpoint"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &res) != nil || res.Endpoint.ID == 0 {
			t.Fatalf("create: %s", rec.Body.String())
		}
		ids = append(ids, res.Endpoint.ID)
	}

	rec := doReq(t, mux, "POST", "/endpoint-keys/bulk-delete",
		`{"ids":[`+strconv.FormatInt(ids[0], 10)+`,777,`+strconv.FormatInt(ids[2], 10)+`]}`, true, 200)
	var res struct {
		Deleted int64   `json:"deleted"`
		Missing []int64 `json:"missing"`
	}
	if json.Unmarshal(rec.Body.Bytes(), &res) != nil || res.Deleted != 2 || len(res.Missing) != 1 || res.Missing[0] != 777 {
		t.Fatalf("bulk delete response: %s", rec.Body.String())
	}
	rest, err := st.ListEndpointKeys()
	if err != nil || len(rest) != 1 || rest[0].ID != ids[1] {
		t.Fatalf("keys after bulk delete: %+v (%v)", rest, err)
	}

	// guards
	doReq(t, mux, "POST", "/endpoint-keys/bulk-delete", `{}`, true, 400)
	doReq(t, mux, "POST", "/endpoint-keys/bulk-delete", `{"ids":[]}`, true, 400)
	doReq(t, mux, "POST", "/endpoint-keys/bulk-delete", `{"ids":[1]}`, false, 401)
}
