package store

import (
	"database/sql"
	"errors"
)

type ProxyAutoDelete struct {
	Enabled           bool `json:"enabled"`
	MinSuccessPercent int  `json:"min_success_percent"`
}

const proxyAutoDeleteQuery = "SELECT enabled,min_success_percent FROM proxy_auto_delete WHERE id=1"

func (s *Store) ProxyAutoDelete() (ProxyAutoDelete, error) {
	var rule ProxyAutoDelete
	err := s.db.QueryRow(proxyAutoDeleteQuery).Scan(&rule.Enabled, &rule.MinSuccessPercent)
	return rule, err
}

func (s *Store) SetProxyAutoDelete(rule ProxyAutoDelete) error {
	_, err := s.db.Exec("UPDATE proxy_auto_delete SET enabled=?,min_success_percent=? WHERE id=1", rule.Enabled, rule.MinSuccessPercent)
	return err
}

// PruneProxies uses the policy and proxy identities from the same transaction
// as the deletion, so disabling the rule or editing a connection takes effect
// before a subsequent sweep can act on it.
func (s *Store) PruneProxies(stats func(int64, []byte, bool) (int64, int64)) (int64, error) {
	var deleted []int64
	err := s.tx(func(tx *sql.Tx) error {
		var rule ProxyAutoDelete
		if err := tx.QueryRow(proxyAutoDeleteQuery).Scan(&rule.Enabled, &rule.MinSuccessPercent); err != nil {
			return err
		}
		if !rule.Enabled || rule.MinSuccessPercent == 0 {
			return nil
		}
		rows, err := tx.Query("SELECT id,url_encrypted,skip_tls_verify FROM proxies")
		if err != nil {
			return err
		}
		defer rows.Close()
		var ids []int64
		for rows.Next() {
			var id int64
			var encrypted []byte
			var insecure bool
			if err := rows.Scan(&id, &encrypted, &insecure); err != nil {
				return err
			}
			calls, failures := stats(id, encrypted, insecure)
			if calls > 100 && (calls-failures)*100 < calls*int64(rule.MinSuccessPercent) {
				ids = append(ids, id)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		deleted, err = deleteProxies(tx, ids, true)
		return err
	})
	if err != nil {
		return 0, err
	}
	return int64(len(deleted)), nil
}

// Remove the registry rows and just their memberships, preserving the order
// of surviving proxies and every other provider setting.
func deleteProxies(tx *sql.Tx, ids []int64, blockEmpty bool) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.Query("DELETE FROM proxies WHERE id IN (SELECT value FROM json_each(?)) RETURNING id", encodeIDList(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var deleted []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		deleted = append(deleted, id)
	}
	if err := rows.Err(); err != nil || len(deleted) == 0 {
		return nil, err
	}
	_, err = tx.Exec(`WITH removed(id) AS (SELECT value FROM json_each(?)),
		pools AS MATERIALIZED (
			SELECT p.id, (SELECT json_group_array(value) FROM (
				SELECT value FROM json_each(p.proxy_ids) WHERE value NOT IN removed ORDER BY key
			)) AS kept FROM providers p
			WHERE EXISTS (SELECT 1 FROM json_each(p.proxy_ids) WHERE value IN removed)
		)
		UPDATE providers SET proxy_ids=pools.kept, proxy_pool_blocked=(? AND pools.kept='[]')
		FROM pools WHERE providers.id=pools.id`, encodeIDList(deleted), blockEmpty)
	if err != nil {
		return nil, err
	}
	return deleted, nil
}

var ErrPoolNotEmpty = errors.New("the provider has assigned proxies; refresh its pool")

func (s *Store) AllowDirectEgress(id int64) error {
	return s.tx(func(tx *sql.Tx) error {
		var empty bool
		err := tx.QueryRow("SELECT json_array_length(proxy_ids)=0 FROM providers WHERE id=?", id).Scan(&empty)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !empty {
			return ErrPoolNotEmpty
		}
		_, err = tx.Exec("UPDATE providers SET proxy_pool_blocked=0 WHERE id=?", id)
		return err
	})
}
