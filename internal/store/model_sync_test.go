package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestModelSyncRollsBackDeletesAndStepsOnInsertFailure(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p := Provider{Name: "p", Protocol: "openai", BaseURL: "http://example.invalid"}
	if err := s.CreateProvider(&p); err != nil {
		t.Fatal(err)
	}
	old := Model{Name: "old", ProviderID: p.ID, Source: "fetched"}
	if err := s.CreateModel(&old); err != nil {
		t.Fatal(err)
	}
	combo := Combo{Name: "combo", Serves: "public", Strategy: "failover",
		Steps: []ComboStep{{ProviderID: p.ID, ModelID: old.ID}}}
	if err := s.CreateCombo(&combo); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER fail_insert BEFORE INSERT ON models
		WHEN NEW.name='new' BEGIN SELECT RAISE(ABORT,'forced failure'); END`); err != nil {
		t.Fatal(err)
	}
	if result, err := s.SyncProviderModels(p.ID, []string{"a", "new"}, false); err == nil || result != (ModelSyncResult{}) {
		t.Fatalf("expected failed transaction, got %+v, %v", result, err)
	}
	ms, err := s.ListModels()
	if err != nil || len(ms) != 1 || ms[0].ID != old.ID || ms[0].Name != old.Name {
		t.Fatalf("models after rollback: %+v, %v", ms, err)
	}
	cs, err := s.ListCombos()
	if err != nil || len(cs) != 1 || len(cs[0].Steps) != 1 || cs[0].Steps[0].ModelID != old.ID {
		t.Fatalf("combos after rollback: %+v, %v", cs, err)
	}
}

func TestModelIDsAfterUpgradeAndPruning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v3.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	legacy := Store{db: db}
	for _, migrate := range migrations[:3] {
		if err := legacy.tx(migrate); err != nil {
			t.Fatal(err)
		}
	}
	_, err = db.Exec(`PRAGMA user_version=3;
		INSERT INTO providers(id,name,base_url,created_at) VALUES(1,'p','http://example.invalid',0);
		INSERT INTO models(id,provider_id,name,created_at) VALUES(7,1,'existing',0);
		INSERT INTO usage_minutes(minute,endpoint_key_id,combo_id,model_id,requests,errors,input_tokens,output_tokens,cost)
		VALUES(1,1,1,99,1,0,10,20,0.1)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	res, err := s.SyncProviderModels(1, []string{"existing", "new-1", "new-2"}, false)
	if err != nil || res.Created != 2 {
		t.Fatalf("first sync: %+v, %v", res, err)
	}
	ms, err := s.ListModels()
	if err != nil || len(ms) != 3 || ms[0].ID != 7 || ms[1].ID <= 99 || ms[2].ID <= 99 {
		t.Fatalf("IDs after upgrade: %+v, %v", ms, err)
	}
	if _, err := s.SyncProviderModels(1, []string{"existing"}, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	manual := Model{Name: "manual", ProviderID: 1}
	if err := reopened.CreateModel(&manual); err != nil || manual.ID <= max(ms[1].ID, ms[2].ID) {
		t.Fatalf("model ID reused after restart: %d, %v", manual.ID, err)
	}
}
