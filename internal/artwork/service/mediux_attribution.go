package service

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediux"
	"github.com/braedonsaunders/ether/internal/store"
)

var mediuxUsername = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{1,38}[a-z0-9]$`)

// MediuxAssetAttribution uses saved per-asset credit first. Old records are
// credited from their application header for the same set or an official
// boxset, which only groups the creator's own sets. Pasted YAML has no
// verified application header.
func MediuxAssetAttribution(asset mediux.Asset, parent mediux.Ref, creator mediux.Creator, revision string) *artwork.MediuxAttribution {
	if asset.Creator != nil && asset.Creator.Username != "" {
		creator = *asset.Creator
	} else if parent.ID <= 0 || parent.Kind != mediux.Boxset && (asset.Set.ID != parent.ID || asset.Set.Kind != parent.Kind) {
		return nil
	}
	if creator.Username == "" {
		return nil
	}
	out := &artwork.MediuxAttribution{CreatorUsername: creator.Username, Revision: revision}
	if name := strings.ToLower(creator.Username); mediuxUsername.MatchString(name) {
		out.CreatorURL = "https://" + mediux.APIHost + "/users/" + name
	}
	if asset.Set.ID > 0 && asset.Set.Kind != "" {
		out.SetID, out.SetType = strconv.FormatInt(asset.Set.ID, 10), string(asset.Set.Kind)
	}
	return out
}

const mediuxCurrentCredits = `SELECT current.key,current.kind,current.stamp,asset.payload,app.payload
	FROM catalog_manual_artwork current
	JOIN artwork_mediux_asset asset ON asset.target=current.key AND asset.kind=current.kind AND asset.applied=current.stamp AND asset.reverted=0
	JOIN artwork_mediux_application app ON app.id=asset.application
	WHERE current.stamp LIKE 'mediux:%' AND `

func mediuxStoredCredit(stamp, assetPayload, appPayload string) *artwork.MediuxAttribution {
	var asset MediUXPreviewAsset
	if err := json.Unmarshal([]byte(assetPayload), &asset); err != nil {
		return nil
	}
	var app MediUXApplication
	if asset.Source.Creator == nil || asset.Source.Creator.Username == "" {
		if err := json.Unmarshal([]byte(appPayload), &app); err != nil {
			return nil
		}
	}
	return MediuxAssetAttribution(asset.Source, app.Set, app.Header.Creator, stamp)
}

// MediuxAttribution verifies that the resolved owner bytes still belong to the
// active slot. A concurrent upload/restore or an asset-folder winner must not
// acquire the credit of a different poster.
func (a Source) MediuxAttribution(ctx context.Context, title *core.Title, kind string, data []byte) *artwork.MediuxAttribution {
	if title == nil || len(data) == 0 || a.ManualArtworkDB == nil || a.OwnerEnabled != nil && !a.OwnerEnabled() {
		return nil
	}
	var key core.RatingKey
	var slot, stamp, asset, app string
	err := a.ManualArtworkDB.QueryRowContext(ctx, mediuxCurrentCredits+`current.key=? AND current.kind=?`, ownerStorageKey(title.Key), kind).
		Scan(&key, &slot, &stamp, &asset, &app)
	if err != nil || !strings.HasSuffix(stamp, ":"+artworkDigest(data)) {
		return nil
	}
	if credit := mediuxStoredCredit(stamp, asset, app); credit != nil {
		return credit
	}
	// Older assets may have no creator name. The matched revision still
	// identifies this as applied MediUX artwork for the Studio's image fit.
	return &artwork.MediuxAttribution{Revision: stamp}
}

func (a Source) currentMediuxCredits(ctx context.Context, keys []core.RatingKey) map[ownerArtworkSlot]*artwork.MediuxAttribution {
	if len(keys) == 0 {
		return nil
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		return nil
	}
	scope := `current.key IN (SELECT value FROM json_each(?))`
	if store.DialectOf(a.ManualArtworkDB) == store.Postgres {
		scope = `current.key IN (SELECT CAST(value AS BIGINT) FROM json_array_elements_text(CAST(? AS JSON)))`
	}
	rows, err := a.ManualArtworkDB.QueryContext(ctx, mediuxCurrentCredits+scope, string(encoded))
	if err != nil {
		return nil
	}
	defer rows.Close()
	credits := make(map[ownerArtworkSlot]*artwork.MediuxAttribution)
	for rows.Next() {
		var key core.RatingKey
		var kind, stamp, asset, app string
		if err := rows.Scan(&key, &kind, &stamp, &asset, &app); err != nil {
			return nil
		}
		if credit := mediuxStoredCredit(stamp, asset, app); credit != nil {
			credits[ownerArtworkSlot{key, kind}] = credit
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return credits
}
