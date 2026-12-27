package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

func (s *Store) tx(fn func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ---- admin ----

// ReplaceAdminPasswordHash opens an existing database without running the
// gateway's startup migrations. Only the installed admin account is updated.
func ReplaceAdminPasswordHash(path, hash string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	// A Windows drive letter also needs a leading slash in a file URI.
	uri := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(abs), "/"), RawQuery: "mode=rw&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer db.Close()
	result, err := db.Exec("UPDATE admin SET password_hash=? WHERE id=1", hash)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return fmt.Errorf("expected one existing admin account, found %d", n)
	}
	return err
}

func (s *Store) GetAdminPasswordHash() (string, error) {
	var h string
	err := s.db.QueryRow(`SELECT password_hash FROM admin WHERE id=1`).Scan(&h)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return h, err
}

func (s *Store) SetAdminPasswordHash(hash string) error {
	_, err := s.db.Exec(`INSERT INTO admin(id,password_hash) VALUES(1,?)
		ON CONFLICT(id) DO UPDATE SET password_hash=excluded.password_hash`, hash)
	return err
}

// ---- providers ----

func (s *Store) ListProviders() ([]Provider, error) {
	rows, err := s.db.Query(`SELECT id,name,base_url,protocol,auth_header,extra_headers,enabled,created_at,max_inflight,proxy_ids,proxy_pool_blocked FROM providers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Provider{}
	for rows.Next() {
		var p Provider
		var hdrs, proxyIDs string
		if err := rows.Scan(&p.ID, &p.Name, &p.BaseURL, &p.Protocol, &p.AuthHeader, &hdrs, &p.Enabled, &p.CreatedAt, &p.MaxInflight, &proxyIDs, &p.ProxyPoolBlocked); err != nil {
			return nil, err
		}
		p.ExtraHeaders = decodeHeaders(hdrs)
		p.ProxyIDs = decodeIDList(proxyIDs)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) CreateProvider(p *Provider) error {
	hdrs, _ := json.Marshal(p.ExtraHeaders)
	pool := encodeIDList(p.ProxyIDs)
	res, err := s.db.Exec(`INSERT INTO providers(name,base_url,protocol,auth_header,extra_headers,enabled,created_at,max_inflight,proxy_ids)
		SELECT ?,?,?,?,?,?,?,?,? WHERE NOT EXISTS (SELECT value FROM json_each(?) EXCEPT SELECT id FROM proxies)`,
		p.Name, p.BaseURL, p.Protocol, p.AuthHeader, string(hdrs), p.Enabled, now(), p.MaxInflight, pool, pool)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrProxyUnavailable
	}
	p.ID, _ = res.LastInsertId()
	p.CreatedAt = now()
	p.ProxyPoolBlocked = false
	return nil
}

func (s *Store) UpdateProvider(p *Provider) error {
	hdrs, _ := json.Marshal(p.ExtraHeaders)
	pool := encodeIDList(p.ProxyIDs)
	err := s.db.QueryRow(`UPDATE providers SET name=?,base_url=?,protocol=?,auth_header=?,extra_headers=?,enabled=?,max_inflight=?,proxy_ids=?,
		proxy_pool_blocked=CASE WHEN ?='[]' THEN proxy_pool_blocked ELSE 0 END
		WHERE id=? AND NOT EXISTS (SELECT value FROM json_each(?) EXCEPT SELECT id FROM proxies)
		RETURNING proxy_pool_blocked`,
		p.Name, p.BaseURL, p.Protocol, p.AuthHeader, string(hdrs), p.Enabled, p.MaxInflight, pool, pool, p.ID, pool).Scan(&p.ProxyPoolBlocked)
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var exists bool
	if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM providers WHERE id=?)", p.ID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return ErrProxyUnavailable
	}
	return ErrNotFound
}

func (s *Store) DeleteProvider(id int64) error {
	res, err := s.db.Exec(`DELETE FROM providers WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

var ErrProxyUnavailable = errors.New("a selected proxy was removed or disabled")

// AddProviderProxies appends to the current pool in the submitted order.
// Concurrent additions and retries preserve existing assignments and settings.
func (s *Store) AddProviderProxies(id int64, ids []int64) error {
	return s.tx(func(tx *sql.Tx) error {
		var raw string
		err := tx.QueryRow("SELECT proxy_ids FROM providers WHERE id=?", id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		pool := decodeIDList(raw)
		seen := make(map[int64]bool, len(pool))
		for _, pid := range pool {
			seen[pid] = true
		}
		original := len(pool)
		for _, pid := range ids {
			if !seen[pid] {
				pool = append(pool, pid)
				seen[pid] = true
			}
		}
		if len(pool) == original {
			return nil
		}
		var unavailable bool
		err = tx.QueryRow(`SELECT EXISTS (
			SELECT value FROM json_each(?) EXCEPT SELECT id FROM proxies WHERE enabled=1
		)`, encodeIDList(pool[original:])).Scan(&unavailable)
		if err != nil {
			return err
		}
		if unavailable {
			return ErrProxyUnavailable
		}
		_, err = tx.Exec("UPDATE providers SET proxy_ids=?,proxy_pool_blocked=0 WHERE id=?", encodeIDList(pool), id)
		return err
	})
}

func (s *Store) ClearProviderProxies(id int64) error {
	res, err := s.db.Exec("UPDATE providers SET proxy_ids='[]',proxy_pool_blocked=0 WHERE id=?", id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// ---- provider keys ----

// KeyEntry is one pre-encrypted upstream key to insert.
type KeyEntry struct {
	Name   string
	Enc    []byte
	Weight int
	RPM    int
	TPM    int
}

// CreateProviderKeys bulk-inserts keys; encryption happens in the caller
// (admin layer owns the Cipher), keys arrive here pre-encrypted.
func (s *Store) CreateProviderKeys(providerID int64, entries []KeyEntry) ([]int64, error) {
	ids := make([]int64, 0, len(entries))
	err := s.tx(func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(`INSERT INTO provider_keys(provider_id,name,key_encrypted,weight,rpm_limit,tpm_limit,created_at)
			VALUES(?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, e := range entries {
			res, err := stmt.Exec(providerID, e.Name, e.Enc, e.Weight, e.RPM, e.TPM, now())
			if err != nil {
				return err
			}
			id, _ := res.LastInsertId()
			ids = append(ids, id)
		}
		return nil
	})
	return ids, err
}

func (s *Store) ListProviderKeys(providerID int64) ([]ProviderKey, error) {
	rows, err := s.db.Query(`SELECT id,provider_id,name,key_encrypted,weight,rpm_limit,tpm_limit,status,disabled_reason,created_at
		FROM provider_keys WHERE provider_id=? ORDER BY id`, providerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProviderKey{}
	for rows.Next() {
		var k ProviderKey
		var enc []byte
		if err := rows.Scan(&k.ID, &k.ProviderID, &k.Name, &enc, &k.Weight, &k.RPMLimit, &k.TPMLimit, &k.Status, &k.DisabledReason, &k.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) ListAllProviderKeys() ([]ProviderKey, [][]byte, error) {
	rows, err := s.db.Query(`SELECT id,provider_id,name,key_encrypted,weight,rpm_limit,tpm_limit,status,disabled_reason,created_at
		FROM provider_keys ORDER BY id`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := []ProviderKey{}
	var encs [][]byte
	for rows.Next() {
		var k ProviderKey
		var enc []byte
		if err := rows.Scan(&k.ID, &k.ProviderID, &k.Name, &enc, &k.Weight, &k.RPMLimit, &k.TPMLimit, &k.Status, &k.DisabledReason, &k.CreatedAt); err != nil {
			return nil, nil, err
		}
		out = append(out, k)
		encs = append(encs, enc)
	}
	return out, encs, rows.Err()
}

func (s *Store) UpdateProviderKeyStatus(id int64, status, reason string) error {
	res, err := s.db.Exec(`UPDATE provider_keys SET status=?, disabled_reason=? WHERE id=?`, status, reason, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateProviderKeyLimits(id int64, weight, rpm, tpm int) error {
	res, err := s.db.Exec(`UPDATE provider_keys SET weight=?, rpm_limit=?, tpm_limit=? WHERE id=?`, weight, rpm, tpm, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteProviderKey(id int64) error {
	res, err := s.db.Exec(`DELETE FROM provider_keys WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListAllProviderKeyIDs maps every key id to its provider id (combo
// validation: steps may only pin keys of their own provider).
func (s *Store) ListAllProviderKeyIDs() (map[int64]int64, error) {
	rows, err := s.db.Query(`SELECT id,provider_id FROM provider_keys`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id, pid int64
		if err := rows.Scan(&id, &pid); err != nil {
			return nil, err
		}
		out[id] = pid
	}
	return out, rows.Err()
}

// ---- egress proxies ----

// ProxyConnection loads the settings for a check when the routing snapshot
// has no client for this proxy.
func (s *Store) ProxyConnection(id int64) (encrypted []byte, skipTLS bool, err error) {
	err = s.db.QueryRow("SELECT url_encrypted,skip_tls_verify FROM proxies WHERE id=?", id).Scan(&encrypted, &skipTLS)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return
}

func (s *Store) ListProxies() ([]Proxy, error) {
	rows, err := s.db.Query(`SELECT id,name,scheme,host,url_encrypted,skip_tls_verify,enabled,created_at FROM proxies ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Proxy{}
	for rows.Next() {
		var p Proxy
		if err := rows.Scan(&p.ID, &p.Name, &p.Scheme, &p.Host, &p.URLEncrypted, &p.SkipTLSVerify, &p.Enabled, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) CreateProxy(p *Proxy) error {
	// A stale admin page can still reference the highest ID after auto-deletion.
	created := now()
	var id int64
	err := s.tx(func(tx *sql.Tx) error {
		if err := tx.QueryRow("UPDATE proxy_sequence SET last_id=last_id+1 WHERE id=1 RETURNING last_id").Scan(&id); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO proxies(id,name,scheme,host,url_encrypted,skip_tls_verify,enabled,created_at)
			VALUES(?,?,?,?,?,?,?,?)`, id, p.Name, p.Scheme, p.Host, p.URLEncrypted, p.SkipTLSVerify, p.Enabled, created)
		return err
	})
	if err == nil {
		p.ID, p.CreatedAt = id, created
	}
	return err
}

// UpdateProxy keeps the stored secret when URLEncrypted is nil (an edit that
// omitted the URL), and updates Scheme/Host only together with a new URL.
func (s *Store) UpdateProxy(p *Proxy) error {
	if p.URLEncrypted == nil {
		res, err := s.db.Exec(`UPDATE proxies SET name=?,skip_tls_verify=?,enabled=? WHERE id=?`, p.Name, p.SkipTLSVerify, p.Enabled, p.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	}
	res, err := s.db.Exec(`UPDATE proxies SET name=?,scheme=?,host=?,url_encrypted=?,skip_tls_verify=?,enabled=? WHERE id=?`,
		p.Name, p.Scheme, p.Host, p.URLEncrypted, p.SkipTLSVerify, p.Enabled, p.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteProxy(id int64) error {
	deleted, err := s.DeleteProxiesByIDs([]int64{id})
	if err != nil {
		return err
	}
	if len(deleted) == 0 {
		return ErrNotFound
	}
	return nil
}

// deleteByIDs removes many rows by id in one transaction, chunked to stay
// under SQLite's bound-parameter limit. Returns the number of rows removed;
// callers decide how to report ids that matched nothing.
func (s *Store) deleteByIDs(table string, ids []int64) (int64, error) {
	const chunk = 500
	var total int64
	err := s.tx(func(tx *sql.Tx) error {
		for start := 0; start < len(ids); start += chunk {
			end := min(start+chunk, len(ids))
			part := ids[start:end]
			q := `DELETE FROM ` + table + ` WHERE id IN (` +
				strings.TrimSuffix(strings.Repeat("?,", len(part)), ",") + `)`
			args := make([]any, len(part))
			for i, id := range part {
				args[i] = id
			}
			res, err := tx.Exec(q, args...)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			total += n
		}
		return nil
	})
	return total, err
}

func (s *Store) DeleteProxiesByIDs(ids []int64) ([]int64, error) {
	var deleted []int64
	err := s.tx(func(tx *sql.Tx) error {
		var err error
		deleted, err = deleteProxies(tx, ids, false)
		return err
	})
	if err != nil {
		return nil, err
	}
	return deleted, nil
}

// ---- models (provider catalog) ----

const modelColumns = `id,provider_id,name,enabled,source,input_price,output_price,cache_read_price,cache_write_price,
	context_window,max_output_tokens,provider_context_window,provider_max_output_tokens,text_input,image_input,created_at`

func (s *Store) ListModels() ([]Model, error) {
	return s.listModels(" ORDER BY provider_id,name")
}

func (s *Store) ListProviderModels(providerID int64) ([]Model, error) {
	return s.listModels(" WHERE provider_id=? ORDER BY name", providerID)
}

func (s *Store) listModels(filter string, args ...any) ([]Model, error) {
	rows, err := s.db.Query("SELECT "+modelColumns+" FROM models"+filter, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Model{}
	for rows.Next() {
		var m Model
		if err := rows.Scan(&m.ID, &m.ProviderID, &m.Name, &m.Enabled, &m.Source,
			&m.InputPrice, &m.OutputPrice, &m.CacheReadPrice, &m.CacheWritePrice, &m.ContextWindow, &m.MaxOutputTokens,
			&m.ProviderLimits.ContextWindow, &m.ProviderLimits.MaxOutputTokens, &m.TextInput, &m.ImageInput, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// reserveModelIDs returns the first of n consecutive IDs in this transaction.
func reserveModelIDs(tx *sql.Tx, n int) (int64, error) {
	var last int64
	err := tx.QueryRow("UPDATE model_sequence SET last_id=last_id+? WHERE id=1 RETURNING last_id", n).Scan(&last)
	return last - int64(n) + 1, err
}

func (s *Store) CreateModel(m *Model) error {
	if m.Source == "" {
		m.Source = "manual"
	}
	created := now()
	var id int64
	err := s.tx(func(tx *sql.Tx) error {
		var err error
		id, err = reserveModelIDs(tx, 1)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO models(id,provider_id,name,enabled,source,input_price,output_price,cache_read_price,cache_write_price,context_window,max_output_tokens,created_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, m.ProviderID, m.Name, m.Enabled, m.Source, m.InputPrice, m.OutputPrice,
			m.CacheReadPrice, m.CacheWritePrice, m.ContextWindow, m.MaxOutputTokens, created)
		return err
	})
	if err == nil {
		m.ID, m.CreatedAt = id, created
	}
	return err
}

// UpdateModel replaces the catalog entry, including both optional cache prices.
func (s *Store) UpdateModel(m *Model) error {
	return s.UpdateModelFields(m, ModelFields{CacheRead: true, CacheWrite: true, Context: true, Output: true})
}

// Omitted fields from older admin clients must keep their current values.
type ModelFields struct {
	CacheRead, CacheWrite, Context, Output bool
}

func (s *Store) UpdateModelFields(m *Model, set ModelFields) error {
	err := s.db.QueryRow(`UPDATE models SET
		text_input=CASE WHEN provider_id=?1 AND name=?2 THEN text_input ELSE 0 END,
		image_input=CASE WHEN provider_id=?1 AND name=?2 THEN image_input ELSE 0 END,
		provider_context_window=CASE WHEN provider_id=?1 AND name=?2 THEN provider_context_window ELSE 0 END,
		provider_max_output_tokens=CASE WHEN provider_id=?1 AND name=?2 THEN provider_max_output_tokens ELSE 0 END,
		provider_id=?1,name=?2,enabled=?,input_price=?,output_price=?,
		context_window=CASE WHEN ? THEN ? ELSE context_window END,
		max_output_tokens=CASE WHEN ? THEN ? ELSE max_output_tokens END,
		cache_read_price=CASE WHEN ? THEN ? ELSE cache_read_price END,
		cache_write_price=CASE WHEN ? THEN ? ELSE cache_write_price END WHERE id=?
		RETURNING cache_read_price,cache_write_price,source,context_window,max_output_tokens,
		provider_context_window,provider_max_output_tokens,text_input,image_input`,
		m.ProviderID, m.Name, m.Enabled, m.InputPrice, m.OutputPrice,
		set.Context, m.ContextWindow, set.Output, m.MaxOutputTokens,
		set.CacheRead, m.CacheReadPrice, set.CacheWrite, m.CacheWritePrice, m.ID,
	).Scan(&m.CacheReadPrice, &m.CacheWritePrice, &m.Source, &m.ContextWindow, &m.MaxOutputTokens,
		&m.ProviderLimits.ContextWindow, &m.ProviderLimits.MaxOutputTokens, &m.TextInput, &m.ImageInput)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// SetModelLimits only changes overrides, so an open limits editor cannot
// overwrite a concurrent price edit or restore stale provider metadata.
func (s *Store) SetModelLimits(id int64, limits ModelLimits) error {
	err := s.db.QueryRow(`UPDATE models SET context_window=?, max_output_tokens=? WHERE id=? RETURNING id`,
		limits.ContextWindow, limits.MaxOutputTokens, id).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// Change only the sync policy so an older price edit cannot undo a manual mark.
func (s *Store) SetModelSource(id int64, source string) error {
	err := s.db.QueryRow("UPDATE models SET source=? WHERE id=? RETURNING id", source, id).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func (s *Store) DeleteModel(id int64) error {
	res, err := s.db.Exec(`DELETE FROM models WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- combos ----

func (s *Store) ListCombos() ([]Combo, error) {
	rows, err := s.db.Query(`SELECT id,name,serves,strategy,max_attempts,timeout_ms,sticky_ttl_s,enabled,created_at FROM combos ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Combo{}
	for rows.Next() {
		var c Combo
		if err := rows.Scan(&c.ID, &c.Name, &c.Serves, &c.Strategy, &c.MaxAttempts, &c.TimeoutMS, &c.StickyTTL, &c.Enabled, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		steps, err := s.listSteps(out[i].ID)
		if err != nil {
			return nil, err
		}
		out[i].Steps = steps
	}
	return out, nil
}

func (s *Store) listSteps(comboID int64) ([]ComboStep, error) {
	rows, err := s.db.Query(`SELECT id,combo_id,provider_id,model_id,key_ids,position,weight,key_policy,tier FROM combo_steps WHERE combo_id=? ORDER BY position,id`, comboID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ComboStep{}
	for rows.Next() {
		var st ComboStep
		var keyIDs string
		if err := rows.Scan(&st.ID, &st.ComboID, &st.ProviderID, &st.ModelID, &keyIDs, &st.Position, &st.Weight, &st.KeyPolicy, &st.Tier); err != nil {
			return nil, err
		}
		st.KeyIDs = decodeIDList(keyIDs)
		out = append(out, st)
	}
	return out, rows.Err()
}

func encodeIDList(ids []int64) string {
	if len(ids) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(ids)
	return string(b)
}

func decodeIDList(s string) []int64 {
	var ids []int64
	json.Unmarshal([]byte(s), &ids)
	return ids
}

func insertSteps(tx *sql.Tx, comboID int64, steps []ComboStep) error {
	stmt, err := tx.Prepare(`INSERT INTO combo_steps(combo_id,provider_id,model_id,key_ids,position,weight,key_policy,tier) VALUES(?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, st := range steps {
		if st.KeyPolicy == "" {
			st.KeyPolicy = "weighted"
		}
		if _, err := stmt.Exec(comboID, st.ProviderID, st.ModelID, encodeIDList(st.KeyIDs), i, st.Weight, st.KeyPolicy, st.Tier); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) CreateCombo(c *Combo) error {
	err := s.tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO combos(name,serves,strategy,max_attempts,timeout_ms,sticky_ttl_s,enabled,created_at)
			VALUES(?,?,?,?,?,?,?,?)`, c.Name, c.Serves, c.Strategy, c.MaxAttempts, c.TimeoutMS, c.StickyTTL, c.Enabled, now())
		if err != nil {
			return err
		}
		c.ID, _ = res.LastInsertId()
		return insertSteps(tx, c.ID, c.Steps)
	})
	if err == nil {
		c.CreatedAt = now()
	}
	return err
}

func (s *Store) UpdateCombo(c *Combo) error {
	return s.tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE combos SET name=?,serves=?,strategy=?,max_attempts=?,timeout_ms=?,sticky_ttl_s=?,enabled=? WHERE id=?`,
			c.Name, c.Serves, c.Strategy, c.MaxAttempts, c.TimeoutMS, c.StickyTTL, c.Enabled, c.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if _, err := tx.Exec(`DELETE FROM combo_steps WHERE combo_id=?`, c.ID); err != nil {
			return err
		}
		return insertSteps(tx, c.ID, c.Steps)
	})
}

func (s *Store) DeleteCombo(id int64) error {
	res, err := s.db.Exec(`DELETE FROM combos WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- endpoint keys ----

func (s *Store) ListEndpointKeys() ([]EndpointKey, error) {
	rows, err := s.db.Query(`SELECT id,name,key_hash,key_prefix,key_encrypted IS NOT NULL,rpm_limit,tpm_limit,quota_tokens,allowed_models,default_combo_id,enabled,created_at FROM endpoint_keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EndpointKey{}
	for rows.Next() {
		var e EndpointKey
		var allowed string
		if err := rows.Scan(&e.ID, &e.Name, &e.KeyHash, &e.KeyPrefix, &e.CanCopy, &e.RPMLimit, &e.TPMLimit, &e.QuotaTokens, &allowed, &e.DefaultComboID, &e.Enabled, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.AllowedModels = decodeList(allowed)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) CreateEndpointKey(e *EndpointKey) error {
	allowed, _ := json.Marshal(e.AllowedModels)
	return s.tx(func(tx *sql.Tx) error {
		var id int64
		if err := tx.QueryRow(`UPDATE endpoint_sequence SET last_id=last_id+1 WHERE id=1 RETURNING last_id`).Scan(&id); err != nil {
			return err
		}
		created := now()
		_, err := tx.Exec(`INSERT INTO endpoint_keys(id,name,key_hash,key_prefix,key_encrypted,rpm_limit,tpm_limit,quota_tokens,allowed_models,default_combo_id,enabled,created_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, id, e.Name, e.KeyHash, e.KeyPrefix, e.KeyEncrypted, e.RPMLimit, e.TPMLimit, e.QuotaTokens, string(allowed), e.DefaultComboID, e.Enabled, created)
		if err == nil {
			e.ID = id
			e.CreatedAt = created
			e.CanCopy = e.KeyEncrypted != nil
		}
		return err
	})
}

// EndpointSecret reads only the requested key. A nil blob identifies a legacy hash-only row.
func (s *Store) EndpointSecret(id int64) (encrypted []byte, hash string, err error) {
	err = s.db.QueryRow(`SELECT key_encrypted,key_hash FROM endpoint_keys WHERE id=?`, id).Scan(&encrypted, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return
}

// SaveEndpointSecret attaches the original key to a matching row, including on retries.
func (s *Store) SaveEndpointSecret(id int64, hash string, encrypted []byte) (bool, error) {
	res, err := s.db.Exec(`UPDATE endpoint_keys SET key_encrypted=COALESCE(key_encrypted,?) WHERE id=? AND key_hash=?`, encrypted, id, hash)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) UpdateEndpointKey(e *EndpointKey) error {
	allowed, _ := json.Marshal(e.AllowedModels)
	res, err := s.db.Exec(`UPDATE endpoint_keys SET name=?,rpm_limit=?,tpm_limit=?,quota_tokens=?,allowed_models=?,default_combo_id=?,enabled=? WHERE id=?`,
		e.Name, e.RPMLimit, e.TPMLimit, e.QuotaTokens, string(allowed), e.DefaultComboID, e.Enabled, e.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteEndpointKey(id int64) error {
	res, err := s.db.Exec(`DELETE FROM endpoint_keys WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteEndpointKeysByIDs bulk-removes client keys; the routing snapshot is
// rebuilt by the caller, which makes the keys unroutable immediately after.
func (s *Store) DeleteEndpointKeysByIDs(ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	return s.deleteByIDs("endpoint_keys", ids)
}

// ---- usage ----

func (s *Store) UpsertUsage(rows []UsageMinute) error {
	if len(rows) == 0 {
		return nil
	}
	return s.tx(func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(`INSERT INTO usage_minutes(minute,endpoint_key_id,combo_id,model_id,requests,errors,input_tokens,output_tokens,cost,cache_read_tokens,cache_write_tokens)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(minute,endpoint_key_id,combo_id,model_id) DO UPDATE SET
			requests=requests+excluded.requests, errors=errors+excluded.errors,
			input_tokens=input_tokens+excluded.input_tokens, output_tokens=output_tokens+excluded.output_tokens,
			cost=cost+excluded.cost, cache_read_tokens=cache_read_tokens+excluded.cache_read_tokens,
			cache_write_tokens=cache_write_tokens+excluded.cache_write_tokens`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, u := range rows {
			if _, err := stmt.Exec(u.Minute, u.EndpointID, u.ComboID, u.ModelID, u.Requests, u.Errors, u.InputTokens, u.OutputTokens, u.Cost, u.CacheReadTokens, u.CacheWriteTokens); err != nil {
				return err
			}
		}
		return nil
	})
}

// QueryUsage returns per-minute aggregate rows over [from, to] minutes.
type UsageRow struct {
	Minute           int64   `json:"minute"`
	Requests         int64   `json:"requests"`
	Errors           int64   `json:"errors"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64   `json:"cache_write_tokens,omitempty"`
	Cost             float64 `json:"cost"`
}

func (s *Store) QueryUsage(fromMinute, toMinute int64) ([]UsageRow, error) {
	rows, err := s.db.Query(`SELECT minute,SUM(requests),SUM(errors),SUM(input_tokens),SUM(output_tokens),SUM(cost),SUM(cache_read_tokens),SUM(cache_write_tokens)
		FROM usage_minutes WHERE minute>=? AND minute<=? GROUP BY minute ORDER BY minute`, fromMinute, toMinute)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UsageRow{}
	for rows.Next() {
		var r UsageRow
		if err := rows.Scan(&r.Minute, &r.Requests, &r.Errors, &r.InputTokens, &r.OutputTokens, &r.Cost, &r.CacheReadTokens, &r.CacheWriteTokens); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// QueryUsageByModel returns aggregates per model over a minute range.
type UsageByModelRow struct {
	ModelID      int64   `json:"model_id"`
	Requests     int64   `json:"requests"`
	Errors       int64   `json:"errors"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	Cost         float64 `json:"cost"`
}

func (s *Store) QueryUsageByModel(fromMinute, toMinute int64) ([]UsageByModelRow, error) {
	rows, err := s.db.Query(`SELECT model_id,SUM(requests),SUM(errors),SUM(input_tokens),SUM(output_tokens),SUM(cost)
		FROM usage_minutes WHERE minute>=? AND minute<=? GROUP BY model_id ORDER BY SUM(requests) DESC`, fromMinute, toMinute)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UsageByModelRow{}
	for rows.Next() {
		var r UsageByModelRow
		if err := rows.Scan(&r.ModelID, &r.Requests, &r.Errors, &r.InputTokens, &r.OutputTokens, &r.Cost); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// QueryUsageByEndpoint returns aggregates per endpoint (client API key) over
// a minute range.
type UsageByEndpointRow struct {
	EndpointID   int64   `json:"endpoint_id"`
	Requests     int64   `json:"requests"`
	Errors       int64   `json:"errors"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	Cost         float64 `json:"cost"`
}

func (s *Store) QueryUsageByEndpoint(fromMinute, toMinute int64) ([]UsageByEndpointRow, error) {
	rows, err := s.db.Query(`SELECT endpoint_key_id,SUM(requests),SUM(errors),SUM(input_tokens),SUM(output_tokens),SUM(cost)
		FROM usage_minutes WHERE minute>=? AND minute<=? GROUP BY endpoint_key_id ORDER BY SUM(requests) DESC`, fromMinute, toMinute)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UsageByEndpointRow{}
	for rows.Next() {
		var r UsageByEndpointRow
		if err := rows.Scan(&r.EndpointID, &r.Requests, &r.Errors, &r.InputTokens, &r.OutputTokens, &r.Cost); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// TokensUsedByEndpoint sums all recorded tokens per endpoint key (for quota restore at boot).
func (s *Store) TokensUsedByEndpoint() (map[int64]int64, error) {
	rows, err := s.db.Query(`SELECT endpoint_key_id,SUM(tokens) FROM (SELECT endpoint_key_id,input_tokens+output_tokens AS tokens FROM usage_minutes UNION ALL SELECT endpoint_key_id,tokens FROM archived_tokens) GROUP BY endpoint_key_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id, n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// PruneUsage deletes rows older than the given unix minute.
func (s *Store) PruneUsage(olderThanMinute int64) error {
	return s.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO archived_tokens SELECT endpoint_key_id,SUM(input_tokens+output_tokens) FROM usage_minutes WHERE minute<? GROUP BY endpoint_key_id ON CONFLICT(endpoint_key_id) DO UPDATE SET tokens=tokens+excluded.tokens`, olderThanMinute); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM usage_minutes WHERE minute<?`, olderThanMinute)
		return err
	})
}

func decodeHeaders(s string) map[string]string {
	m := map[string]string{}
	if strings.TrimSpace(s) != "" {
		json.Unmarshal([]byte(s), &m)
	}
	return m
}

func decodeList(s string) []string {
	var out []string
	json.Unmarshal([]byte(s), &out)
	return out
}
