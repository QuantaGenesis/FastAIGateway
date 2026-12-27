// Package store is the SQLite persistence layer. The database is read at
// boot to build the routing snapshot and written only by admin mutations and
// the usage flusher — never on the proxy hot path.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // single writer connection is enough; avoids SQLITE_BUSY entirely
	db.SetConnMaxLifetime(0)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Released databases up through v1.0.3 have user_version 0. Append new
// migrations here in order. Each index + 1 is the resulting schema version.
var migrations = []func(*sql.Tx) error{migrateLegacySchema, migrateUsageCacheTokens, migrateProxyAutoDelete, migrateModelIDs, migrateModelLimits, migrateModelInputs}

func migrateModelInputs(tx *sql.Tx) error {
	for _, column := range []string{"text_input", "image_input"} {
		has, err := tableHasColumn(tx, "models", column)
		if err != nil {
			return err
		}
		if !has {
			if _, err := tx.Exec("ALTER TABLE models ADD COLUMN " + column + " INTEGER NOT NULL DEFAULT 0"); err != nil {
				return err
			}
		}
	}
	_, err := tx.Exec(`DROP TRIGGER IF EXISTS reset_provider_limits;
		CREATE TRIGGER IF NOT EXISTS reset_provider_metadata
		AFTER UPDATE OF base_url, protocol ON providers
		WHEN OLD.base_url <> NEW.base_url OR OLD.protocol <> NEW.protocol
		BEGIN
			UPDATE models SET provider_context_window=0, provider_max_output_tokens=0,
				text_input=0, image_input=0 WHERE provider_id=NEW.id;
		END`)
	return err
}

func migrateModelLimits(tx *sql.Tx) error {
	// Existing context_window values were set by admins. Keep them as
	// overrides and store the provider's latest report independently.
	for _, column := range []string{"max_output_tokens", "provider_context_window", "provider_max_output_tokens"} {
		has, err := tableHasColumn(tx, "models", column)
		if err != nil {
			return err
		}
		if !has {
			if _, err := tx.Exec("ALTER TABLE models ADD COLUMN " + column + " INTEGER NOT NULL DEFAULT 0"); err != nil {
				return err
			}
		}
	}
	// A replacement deployment can serve the same model IDs at different limits.
	_, err := tx.Exec(`CREATE TRIGGER IF NOT EXISTS reset_provider_limits
		AFTER UPDATE OF base_url, protocol ON providers
		WHEN OLD.base_url <> NEW.base_url OR OLD.protocol <> NEW.protocol
		BEGIN
			UPDATE models SET provider_context_window=0, provider_max_output_tokens=0
			WHERE provider_id=NEW.id;
		END`)
	return err
}

func migrateModelIDs(tx *sql.Tx) error {
	// A removed model's ID can still be in usage buckets or an open editor.
	// Index the child key so pruning a catalog doesn't scan every combo per deletion.
	_, err := tx.Exec(`CREATE INDEX IF NOT EXISTS combo_steps_model_id ON combo_steps(model_id);
		CREATE TABLE IF NOT EXISTS model_sequence (id INTEGER PRIMARY KEY CHECK(id=1), last_id INTEGER NOT NULL);
		INSERT INTO model_sequence VALUES(1, (SELECT MAX(id) FROM (
			SELECT 0 id UNION ALL SELECT MAX(id) FROM models UNION ALL SELECT MAX(model_id) FROM usage_minutes)))
		ON CONFLICT(id) DO UPDATE SET last_id=MAX(last_id,excluded.last_id)`)
	return err
}

func migrateProxyAutoDelete(tx *sql.Tx) error {
	has, err := tableHasColumn(tx, "providers", "proxy_pool_blocked")
	if err != nil {
		return err
	}
	if !has {
		if _, err := tx.Exec("ALTER TABLE providers ADD COLUMN proxy_pool_blocked INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`CREATE TABLE IF NOT EXISTS proxy_auto_delete (
		id INTEGER PRIMARY KEY CHECK(id=1), enabled INTEGER NOT NULL DEFAULT 0,
		min_success_percent INTEGER NOT NULL DEFAULT 60 CHECK(min_success_percent BETWEEN 0 AND 100));
		INSERT OR IGNORE INTO proxy_auto_delete(id) VALUES(1);
		CREATE TABLE IF NOT EXISTS proxy_sequence (id INTEGER PRIMARY KEY CHECK(id=1), last_id INTEGER NOT NULL);
		INSERT INTO proxy_sequence VALUES(1,(SELECT COALESCE(MAX(id),0) FROM proxies))
		ON CONFLICT(id) DO UPDATE SET last_id=MAX(last_id,excluded.last_id)`)
	return err
}

func migrateUsageCacheTokens(tx *sql.Tx) error {
	for _, column := range []string{"cache_read_tokens", "cache_write_tokens"} {
		has, err := tableHasColumn(tx, "usage_minutes", column)
		if err != nil {
			return err
		}
		if !has {
			if _, err := tx.Exec("ALTER TABLE usage_minutes ADD COLUMN " + column + " INTEGER NOT NULL DEFAULT 0"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) migrate() error {
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Legacy table rebuilds need foreign keys disabled before BEGIN. Keep
	// the pragma and transaction on this connection until enforcement resumes.
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < 0 || version > len(migrations) {
		return fmt.Errorf("unsupported database schema version %d (this binary supports up to %d)", version, len(migrations))
	}
	if version < len(migrations) {
		for i := version; i < len(migrations); i++ {
			if err := migrations[i](tx); err != nil {
				return fmt.Errorf("migrate to schema %d: %w", i+1, err)
			}
		}
		var table string
		err := tx.QueryRow(`SELECT "table" FROM pragma_foreign_key_check LIMIT 1`).Scan(&table)
		if err == nil {
			return fmt.Errorf("migration failed foreign_key_check in %s", table)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", len(migrations))); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "PRAGMA foreign_keys=ON")
	return err
}

func migrateLegacySchema(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS providers (
			id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, base_url TEXT NOT NULL,
			protocol TEXT NOT NULL DEFAULT 'openai' CHECK(protocol IN ('openai','anthropic')),
			auth_header TEXT NOT NULL DEFAULT '', extra_headers TEXT NOT NULL DEFAULT '{}',
			enabled INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS provider_keys (
			id INTEGER PRIMARY KEY, provider_id INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
			name TEXT NOT NULL DEFAULT '', key_encrypted BLOB NOT NULL,
			weight INTEGER NOT NULL DEFAULT 1, rpm_limit INTEGER NOT NULL DEFAULT 0, tpm_limit INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active','disabled')),
			disabled_reason TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS models (
			id INTEGER PRIMARY KEY,
			provider_id INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
			name TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1,
			source TEXT NOT NULL DEFAULT 'manual' CHECK(source IN ('manual','fetched')),
			input_price REAL NOT NULL DEFAULT 0, output_price REAL NOT NULL DEFAULT 0,
			context_window INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL,
			UNIQUE(provider_id, name))`,
		`CREATE TABLE IF NOT EXISTS combos (
			id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, serves TEXT NOT NULL,
			strategy TEXT NOT NULL CHECK(strategy IN ('failover','fill_first','round_robin','weighted','random','least_used','latency','cost','sticky')),
			max_attempts INTEGER NOT NULL DEFAULT 3, timeout_ms INTEGER NOT NULL DEFAULT 300000,
			sticky_ttl_s INTEGER NOT NULL DEFAULT 600, enabled INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS combo_steps (
			id INTEGER PRIMARY KEY, combo_id INTEGER NOT NULL REFERENCES combos(id) ON DELETE CASCADE,
			provider_id INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
			model_id INTEGER NOT NULL REFERENCES models(id) ON DELETE CASCADE,
			key_ids TEXT NOT NULL DEFAULT '[]',
			position INTEGER NOT NULL DEFAULT 0, weight INTEGER NOT NULL DEFAULT 1,
			UNIQUE(combo_id, position))`,
		`CREATE TABLE IF NOT EXISTS endpoint_keys (
			id INTEGER PRIMARY KEY, name TEXT NOT NULL, key_hash TEXT NOT NULL UNIQUE,
			key_prefix TEXT NOT NULL, rpm_limit INTEGER NOT NULL DEFAULT 0, tpm_limit INTEGER NOT NULL DEFAULT 0,
			quota_tokens INTEGER NOT NULL DEFAULT 0, allowed_models TEXT NOT NULL DEFAULT '[]',
			default_combo_id INTEGER NOT NULL DEFAULT 0, enabled INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS proxies (
			id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE,
			scheme TEXT NOT NULL CHECK(scheme IN ('http','https','socks5','socks5h','socks4','socks4a')),
			host TEXT NOT NULL,
			url_encrypted BLOB NOT NULL,
			skip_tls_verify INTEGER NOT NULL DEFAULT 0,
			enabled INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS usage_minutes (
			minute INTEGER NOT NULL, endpoint_key_id INTEGER NOT NULL, combo_id INTEGER NOT NULL,
			model_id INTEGER NOT NULL, requests INTEGER NOT NULL, errors INTEGER NOT NULL,
			input_tokens INTEGER NOT NULL, output_tokens INTEGER NOT NULL, cost REAL NOT NULL,
			PRIMARY KEY (minute, endpoint_key_id, combo_id, model_id))`,
		`CREATE TABLE IF NOT EXISTS archived_tokens (endpoint_key_id INTEGER PRIMARY KEY, tokens INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS admin (
			id INTEGER PRIMARY KEY CHECK(id=1), password_hash TEXT NOT NULL)`,
	}
	for _, q := range stmts {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	// v1 endpoint_keys/usage_minutes used combination-flavored column names.
	if has, err := tableHasColumn(tx, "endpoint_keys", "default_combination_id"); err != nil {
		return err
	} else if has {
		if _, err := tx.Exec(`ALTER TABLE endpoint_keys RENAME COLUMN default_combination_id TO default_combo_id`); err != nil {
			return err
		}
	}
	if has, err := tableHasColumn(tx, "usage_minutes", "combination_id"); err != nil {
		return err
	} else if has {
		if _, err := tx.Exec(`ALTER TABLE usage_minutes RENAME COLUMN combination_id TO combo_id`); err != nil {
			return err
		}
	}
	if err := repairComboStepsFK(tx); err != nil {
		return err
	}
	if err := migrateV1(tx); err != nil {
		return err
	}
	for _, col := range []struct{ table, name, definition string }{
		{"models", "cache_read_price", "REAL CHECK(cache_read_price >= 0)"},
		{"models", "cache_write_price", "REAL CHECK(cache_write_price >= 0)"},
		{"providers", "max_inflight", "INTEGER NOT NULL DEFAULT 0"},
		{"providers", "proxy_ids", "TEXT NOT NULL DEFAULT '[]'"},
		{"proxies", "skip_tls_verify", "INTEGER NOT NULL DEFAULT 0"},
		{"combo_steps", "key_policy", "TEXT NOT NULL DEFAULT 'weighted'"},
		{"combo_steps", "tier", "INTEGER NOT NULL DEFAULT 0"},
		{"endpoint_keys", "key_encrypted", "BLOB"},
	} {
		has, err := tableHasColumn(tx, col.table, col.name)
		if err != nil {
			return err
		}
		if !has {
			if _, err = tx.Exec("ALTER TABLE " + col.table + " ADD COLUMN " + col.name + " " + col.definition); err != nil {
				return err
			}
		}
	}
	if err := upgradeProxiesSchemes(tx); err != nil {
		return err
	}
	// Retired endpoint IDs can still appear in usage and quota buckets.
	// Allocate new IDs monotonically, including when the highest row is deleted.
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS endpoint_sequence (id INTEGER PRIMARY KEY CHECK(id=1), last_id INTEGER NOT NULL)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO endpoint_sequence SELECT 1,MAX(id) FROM (SELECT 0 id UNION ALL SELECT MAX(id) FROM endpoint_keys UNION ALL SELECT MAX(endpoint_key_id) FROM archived_tokens UNION ALL SELECT MAX(endpoint_key_id) FROM usage_minutes)`); err != nil {
		return err
	}
	return nil
}

// upgradeProxiesSchemes rebuilds the proxies table when its scheme CHECK
// predates socks4/socks4a support. SQLite cannot ALTER a CHECK constraint,
// so the table is copied, dropped, and renamed (the repairComboStepsFK
// pattern). No-op on fresh databases, where the CREATE above already uses
// the new CHECK.
func upgradeProxiesSchemes(tx *sql.Tx) error {
	var sqlText string
	err := tx.QueryRow(`SELECT sql FROM sqlite_master WHERE type='table' AND name='proxies'`).Scan(&sqlText)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.Contains(sqlText, "socks4") {
		return nil
	}
	if _, err := tx.Exec(`CREATE TABLE proxies_schemes (
			id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE,
			scheme TEXT NOT NULL CHECK(scheme IN ('http','https','socks5','socks5h','socks4','socks4a')),
			host TEXT NOT NULL,
			url_encrypted BLOB NOT NULL,
			skip_tls_verify INTEGER NOT NULL DEFAULT 0,
			enabled INTEGER NOT NULL DEFAULT 1, created_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO proxies_schemes(id,name,scheme,host,url_encrypted,skip_tls_verify,enabled,created_at)
			SELECT id,name,scheme,host,url_encrypted,skip_tls_verify,enabled,created_at FROM proxies`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE proxies`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE proxies_schemes RENAME TO proxies`); err != nil {
		return err
	}
	return nil
}

// migrateV1 upgrades a v1 database (models with public_name, combinations +
// combination_members) to the v2 catalog/step model.
//
// Foreign keys are OFF during the rewrite: SQLite rewrites REFERENCES
// clauses when a live table is renamed, which would leave dangling targets.
// Renames of live tables are avoided entirely (side tables are created,
// filled, then swapped by drop+create), and the result is validated with
// foreign_key_check after. No-ops on a fresh or already-migrated database.
func migrateV1(tx *sql.Tx) error {
	hasV1Models, err := tableHasColumn(tx, "models", "public_name")
	if err != nil {
		return err
	}
	var hasV1Combos bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='combinations')`).Scan(&hasV1Combos); err != nil {
		return err
	}
	if !hasV1Models && !hasV1Combos {
		return nil
	}
	if hasV1Combos {
		// Copy rows into the v2 combos table (created empty by the v2
		// schema on first boot). The v1 CHECK's 7 strategies are a subset
		// of the 9 allowed now, so values pass the new constraint as-is.
		if _, err := tx.Exec(`INSERT INTO combos(id, name, serves, strategy, max_attempts, timeout_ms, sticky_ttl_s, enabled, created_at)
				SELECT id, name, serves, strategy, max_attempts, timeout_ms, sticky_ttl_s, enabled, created_at FROM combinations`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO combo_steps(combo_id, provider_id, model_id, key_ids, position, weight)
				SELECT cm.combination_id, m.provider_id, cm.model_id, '[]', cm.position, cm.weight
				FROM combination_members cm LEFT JOIN models m ON m.id = cm.model_id`); err != nil {
			return err
		}
		if _, err := tx.Exec(`DROP TABLE combination_members`); err != nil {
			return err
		}
		if _, err := tx.Exec(`DROP TABLE combinations`); err != nil {
			return err
		}
	}
	if hasV1Models {
		// models: one catalog row per (provider, upstream_name). The v1
		// schema allowed the same upstream name under different public
		// aliases on one provider; those merge into one row and usage
		// rows are remapped to the kept id (the MIN id of each group).
		if _, err := tx.Exec(`CREATE TABLE models_v2 (
				id INTEGER PRIMARY KEY,
				provider_id INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
				name TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1,
				source TEXT NOT NULL DEFAULT 'manual' CHECK(source IN ('manual','fetched')),
				input_price REAL NOT NULL DEFAULT 0, output_price REAL NOT NULL DEFAULT 0,
				context_window INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL,
				UNIQUE(provider_id, name))`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO models_v2(id, provider_id, name, enabled, source, input_price, output_price, context_window, created_at)
				SELECT (SELECT MIN(m2.id) FROM models m2 WHERE m2.provider_id = m.provider_id AND m2.upstream_name = m.upstream_name),
				       provider_id, upstream_name, MAX(enabled), source,
				       MAX(input_price), MAX(output_price), MAX(context_window), MIN(created_at)
				FROM models m GROUP BY provider_id, upstream_name`); err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT id, provider_id, upstream_name FROM models`)
		if err != nil {
			return err
		}
		type old struct {
			id, pid int64
			name    string
		}
		var olds []old
		for rows.Next() {
			var o old
			if err := rows.Scan(&o.id, &o.pid, &o.name); err != nil {
				rows.Close()
				return err
			}
			olds = append(olds, o)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		keep := map[int64]int64{} // old id -> kept id
		for _, o := range olds {
			var k int64
			if err := tx.QueryRow(`SELECT id FROM models_v2 WHERE provider_id=? AND name=?`, o.pid, o.name).Scan(&k); err != nil {
				return err
			}
			keep[o.id] = k
		}
		for oldID, newID := range keep {
			if oldID == newID {
				continue
			}
			// Route steps can refer to any public alias of the kept model.
			if _, err := tx.Exec(`UPDATE combo_steps SET model_id=? WHERE model_id=?`, newID, oldID); err != nil {
				return err
			}
			// merge the alias' usage into the kept row (upsert, since
			// both can share the same minute/endpoint/combo group), then
			// drop the alias' rows
			if _, err := tx.Exec(`INSERT INTO usage_minutes(minute, endpoint_key_id, combo_id, model_id, requests, errors, input_tokens, output_tokens, cost)
					SELECT minute, endpoint_key_id, combo_id, ?, requests, errors, input_tokens, output_tokens, cost
					FROM usage_minutes WHERE model_id=?
					ON CONFLICT(minute, endpoint_key_id, combo_id, model_id) DO UPDATE SET
					requests=requests+excluded.requests, errors=errors+excluded.errors,
					input_tokens=input_tokens+excluded.input_tokens, output_tokens=output_tokens+excluded.output_tokens,
					cost=cost+excluded.cost`, newID, oldID); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM usage_minutes WHERE model_id=?`, oldID); err != nil {
				return err
			}
		}
		// swap: drop the v1 table, create the v2 table at its name.
		// combo_steps keeps
		// referencing "models", which now resolves to the v2 table.
		if _, err := tx.Exec(`DROP TABLE models`); err != nil {
			return err
		}
		if _, err := tx.Exec(`CREATE TABLE models (
				id INTEGER PRIMARY KEY,
				provider_id INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
				name TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1,
				source TEXT NOT NULL DEFAULT 'manual' CHECK(source IN ('manual','fetched')),
				input_price REAL NOT NULL DEFAULT 0, output_price REAL NOT NULL DEFAULT 0,
				context_window INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL,
				UNIQUE(provider_id, name))`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO models SELECT * FROM models_v2`); err != nil {
			return err
		}
		if _, err := tx.Exec(`DROP TABLE models_v2`); err != nil {
			return err
		}
	}
	return nil
}

// repairComboStepsFK rebuilds combo_steps when a broken earlier migration
// left its model_id FK pointing at a dropped table (models_v1). Safe to run
// on every boot: it only acts when the dangling reference is detected.
func repairComboStepsFK(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT "table" FROM pragma_foreign_key_list('combo_steps')`)
	if err != nil {
		return err
	}
	var targets []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return err
		}
		targets = append(targets, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	dangling := false
	for _, t := range targets {
		var one int
		if err := tx.QueryRow(`SELECT 1 FROM sqlite_master WHERE type='table' AND name=?`, t).Scan(&one); err != nil {
			if err == sql.ErrNoRows {
				dangling = true
			} else {
				return err
			}
		}
	}
	if !dangling {
		return nil
	}
	if _, err := tx.Exec(`CREATE TABLE combo_steps_fix (
			id INTEGER PRIMARY KEY, combo_id INTEGER NOT NULL REFERENCES combos(id) ON DELETE CASCADE,
			provider_id INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
			model_id INTEGER NOT NULL REFERENCES models(id) ON DELETE CASCADE,
			key_ids TEXT NOT NULL DEFAULT '[]',
			position INTEGER NOT NULL DEFAULT 0, weight INTEGER NOT NULL DEFAULT 1,
			UNIQUE(combo_id, position))`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO combo_steps_fix SELECT id, combo_id, provider_id, model_id, key_ids, position, weight FROM combo_steps`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE combo_steps`); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE TABLE combo_steps (
			id INTEGER PRIMARY KEY, combo_id INTEGER NOT NULL REFERENCES combos(id) ON DELETE CASCADE,
			provider_id INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
			model_id INTEGER NOT NULL REFERENCES models(id) ON DELETE CASCADE,
			key_ids TEXT NOT NULL DEFAULT '[]',
			position INTEGER NOT NULL DEFAULT 0, weight INTEGER NOT NULL DEFAULT 1,
			UNIQUE(combo_id, position))`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO combo_steps SELECT id, combo_id, provider_id, model_id, key_ids, position, weight FROM combo_steps_fix`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DROP TABLE combo_steps_fix`); err != nil {
		return err
	}
	return nil
}

func tableHasColumn(tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.Query(`SELECT 1 FROM pragma_table_info(?) WHERE name=?`, table, column)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	return rows.Next(), rows.Err()
}

var ErrNotFound = errors.New("not found")

func now() int64 { return time.Now().Unix() }

// ---- row types ----

type Provider struct {
	MaxInflight      int               `json:"max_inflight"`
	ID               int64             `json:"id"`
	Name             string            `json:"name"`
	BaseURL          string            `json:"base_url"`
	Protocol         string            `json:"protocol"`
	AuthHeader       string            `json:"auth_header"`
	ExtraHeaders     map[string]string `json:"extra_headers"`
	ProxyIDs         []int64           `json:"proxy_ids"`                    // ordered egress proxy pool
	ProxyPoolBlocked bool              `json:"proxy_pool_blocked,omitempty"` // auto-deletion emptied the pool
	Enabled          bool              `json:"enabled"`
	CreatedAt        int64             `json:"created_at"`
}

// Proxy is one egress proxy. URLEncrypted holds the full URL (including any
// credentials) sealed with the master key; Scheme and Host are non-secret
// denormalized copies for list views, so the secret never needs decrypting
// outside the snapshot build. SkipTLSVerify is the curl -k equivalent: for
// proxies that intercept TLS and re-present the target's hostname with
// their own certificate.
type Proxy struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Scheme        string `json:"scheme"`
	Host          string `json:"host"`
	URLEncrypted  []byte `json:"-"` // never serialized
	SkipTLSVerify bool   `json:"skip_tls_verify"`
	Enabled       bool   `json:"enabled"`
	CreatedAt     int64  `json:"created_at"`
}

type ProviderKey struct {
	ID         int64  `json:"id"`
	ProviderID int64  `json:"provider_id"`
	Name       string `json:"name"`
	// KeyEncrypted never leaves the store package; JSON view has Name/weight/limits only.
	Weight         int    `json:"weight"`
	RPMLimit       int    `json:"rpm_limit"`
	TPMLimit       int    `json:"tpm_limit"`
	Status         string `json:"status"`
	DisabledReason string `json:"disabled_reason"`
	CreatedAt      int64  `json:"created_at"`
}

// Model is a provider catalog entry: the name the PROVIDER expects. The
// client-visible name lives on combos.serves.
type Model struct {
	ID              int64    `json:"id"`
	ProviderID      int64    `json:"provider_id"`
	Name            string   `json:"name"`
	Enabled         bool     `json:"enabled"`
	Source          string   `json:"source"`
	InputPrice      float64  `json:"input_price"`
	OutputPrice     float64  `json:"output_price"`
	CacheReadPrice  *float64 `json:"cache_read_price"`
	CacheWritePrice *float64 `json:"cache_write_price"`
	// Zero follows the provider independently for each limit.
	ContextWindow   int `json:"context_window"`
	MaxOutputTokens int `json:"max_output_tokens"`
	ModelMetadata
	CreatedAt int64 `json:"created_at"`
}

// ModelMetadata holds only information reported by a provider. A missing
// modality is not evidence that a combo can accept that type of input.
type ModelMetadata struct {
	ProviderLimits ModelLimits `json:"provider_limits"`
	TextInput      bool        `json:"text_input"`
	ImageInput     bool        `json:"image_input"`
}

// ModelLimits uses zero for an unknown limit. It is never a default token cap.
type ModelLimits struct {
	ContextWindow   int `json:"context_window"`
	MaxOutputTokens int `json:"max_output_tokens"`
}

func (m Model) Limits() ModelLimits {
	limits := m.ProviderLimits
	if m.ContextWindow > 0 {
		limits.ContextWindow = m.ContextWindow
	}
	if m.MaxOutputTokens > 0 {
		limits.MaxOutputTokens = m.MaxOutputTokens
	}
	if limits.ContextWindow > 0 {
		limits.MaxOutputTokens = min(limits.MaxOutputTokens, limits.ContextWindow)
	}
	return limits
}

type Combo struct {
	ID          int64       `json:"id"`
	Name        string      `json:"name"`
	Serves      string      `json:"serves"`
	Strategy    string      `json:"strategy"`
	MaxAttempts int         `json:"max_attempts"`
	TimeoutMS   int         `json:"timeout_ms"`
	StickyTTL   int         `json:"sticky_ttl_s"`
	Enabled     bool        `json:"enabled"`
	CreatedAt   int64       `json:"created_at"`
	Steps       []ComboStep `json:"steps"`
}

// ComboStep selects a provider, one of its models, and an optional subset of
// its keys. KeyIDs is nil/empty = all of the provider's keys.
type ComboStep struct {
	KeyPolicy  string  `json:"key_policy"`
	Tier       int     `json:"tier"`
	ID         int64   `json:"id"`
	ComboID    int64   `json:"combo_id"`
	ProviderID int64   `json:"provider_id"`
	ModelID    int64   `json:"model_id"`
	KeyIDs     []int64 `json:"key_ids"`
	Position   int     `json:"position"`
	Weight     int     `json:"weight"`
}

type EndpointKey struct {
	ID             int64    `json:"id"`
	Name           string   `json:"name"`
	KeyHash        string   `json:"-"`
	KeyEncrypted   []byte   `json:"-"` // Set on creation. ListEndpointKeys reads only CanCopy.
	KeyPrefix      string   `json:"key_prefix"`
	CanCopy        bool     `json:"can_copy"`
	RPMLimit       int      `json:"rpm_limit"`
	TPMLimit       int      `json:"tpm_limit"`
	QuotaTokens    int64    `json:"quota_tokens"`
	AllowedModels  []string `json:"allowed_models"`
	DefaultComboID int64    `json:"default_combo_id"`
	Enabled        bool     `json:"enabled"`
	CreatedAt      int64    `json:"created_at"`
}

type UsageMinute struct {
	Minute           int64
	EndpointID       int64
	ComboID          int64
	ModelID          int64
	Requests         int64
	Errors           int64
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	Cost             float64
}
