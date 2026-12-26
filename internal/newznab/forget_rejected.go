package newznab

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/vault"
)

// storeFailure is one identity's cooldown after a download could not be
// stored; group names the request that failed, so every identity it wrote
// (its ids, link and GUID) can be forgotten together.
type storeFailure struct {
	until time.Time
	group string
}

// forgetStoreFailures drops every cooldown group that any of ids names,
// whole. It reports whether there was one.
func (c *Client) forgetStoreFailures(ids map[string]bool) bool {
	if len(ids) == 0 {
		return false
	}
	c.nzbFlightMu.Lock()
	defer c.nzbFlightMu.Unlock()
	groups := map[string]bool{}
	for id, f := range c.nzbStoreFailures {
		if ids[id] {
			groups[f.group] = true
		}
	}
	for id, f := range c.nzbStoreFailures {
		if groups[f.group] {
			delete(c.nzbStoreFailures, id)
		}
	}
	return len(groups) > 0
}

// ForgetRejected answers the owner's explicit Unblock of releaseID: the
// vault forgets each rejected record an alias with that release id names,
// with all its aliases, so the content can be downloaded again exactly as
// if it had never been seen (and is refused again, and recorded again, if
// it is rejected again). Every release of that content is re-allowed: the
// record is keyed by the upload, not by the listing. The cooldown after a
// failed store is forgotten for every identity of those records on the
// indexer they came from, and for releaseID itself. Indexer refusals,
// request budgets and the download ledger stay. It reports how many
// records it forgot.
func (m *Manager) ForgetRejected(ctx context.Context, releaseID string) (int, error) {
	if releaseID == "" {
		return 0, nil
	}
	var forgotten []vault.ForgottenRecord
	if f, ok := m.opts.Vault.(vault.RejectedForget); ok {
		var err error
		if forgotten, err = f.ForgetRejected(ctx, releaseID); err != nil {
			return 0, err
		}
	}
	for _, c := range m.Clients() {
		ids := map[string]bool{releaseID: true}
		for _, r := range forgotten {
			for _, a := range r.Aliases {
				if a.Indexer == c.indexerID() {
					ids[a.ID] = true
				}
			}
		}
		c.forgetStoreFailures(ids)
	}
	return len(forgotten), nil
}
