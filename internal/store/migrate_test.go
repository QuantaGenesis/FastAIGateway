package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPasswordChangeRequiresExistingAccountAndPreservesSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy #1.db")
	if err := ReplaceAdminPasswordHash(path, "new"); err == nil {
		t.Fatal("changed password for a missing database")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected database to remain absent, got %v", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE admin(id INTEGER PRIMARY KEY, password_hash TEXT)"); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceAdminPasswordHash(path, "new"); err == nil {
		t.Fatal("changed password without an existing account")
	}
	if _, err := db.Exec("INSERT INTO admin VALUES(1, 'old')"); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceAdminPasswordHash(path, "new"); err != nil {
		t.Fatal(err)
	}
	var hash string
	var version int
	if err := db.QueryRow("SELECT password_hash, user_version FROM admin, pragma_user_version WHERE id=1").Scan(&hash, &version); err != nil {
		t.Fatal(err)
	}
	if hash != "new" || version != 0 {
		t.Fatalf("got hash %q, schema version %d", hash, version)
	}
}

func TestUsageCacheMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	legacy := &Store{db: db}
	if err := legacy.tx(migrateLegacySchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA user_version=1;
		INSERT INTO usage_minutes(minute, endpoint_key_id, combo_id, model_id, requests, errors, input_tokens, output_tokens, cost)
		VALUES(10, 1, 1, 1, 2, 0, 42, 7, 0.5)`); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// The upgrade can land in a minute with existing usage.
	if err := s.UpsertUsage([]UsageMinute{{Minute: 10, EndpointID: 1, ComboID: 1, ModelID: 1,
		Requests: 1, InputTokens: 15, OutputTokens: 2, CacheReadTokens: 8, CacheWriteTokens: 3}}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.QueryUsage(10, 10)
	want := UsageRow{Minute: 10, Requests: 3, InputTokens: 57, OutputTokens: 9, Cost: 0.5, CacheReadTokens: 8, CacheWriteTokens: 3}
	if err != nil || len(rows) != 1 || rows[0] != want {
		t.Fatalf("after upgrade: %+v, %v", rows, err)
	}
}

func TestProxyAutoDeleteUpgradeAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxies.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	legacy := &Store{db: db}
	for _, migrate := range migrations[:2] {
		if err := legacy.tx(migrate); err != nil {
			t.Fatal(err)
		}
	}
	_, err = db.Exec(`PRAGMA user_version=2;
		INSERT INTO proxies(id,name,scheme,host,url_encrypted,created_at) VALUES(17,'old','http','localhost',x'01',0);
		INSERT INTO providers(name,base_url,protocol,created_at,proxy_ids) VALUES('provider','http://localhost','openai',0,'[17]')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rule, err := st.ProxyAutoDelete()
	if err != nil || rule.Enabled || rule.MinSuccessPercent != 60 {
		t.Fatalf("upgrade settings: %+v, %v", rule, err)
	}
	rule = ProxyAutoDelete{Enabled: true, MinSuccessPercent: 75}
	if err := st.SetProxyAutoDelete(rule); err != nil {
		t.Fatal(err)
	}
	n, err := st.PruneProxies(func(int64, []byte, bool) (int64, int64) { return 101, 70 })
	if err != nil || n != 1 {
		t.Fatalf("cleanup after upgrade: %d, %v", n, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got, err := reopened.ProxyAutoDelete(); err != nil || got != rule {
		t.Fatalf("settings after restart: %+v, %v", got, err)
	}
	ps, err := reopened.ListProviders()
	if err != nil || len(ps) != 1 || !ps[0].ProxyPoolBlocked || len(ps[0].ProxyIDs) != 0 {
		t.Fatalf("provider after restart: %+v, %v", ps, err)
	}
	replacement := Proxy{Name: "new", Scheme: "http", Host: "localhost", URLEncrypted: []byte{2}, Enabled: true}
	if err := reopened.CreateProxy(&replacement); err != nil || replacement.ID <= 17 {
		t.Fatalf("replacement ID after restart: %d, %v", replacement.ID, err)
	}
}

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
	for _, q := range []string{"ALTER TABLE models DROP COLUMN cache_read_price", "ALTER TABLE models DROP COLUMN cache_write_price", "ALTER TABLE endpoint_keys DROP COLUMN key_encrypted", "ALTER TABLE providers DROP COLUMN max_inflight", "ALTER TABLE providers DROP COLUMN proxy_ids", "ALTER TABLE proxies DROP COLUMN skip_tls_verify", "ALTER TABLE combo_steps DROP COLUMN key_policy", "ALTER TABLE combo_steps DROP COLUMN tier"} {
		if _, err = s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// Released binaries created these older shapes without a version marker.
	if _, err = s.db.Exec("PRAGMA user_version=0"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	old, err := s.ListProviderModels(p.ID)
	if err != nil || len(old) != 1 || old[0].CacheReadPrice != nil || old[0].CacheWritePrice != nil {
		t.Fatalf("migrated cache prices: %+v, %v", old, err)
	}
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
	// scheme-CHECK upgrade: force the pre-socks4 table shape, then reopen.
	// SQLite cannot ALTER a CHECK, so migrate must rebuild the table and
	// preserve rows.
	oldShape := `DROP TABLE proxies`
	if _, err = s.db.Exec(oldShape); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`CREATE TABLE proxies (
		id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE,
		scheme TEXT NOT NULL CHECK(scheme IN ('http','https','socks5','socks5h')),
		host TEXT NOT NULL,
		url_encrypted BLOB NOT NULL,
		skip_tls_verify INTEGER NOT NULL DEFAULT 0,
		enabled INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`INSERT INTO proxies(name,scheme,host,url_encrypted,skip_tls_verify,enabled,created_at)
		VALUES('legacy','socks5','127.0.0.1:1080',X'00',0,1,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("PRAGMA user_version=0"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pxs, err = s.ListProxies()
	if err != nil || len(pxs) != 1 || pxs[0].Name != "legacy" || pxs[0].Scheme != "socks5" {
		t.Fatalf("CHECK rebuild lost rows: %+v %v", pxs, err)
	}
	s4 := Proxy{Name: "s4", Scheme: "socks4", Host: "10.0.0.1:1080", URLEncrypted: []byte("socks4://10.0.0.1:1080"), Enabled: true}
	if err = s.CreateProxy(&s4); err != nil {
		t.Fatalf("socks4 insert must pass the upgraded CHECK: %v", err)
	}
	s4a := Proxy{Name: "s4a", Scheme: "socks4a", Host: "10.0.0.2:1080", URLEncrypted: []byte("socks4a://10.0.0.2:1080"), Enabled: true}
	if err = s.CreateProxy(&s4a); err != nil {
		t.Fatalf("socks4a insert must pass the upgraded CHECK: %v", err)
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

func TestMigrationRollbackAndFutureVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// A legacy row with a broken FK fails validation after the schema changes.
	if _, err := db.Exec(`CREATE TABLE legacy (provider INTEGER REFERENCES providers(id));
		INSERT INTO legacy VALUES (17)`); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "foreign_key_check") {
		t.Fatalf("expected integrity error, got %v", err)
	}
	var version, created int
	if err := db.QueryRow(`SELECT user_version, EXISTS(SELECT 1 FROM sqlite_schema WHERE name='combos') FROM pragma_user_version`).Scan(&version, &created); err != nil || version != 0 || created != 0 {
		t.Fatalf("failed migration persisted changes: version=%d combos=%d err=%v", version, created, err)
	}
	if _, err := db.Exec("DELETE FROM legacy"); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var foreignKeys int
	if err := s.db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatalf("foreign_keys=%d after migration: %v", foreignKeys, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != len(migrations) {
		t.Fatalf("retry schema version=%d err=%v", version, err)
	}
	if _, err := db.Exec("PRAGMA user_version=9999"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "unsupported database schema version 9999") {
		t.Fatalf("expected future version error, got %v", err)
	}
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 9999 {
		t.Fatalf("future schema version=%d err=%v", version, err)
	}
}

func TestLegacyModelAliasKeepsComboStep(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aliases.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`
		CREATE TABLE providers (id INTEGER PRIMARY KEY);
		INSERT INTO providers VALUES (1);
		CREATE TABLE models (id INTEGER PRIMARY KEY, provider_id, public_name, upstream_name, enabled, source, input_price, output_price, context_window, created_at);
		INSERT INTO models VALUES (10,1,'first','upstream',1,'manual',0,0,0,0), (11,1,'alias','upstream',1,'manual',0,0,0,0);
		CREATE TABLE combinations (id INTEGER PRIMARY KEY, name, serves, strategy, max_attempts, timeout_ms, sticky_ttl_s, enabled, created_at);
		INSERT INTO combinations VALUES (1,'combo','public','failover',3,1000,600,1,0);
		CREATE TABLE combination_members (combination_id, model_id, position, weight);
		INSERT INTO combination_members VALUES (1,11,0,2)`)
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	combos, err := s.ListCombos()
	if err != nil || len(combos) != 1 || len(combos[0].Steps) != 1 || combos[0].Steps[0].ModelID != 10 {
		t.Fatalf("expected route to kept model: combos=%+v err=%v", combos, err)
	}
}
