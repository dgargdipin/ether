package debrid

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
)

// What a debrid account holds, as the preferred pins upkeep pass reports it.
const (
	HeldReady   = "ready"   // a Real-Debrid account lists the torrent as downloaded
	HeldMissing = "missing" // every account was read in full and none holds it
	HeldUnknown = "unknown" // anything else
)

// ErrAccountsChanged reports that the debrid accounts were edited while
// HeldTorrents read them; its answer would mix two settings.
var ErrAccountsChanged = errors.New("debrid: accounts changed while they were read")

// HeldTorrents reports, for each info hash (40-character hex or 32-character
// base32; the answer is keyed by lower-case hex), whether the enabled debrid
// accounts hold it, from each Real-Debrid account's whole torrent list
// (listAll). It only reads lists: no torrent info, no adds, nothing written.
//
// A hash is ready when any account that was read lists it as downloaded. It
// is missing only when every enabled configured account was read in full
// and the hash is absent from all of them, or its only row on all of them
// ends in a failed state. Anything else is unknown: an enabled account that
// is paused, could not be built from its settings, could not be read, lists
// a row whose hash cannot be read, or is not Real-Debrid (it has no read
// that proves a torrent is absent), a torrent still downloading, or more
// than one failed row. A hash that is neither hex nor base32 is unknown.
func (s *Service) HeldTorrents(ctx context.Context, hashes []string) (map[string]string, error) {
	want := make(map[string][]string, len(hashes)) // hash -> statuses listed
	out := make(map[string]string, len(hashes))
	for _, raw := range hashes {
		if h := normalizeBareHash(raw); h != "" {
			want[h] = nil
		} else {
			out[strings.ToLower(raw)] = HeldUnknown
		}
	}
	entries, complete := s.heldAccounts()
	complete = complete && len(entries) > 0
	for _, e := range entries {
		rd, ok := e.p.(*realDebrid)
		if !ok || e.err != nil || !config.DebridKindAllowed(e.config().Kind) || e.blocked(s.now()) != nil {
			complete = false
			continue
		}
		items, err := rd.listAll(ctx)
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return nil, errors.Join(ctx.Err(), err)
		}
		if err != nil {
			s.log.Debug("debrid: torrent list not read", "provider", displayName(e.config()), "err", err)
			complete = false
			continue
		}
		for _, it := range items {
			h := normalizeBareHash(it.Hash)
			if h == "" {
				complete = false // a row that could be any of the hashes
				continue
			}
			if statuses, ok := want[h]; ok {
				want[h] = append(statuses, it.Status)
			}
		}
	}
	if after, _ := s.heldAccounts(); !slices.Equal(entries, after) {
		return nil, ErrAccountsChanged
	}
	for h, statuses := range want {
		switch {
		case slices.Contains(statuses, "downloaded"):
			out[h] = HeldReady
		case complete && len(statuses) == 0:
			out[h] = HeldMissing
		case complete && len(statuses) == 1 && rdFailed(statuses[0]):
			out[h] = HeldMissing
		default:
			out[h] = HeldUnknown
		}
	}
	return out, nil
}

// heldAccounts returns every enabled debrid account, including one whose
// provider could not be built, and whether every enabled account in the
// settings is among them (an invalid one is not).
func (s *Service) heldAccounts() ([]*entry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	all := true
	invalid := s.cfg.InvalidProviderIndexes()
	for i, pc := range s.cfg.Providers {
		if pc.Enabled && invalid[i] {
			all = false
		}
	}
	var out []*entry
	for _, e := range s.entries {
		if e.config().Enabled {
			out = append(out, e)
		}
	}
	return out, all
}

// rdFailed reports a Real-Debrid torrent status that never becomes ready.
func rdFailed(status string) bool {
	switch status {
	case "magnet_error", "error", "virus", "dead":
		return true
	}
	return false
}
