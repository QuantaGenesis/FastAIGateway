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
	for _, q := range []string{"ALTER TABLE endpoint_keys DROP COLUMN key_encrypted", "ALTER TABLE providers DROP COLUMN max_inflight", "ALTER TABLE combo_steps DROP COLUMN key_policy", "ALTER TABLE combo_steps DROP COLUMN tier"} {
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
	keys, err := s.ListEndpointKeys()
	if err != nil || len(keys) != 1 || keys[0].ID != legacy.ID || keys[0].KeyHash != legacy.KeyHash || keys[0].CanCopy {
		t.Fatal("migration did not preserve the hash-only key", err)
	}
	ps, err := s.ListProviders()
	if err != nil || len(ps) != 1 || ps[0].MaxInflight != 0 {
		t.Fatalf("providers %+v %v", ps, err)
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
