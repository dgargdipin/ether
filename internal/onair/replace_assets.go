package onair

import (
	"context"
	"database/sql"
	"encoding/json"
)

func replaceLookAsset(ctx context.Context, tx *sql.Tx, old, new string) ([]Look, error) {
	query := `SELECT l.id,l.data FROM onair_look_assets a JOIN onair_looks l ON l.id=a.look_id WHERE a.digest=?`
	var looks []Look
	err := updateAssetRecords(ctx, tx, "onair_looks", query, old, func(id, raw string) ([]byte, error) {
		var look Look
		if err := json.Unmarshal([]byte(raw), &look); err != nil {
			return nil, err
		}
		look.ID = id
		mapLookAssets(&look, func(value, _ string, _ *StyleScene) string {
			if value == old {
				return new
			}
			return value
		})
		looks = append(looks, look)
		return json.Marshal(look)
	})
	if err != nil {
		return nil, err
	}
	for _, look := range looks {
		if err := indexLookAssets(ctx, tx, look, false); err != nil {
			return nil, err
		}
	}
	return looks, nil
}

func replaceChannelAsset(ctx context.Context, tx *sql.Tx, refs, old, new string) error {
	query := "SELECT c.id,c.data FROM livetv_channels c WHERE c.id IN (SELECT channel_id FROM " + refs + " WHERE digest=?)"
	return updateAssetRecords(ctx, tx, "livetv_channels", query, old, func(_, raw string) ([]byte, error) {
		var channel map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &channel); err != nil {
			return nil, err
		}
		for _, key := range []string{"logo", "providerLogo"} {
			var value string
			_ = json.Unmarshal(channel[key], &value)
			const route = "/ether/api/onair/assets/"
			switch value {
			case old:
				channel[key], _ = json.Marshal(new)
			case route + old:
				channel[key], _ = json.Marshal(route + new)
			}
		}
		if look := channel["look"]; len(look) > 0 {
			next, err := replaceMomentAssets(look, old, new)
			if err != nil {
				return nil, err
			}
			channel["look"] = next
		}
		if rawPins := channel["pins"]; len(rawPins) > 0 {
			var pins []map[string]json.RawMessage
			if err := json.Unmarshal(rawPins, &pins); err != nil {
				return nil, err
			}
			for _, pin := range pins {
				if look := pin["breaks"]; len(look) > 0 {
					next, err := replaceMomentAssets(look, old, new)
					if err != nil {
						return nil, err
					}
					pin["breaks"] = next
				}
			}
			channel["pins"], _ = json.Marshal(pins)
		}
		return json.Marshal(channel)
	})
}

func replaceMomentAssets(raw json.RawMessage, old, new string) (json.RawMessage, error) {
	var look map[string]json.RawMessage
	if err := json.Unmarshal(raw, &look); err != nil {
		return nil, err
	}
	if rawAssets := look["momentAssets"]; len(rawAssets) > 0 {
		var assets map[string]string
		if err := json.Unmarshal(rawAssets, &assets); err != nil {
			return nil, err
		}
		for moment, digest := range assets {
			if digest == old {
				assets[moment] = new
			}
		}
		look["momentAssets"], _ = json.Marshal(assets)
	}
	return json.Marshal(look)
}

func updateAssetRecords(ctx context.Context, tx *sql.Tx, table, query, digest string, replace func(string, string) ([]byte, error)) error {
	rows, err := tx.QueryContext(ctx, query, digest)
	if err != nil {
		return err
	}
	defer rows.Close()
	type change struct{ id, raw, next string }
	var edits []change
	for rows.Next() {
		var edit change
		if err := rows.Scan(&edit.id, &edit.raw); err != nil {
			return err
		}
		next, err := replace(edit.id, edit.raw)
		if err != nil {
			return err
		}
		edit.next = string(next)
		edits = append(edits, edit)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, edit := range edits {
		result, err := tx.ExecContext(ctx, "UPDATE "+table+" SET data=? WHERE id=? AND CAST(data AS TEXT)=?", edit.next, edit.id, edit.raw)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return assetProblem{copy: retryAssetChange}
		}
	}
	return nil
}
