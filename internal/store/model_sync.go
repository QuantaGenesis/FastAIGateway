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
	Updated      int `json:"updated"` // Existing entries with changed metadata.
	Matched      int `json:"matched"` // Existing IDs also listed by the provider.
	Deleted      int `json:"deleted"`
	ManualKept   int `json:"manual_kept"` // Manual IDs absent from the upstream list.
	RemovedSteps int `json:"removed_steps"`
}

// SyncProviderModels reconciles fetched entries against a complete upstream
// list. Manual models stay manual even if the provider also lists their IDs.
func (s *Store) SyncProviderModels(providerID int64, catalog map[string]ModelMetadata, allowEmpty bool) (ModelSyncResult, error) {
	return s.applyCatalog(providerID, catalog, true, allowEmpty)
}

// RefreshProviderMetadata updates existing, matching IDs only. It cannot
// add or remove models, change overrides, or cascade deletes to combo steps.
func (s *Store) RefreshProviderMetadata(providerID int64, catalog map[string]ModelMetadata) (ModelSyncResult, error) {
	return s.applyCatalog(providerID, catalog, false, false)
}

func (s *Store) applyCatalog(providerID int64, catalog map[string]ModelMetadata, syncIDs, allowEmpty bool) (ModelSyncResult, error) {
	for name := range catalog {
		if strings.TrimSpace(name) == "" {
			return ModelSyncResult{}, errors.New("empty model ID")
		}
	}
	var pending map[string]ModelMetadata
	if syncIDs {
		pending = maps.Clone(catalog)
	}
	result := ModelSyncResult{Total: len(catalog)}
	err := s.tx(func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT id,name,source,provider_context_window,provider_max_output_tokens,text_input,image_input FROM models WHERE provider_id=?", providerID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var stale []int64
		type update struct {
			ID int64 `json:"id"`
			ModelMetadata
		}
		var changed []update
		for rows.Next() {
			var id int64
			var name, source string
			var previous ModelMetadata
			if err := rows.Scan(&id, &name, &source, &previous.ProviderLimits.ContextWindow, &previous.ProviderLimits.MaxOutputTokens, &previous.TextInput, &previous.ImageInput); err != nil {
				return err
			}
			report, keep := catalog[name]
			if keep {
				result.Matched++
				delete(pending, name)
			} else if !syncIDs {
				continue
			} else if source == "fetched" {
				stale = append(stale, id)
				continue
			} else {
				result.ManualKept++
			}
			// Only a successful, complete catalog can withdraw a reported limit.
			// Explicit overrides belong to the admin and are never touched here.
			if previous != report {
				changed = append(changed, update{id, report})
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
		if len(changed) > 0 {
			updates, err := json.Marshal(changed)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE models SET
				provider_context_window=j.value->>'$.provider_limits.context_window',
				provider_max_output_tokens=j.value->>'$.provider_limits.max_output_tokens',
				text_input=j.value->>'text_input', image_input=j.value->>'image_input'
				FROM json_each(?) j WHERE models.id=j.value->>'id' AND models.provider_id=?`, string(updates), providerID); err != nil {
				return err
			}
			result.Updated = len(changed)
		}
		if len(pending) > 0 {
			first, err := reserveModelIDs(tx, len(pending))
			if err != nil {
				return err
			}
			type entry struct {
				Name string `json:"name"`
				ModelMetadata
			}
			entries := make([]entry, 0, len(pending))
			for _, name := range slices.Sorted(maps.Keys(pending)) {
				entries = append(entries, entry{name, pending[name]})
			}
			added, err := json.Marshal(entries)
			if err != nil {
				return err
			}
			_, err = tx.Exec(`INSERT INTO models(id,provider_id,name,enabled,source,created_at,
				provider_context_window,provider_max_output_tokens,text_input,image_input)
				SELECT ?+key, ?, value->>'name', 1, 'fetched', ?, value->>'$.provider_limits.context_window',
					value->>'$.provider_limits.max_output_tokens', value->>'text_input', value->>'image_input'
				FROM json_each(?)`, first, providerID, now(), string(added))
			return err
		}
		return nil
	})
	if err != nil {
		return ModelSyncResult{}, err
	}
	return result, nil
}
