package keep

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
)

// Held is one bound hold as Play will read it: the keep, the chosen
// release and file, and the routes the last reads found.
type Held struct {
	KeepID          int64
	BindingRevision int64
	Revision        int64 // the keep's revision when the mirror was built
	TitleKey        core.RatingKey
	Scope           Scope
	Slot            string
	Profile         string
	HoldID          int64
	ReleaseID       string
	Protocol        string
	ContentKey      string
	VaultKey        string
	FilePath        string
	FileSize        int64
	BoundBy         BoundBy
	Routes          []HeldRoute
}

// HeldRoute is one account holding a bound release.
type HeldRoute struct {
	ProviderID string
	AccountFP  string
	Covers     bool
	ItemID     string
	Origin     Origin
	Status     RouteStatus
}

type heldKey struct {
	title core.RatingKey
	slot  string
}

// Mirror is the bound holds in memory, so Play can ask whether a title is
// held without touching the database. Reads take no lock: a rebuild swaps
// in a complete new snapshot.
type Mirror struct {
	rebuild  sync.Mutex
	snapshot atomic.Pointer[map[heldKey]Held]
}

// Lookup returns the bound hold for a title (a kept film or episode, or an
// episode of a kept show) in a slot. Only routes for the supplied provider
// fingerprints are returned. It never touches the database.
func (m *Mirror) Lookup(title core.RatingKey, slot string, accounts map[string]string) (Held, bool) {
	snap := m.snapshot.Load()
	if snap == nil {
		return Held{}, false
	}
	h, ok := (*snap)[heldKey{title, slot}]
	h.Routes = slices.DeleteFunc(slices.Clone(h.Routes), func(r HeldRoute) bool {
		return accounts[r.ProviderID] != r.AccountFP
	})
	return h, ok
}

// Len is how many titles the mirror holds.
func (m *Mirror) Len() int {
	if snap := m.snapshot.Load(); snap != nil {
		return len(*snap)
	}
	return 0
}

// Rebuild reads every bound hold from s and replaces the mirror at once.
// A failed startup or recovery read leaves the previous snapshot intact.
func (m *Mirror) Rebuild(ctx context.Context, s *Store) error {
	m.rebuild.Lock()
	defer m.rebuild.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT k.id,k.revision,b.revision,b.title_key,k.scope,k.slot,k.profile,h.id,h.release_id,h.protocol,h.content_key,h.vault_key,
 b.file_path,b.file_size,b.bound_by,COALESCE(r.provider_id,''),COALESCE(r.account_fp,''),COALESCE(r.selection,'{}'),COALESCE(r.item_id,''),COALESCE(r.origin,''),COALESCE(r.status,'')
FROM keep_bindings b
JOIN keep_titles k ON k.id=b.keep_id
JOIN keep_holds h ON h.id=b.hold_id
LEFT JOIN keep_routes r ON r.hold_id=h.id
ORDER BY b.title_key,k.slot,k.id,r.provider_id,r.account_fp,r.item_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	next := map[heldKey]Held{}
	for rows.Next() {
		var h Held
		var route HeldRoute
		var encoded string
		if err := rows.Scan(&h.KeepID, &h.Revision, &h.BindingRevision, &h.TitleKey, &h.Scope, &h.Slot, &h.Profile, &h.HoldID, &h.ReleaseID, &h.Protocol, &h.ContentKey, &h.VaultKey,
			&h.FilePath, &h.FileSize, &h.BoundBy, &route.ProviderID, &route.AccountFP, &encoded, &route.ItemID, &route.Origin, &route.Status); err != nil {
			return err
		}
		key := heldKey{h.TitleKey, h.Slot}
		if prev, ok := next[key]; ok {
			switch {
			case prev.KeepID == h.KeepID:
				h = prev
			case h.Scope != ScopeTitle:
				// A keep of the title itself wins over a kept show's
				// episode, whichever is older. (Only one keep of the
				// title itself exists per slot.)
				continue
			}
		}
		if route.ProviderID != "" {
			var selection Selection
			if err := json.Unmarshal([]byte(encoded), &selection); err != nil {
				return err
			}
			route.Covers = selection.Covers(h.FilePath)
			h.Routes = append(h.Routes, route)
		}
		next[key] = h
	}
	if err := rows.Err(); err != nil {
		return err
	}
	m.snapshot.Store(&next)
	return nil
}
