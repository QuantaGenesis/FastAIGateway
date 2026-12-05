package admin

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"fastgateway/internal/health"
	"fastgateway/internal/store"
)

func TestResetKeyCooldown(t *testing.T) {
	a, _, mux := newTestAdmin(t)
	var provider store.Provider
	rec := doReq(t, mux, "POST", "/providers", `{"name":"test","base_url":"http://up.invalid"}`, true, 200)
	if err := json.Unmarshal(rec.Body.Bytes(), &provider); err != nil {
		t.Fatal(err)
	}
	var other store.Provider
	rec = doReq(t, mux, "POST", "/providers", `{"name":"other","base_url":"http://other.invalid"}`, true, 200)
	if err := json.Unmarshal(rec.Body.Bytes(), &other); err != nil {
		t.Fatal(err)
	}
	keysPath := fmt.Sprintf("/providers/%d/keys", provider.ID)
	rec = doReq(t, mux, "POST", keysPath, `{"keys":["first","second"]}`, true, 200)
	var result struct{ IDs []int64 }
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || len(result.IDs) != 2 {
		t.Fatalf("creating keys: %s", rec.Body.String())
	}
	first := a.Mgr.Load().Keys[result.IDs[0]]
	second := a.Mgr.Load().Keys[result.IDs[1]]
	path := fmt.Sprintf("%s/%d/reset-cooldown", keysPath, first.ID)
	now := time.Now().UnixMilli()
	first.Health.Apply(health.Outcome{Status: 401}, now)
	first.Health.Apply(health.Outcome{Status: 403}, now)
	second.Health.Apply(health.Outcome{Status: 429, RetryAfterMS: 90_000}, now)

	doReq(t, mux, "POST", path, "", false, 401)
	doReq(t, mux, "POST", fmt.Sprintf("/providers/%d/keys/%d/reset-cooldown", other.ID, first.ID), "", true, 404)
	doReq(t, mux, "POST", keysPath+"/9999/reset-cooldown", "", true, 404)
	if first.Available(now) {
		t.Fatal("rejected reset made the key available")
	}
	for range 2 {
		doReq(t, mux, "POST", path, "", true, 200)
	}
	if !first.Available(now) || second.Health.CooldownRemaining(now) != 90_000 {
		t.Fatal("reset must make only the selected key available")
	}
	if calls, errors, status, last := first.Health.CallStats(); calls != 2 || errors != 2 || status != 403 || last != now {
		t.Fatal("reset changed attempt history")
	}
	first.Health.Apply(health.Outcome{Status: 403}, now)
	if got := first.Health.CooldownRemaining(now); got != 30_000 {
		t.Fatalf("first auth failure after reset cooled for %d ms", got)
	}
}
