package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
)

var ErrEmptyCatalog = errors.New("provider returned an empty model list and clearing fetched models requires confirmation")

type ModelSyncResult struct {
	Total        int `json:"total"`
	Created      int `json:"created"`
	Deleted      int `json:"deleted"`
	ManualKept   int `json:"manual_kept"` // Manual IDs absent from the upstream list.
	RemovedSteps int `json:"removed_steps"`
}

// SyncProviderModels reconciles fetched entries against a complete upstream
// list. Manual models stay manual even if the provider also lists their IDs.
func (s *Store) SyncProviderModels(providerID int64, names []string, allowEmpty bool) (ModelSyncResult, error) {
	pending := make(map[string]struct{}, len(names))
	for _, name := range names {
		if strings.TrimSpace(name) == "" {
			return ModelSyncResult{}, errors.New("empty model ID")
		}
		pending[name] = struct{}{}
	}
	result := ModelSyncResult{Total: len(pending)}
	err := s.tx(func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT id,name,source FROM models WHERE provider_id=?", providerID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var stale []int64
		for rows.Next() {
			var id int64
			var name, source string
			if err := rows.Scan(&id, &name, &source); err != nil {
				return err
			}
			if _, keep := pending[name]; keep {
				delete(pending, name)
			} else if source == "fetched" {
				stale = append(stale, id)
			} else {
				result.ManualKept++
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// Bind each batch as one JSON array, regardless of the SQLite variable limit.
		result.Created, result.Deleted = len(pending), len(stale)
		if len(stale) > 0 {
			if result.Total == 0 && !allowEmpty {
				return ErrEmptyCatalog
			}
			ids := encodeIDList(stale)
			if err := tx.QueryRow(`SELECT COUNT(*) FROM combo_steps WHERE model_id IN
				(SELECT value FROM json_each(?))`, ids).Scan(&result.RemovedSteps); err != nil {
				return err
			}
			// The foreign key cascades to just the steps using the deleted rows.
			if _, err := tx.Exec(`DELETE FROM models WHERE provider_id=? AND source='fetched' AND id IN
				(SELECT value FROM json_each(?))`, providerID, ids); err != nil {
				return err
			}
		}
		if len(pending) > 0 {
			first, err := reserveModelIDs(tx, len(pending))
			if err != nil {
				return err
			}
			added, err := json.Marshal(slices.Sorted(maps.Keys(pending)))
			if err != nil {
				return err
			}
			_, err = tx.Exec(`INSERT INTO models(id,provider_id,name,enabled,source,created_at)
				SELECT ?+key, ?, value, 1, 'fetched', ? FROM json_each(?)`, first, providerID, now(), string(added))
			return err
		}
		return nil
	})
	if err != nil {
		return ModelSyncResult{}, err
	}
	return result, nil
}
