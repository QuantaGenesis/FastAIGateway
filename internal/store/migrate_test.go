package store

import (
	"path/filepath"
	"testing"
)

func TestV2ConfigDefaultsAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v2.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	p := Provider{Name: "fixture", BaseURL: "http://fixture.invalid", Protocol: "openai", Enabled: true}
	if err = s.CreateProvider(&p); err != nil {
		t.Fatal(err)
	}
	m := Model{ProviderID: p.ID, Name: "m", Enabled: true}
	if err = s.CreateModel(&m); err != nil {
		t.Fatal(err)
	}
	c := Combo{Name: "combo", Serves: "m", Enabled: true, Strategy: "weighted", Steps: []ComboStep{{ModelID: m.ID, ProviderID: p.ID, Weight: 7}}}
	if err = s.CreateCombo(&c); err != nil {
		t.Fatal(err)
	}
	legacy := EndpointKey{Name: "legacy", KeyPrefix: "old", KeyHash: "fixture-hash", Enabled: true}
	if err = s.CreateEndpointKey(&legacy); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"ALTER TABLE endpoint_keys DROP COLUMN key_encrypted", "ALTER TABLE providers DROP COLUMN max_inflight", "ALTER TABLE providers DROP COLUMN proxy_ids", "ALTER TABLE proxies DROP COLUMN skip_tls_verify", "ALTER TABLE combo_steps DROP COLUMN key_policy", "ALTER TABLE combo_steps DROP COLUMN tier"} {
		if _, err = s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// proxy registry survives reopen and round-trips secrets; the
	// skip_tls_verify column is re-added by migration with its default
	px := Proxy{Name: "egress", Scheme: "socks5", Host: "127.0.0.1:1080", URLEncrypted: []byte("socks5://127.0.0.1:1080"), Enabled: true}
	if err = s.CreateProxy(&px); err != nil {
		t.Fatal(err)
	}
	if err = s.UpdateProxy(&Proxy{ID: px.ID, Name: "egress2", SkipTLSVerify: true, Enabled: false}); err != nil {
		t.Fatal(err)
	}
	pxs, err := s.ListProxies()
	if err != nil || len(pxs) != 1 || pxs[0].Name != "egress2" || pxs[0].Enabled || !pxs[0].SkipTLSVerify || string(pxs[0].URLEncrypted) != "socks5://127.0.0.1:1080" {
		t.Fatalf("proxies %+v %v", pxs, err)
	}
	keys, err := s.ListEndpointKeys()
	if err != nil || len(keys) != 1 || keys[0].ID != legacy.ID || keys[0].KeyHash != legacy.KeyHash || keys[0].CanCopy {
		t.Fatal("migration did not preserve the hash-only key", err)
	}
	ps, err := s.ListProviders()
	if err != nil || len(ps) != 1 || ps[0].MaxInflight != 0 {
		t.Fatalf("providers %+v %v", ps, err)
	}
	// the proxy_ids column re-added by migration pins the created proxy
	p2 := ps[0]
	p2.ProxyIDs = []int64{px.ID}
	if err = s.UpdateProvider(&p2); err != nil {
		t.Fatal(err)
	}
	ps, err = s.ListProviders()
	if err != nil || len(ps[0].ProxyIDs) != 1 || ps[0].ProxyIDs[0] != px.ID {
		t.Fatalf("provider proxy_ids round-trip: %+v %v", ps, err)
	}
	if err = s.DeleteProxy(px.ID); err != nil {
		t.Fatal(err)
	}
	cs, err := s.ListCombos()
	if err != nil || len(cs) != 1 || len(cs[0].Steps) != 1 {
		t.Fatalf("combos %+v %v", cs, err)
	}
	step := cs[0].Steps[0]
	if step.Weight != 7 || step.KeyPolicy != "weighted" || step.Tier != 0 {
		t.Fatal(step)
	}
	cs[0].Steps[0].KeyPolicy = "ordered"
	cs[0].Steps[0].Tier = 2
	if err = s.UpdateCombo(&cs[0]); err != nil {
		t.Fatal(err)
	}
	cs, err = s.ListCombos()
	if err != nil || cs[0].Steps[0].Tier != 2 || cs[0].Steps[0].KeyPolicy != "ordered" {
		t.Fatalf("%+v %v", cs, err)
	}
}
