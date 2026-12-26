package experience

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/lru"
)

const velaRowPrefix = "rv1."

type velaRowToken struct {
	Placement frontend.Placement
	View, Tab string
	Item      frontend.RatingKey
	Expires   int64
	RankedAt  time.Time
	RowTime   time.Time
	Digest    [32]byte
}

type rowViewCandidate struct {
	scope, payload        string
	rankedAt, rowRankedAt time.Time
}

func (s *RowViewService) useVelaRowTokens(protocol frontend.Protocol) bool {
	return protocol == "vela" && len(s.o.Receipts.opts.VelaRowKey) > 0
}

func velaRowDigest(snap RowViewSnapshot) [32]byte {
	snap.Situation.Now, snap.Row.Situation.Now = time.Time{}, time.Time{}
	data, _ := json.Marshal(snap)
	return sha256.Sum256(data)
}

func (s *RowViewService) rowTokenMAC(data []byte, req frontend.RowViewRequest) []byte {
	binding, _ := json.Marshal([]any{velaRowPrefix, req.Viewer.ID, req.Device.ID, req.Device.Language, req.Device.Platform, req.Device.Product, req.Device.DeviceName, req.Protocol})
	mac := hmac.New(sha256.New, s.o.Receipts.opts.VelaRowKey)
	_, _ = mac.Write(binding)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

// newVelaVisit signs a visit. pending marks a visit built while deferred
// work was unfinished; it is reused until that work settles (epoch).
func (s *RowViewService) newVelaVisit(req frontend.RowViewRequest, scope string, candidates []rowViewCandidate, pending bool, epoch uint64) ([]frontend.RowView, error) {
	now := s.o.Now()
	expires := now.Add(s.o.TTL).UnixMilli()
	manifestExpiry := expires
	var manifestRevision string
	views := make([]frontend.RowView, 0, len(candidates))
	s.visitMu.Lock()
	defer s.visitMu.Unlock()
	if s.velaRows == nil {
		s.velaRows = lru.New(lru.Options[string, storedVisit]{MaxCost: 32 << 20, Cost: func(key string, row storedVisit) int64 {
			return int64(len(key) + len(row.payload))
		}})
		s.velaRowIDs = lru.New(lru.Options[string, string]{MaxEntries: 4096})
		s.velaManifests = lru.New(lru.Options[string, velaVisitManifest]{MaxEntries: 512})
	}
	for _, candidate := range candidates {
		var snap RowViewSnapshot
		if err := json.Unmarshal([]byte(candidate.payload), &snap); err != nil {
			return nil, err
		}
		if len(views) == 0 {
			manifestRevision = snap.Revision
		}
		digest := velaRowDigest(snap)
		key := candidate.scope + string(digest[:])
		// Even a forced refresh can rebuild identical snapshots. Since
		// these candidates were just validated, keep their signed visits
		// and receipts through their original expiry.
		row := storedVisit{}
		if id, ok := s.velaRowIDs.Get(key); ok {
			row, _ = s.velaRows.Get(id)
		}
		if row.expires <= now.UnixMilli() {
			token := velaRowToken{req.Placement, req.ViewID, req.Tab, req.Item, expires, snap.Situation.Now, snap.Row.Situation.Now, digest}
			data, err := json.Marshal(token)
			if err != nil {
				return nil, err
			}
			id := velaRowPrefix + base64.RawURLEncoding.EncodeToString(append(data, s.rowTokenMAC(data, req)...))
			row = storedVisit{ref: manifestRow{Snapshot: id}, expires: expires, payload: candidate.payload}
			s.velaRows.Add(id, row)
			s.velaRowIDs.Add(key, id)
		}
		manifestExpiry = min(manifestExpiry, row.expires)
		views = append(views, frontend.RowView{ExpiresAt: time.UnixMilli(row.expires), ID: row.ref.Snapshot, Key: snap.Row.ID, Title: snap.Row.Title, Kind: snap.Row.Kind, Purpose: snap.Row.Purpose, Layout: snap.Row.Layout, Rank: snap.Row.Rank})
	}
	if len(views) > 0 {
		s.velaManifests.Add(scope, velaVisitManifest{views, manifestExpiry, pending, epoch, manifestRevision})
	} else {
		s.velaManifests.Remove(scope)
	}
	return views, nil
}

type velaVisitManifest struct {
	views    []frontend.RowView
	expires  int64
	pending  bool
	epoch    uint64
	revision string
}

// cachedVelaVisit returns the live manifest for scope.
func (s *RowViewService) cachedVelaVisit(scope string) (velaVisitManifest, bool) {
	s.visitMu.Lock()
	defer s.visitMu.Unlock()
	if s.velaManifests != nil {
		if entry, ok := s.velaManifests.Get(scope); ok && entry.expires > s.o.Now().UnixMilli() &&
			(!entry.pending || entry.epoch == frontend.HomeWorkEpoch()) {
			for _, view := range entry.views {
				if !s.velaRows.Contains(view.ID) {
					return velaVisitManifest{}, false
				}
			}
			return entry, true
		}
	}
	return velaVisitManifest{}, false
}

func (s *RowViewService) cachedVelaRow(id string) (storedVisit, bool) {
	s.visitMu.Lock()
	defer s.visitMu.Unlock()
	if s.velaRows == nil {
		return storedVisit{}, false
	}
	row, ok := s.velaRows.Get(id)
	return row, ok && row.expires > s.o.Now().UnixMilli()
}

func (s *RowViewService) openVelaRow(id string, req frontend.RowViewRequest) (velaRowToken, bool) {
	var token velaRowToken
	if !s.useVelaRowTokens(req.Protocol) || len(id) > 2048 || !strings.HasPrefix(id, velaRowPrefix) {
		return token, false
	}
	wire, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(id, velaRowPrefix))
	if err != nil || len(wire) <= sha256.Size {
		return token, false
	}
	data, mac := wire[:len(wire)-sha256.Size], wire[len(wire)-sha256.Size:]
	if !hmac.Equal(mac, s.rowTokenMAC(data, req)) || json.Unmarshal(data, &token) != nil || token.Expires <= s.o.Now().UnixMilli() {
		return token, false
	}
	return token, true
}

// A row token is portable between nodes. loadVelaRows rebuilds a lost visit
// once per placement and accepts only the exact content named by the token:
// the token's digest still has to match the rebuilt row before its original
// time and expiry can be restored, including on a node that never served the
// first page.
func (s *RowViewService) loadVelaRows(ctx context.Context, ids []string, first frontend.RowViewPageRequest) (map[string]storedVisit, error) {
	out := make(map[string]storedVisit, len(ids))
	base := frontend.RowViewRequest{Viewer: first.Viewer, Device: first.Device, Protocol: first.Protocol}
	type placement struct {
		kind      frontend.Placement
		view, tab string
		item      frontend.RatingKey
	}
	type missingRow struct {
		id    string
		token velaRowToken
	}
	missing := make(map[placement][]missingRow)
	for _, id := range ids {
		token, ok := s.openVelaRow(id, base)
		if !ok {
			return nil, ErrRowViewStale
		}
		if row, ok := s.cachedVelaRow(id); ok {
			out[id] = row
			continue
		}
		key := placement{token.Placement, token.View, token.Tab, token.Item}
		missing[key] = append(missing[key], missingRow{id, token})
	}
	for key, group := range missing {
		req := base
		req.Placement, req.ViewID, req.Tab, req.Item = key.kind, key.view, key.tab, key.item
		views, err := s.ListRowViews(ctx, req)
		if err != nil {
			return nil, err
		}
		byDigest := make(map[[32]byte]string, len(views))
		for _, view := range views {
			if token, ok := s.openVelaRow(view.ID, req); ok {
				if _, exists := byDigest[token.Digest]; !exists {
					byDigest[token.Digest] = view.ID
				}
			}
		}
		for _, miss := range group {
			row, ok := s.cachedVelaRow(byDigest[miss.token.Digest])
			if !ok {
				return nil, ErrRowViewStale
			}
			var snap RowViewSnapshot
			if err := json.Unmarshal([]byte(row.payload), &snap); err != nil {
				return nil, err
			}
			snap.Situation.Now, snap.Row.Situation.Now = miss.token.RankedAt, miss.token.RowTime
			payload, err := json.Marshal(snap)
			if err != nil {
				return nil, err
			}
			row = storedVisit{ref: manifestRow{Snapshot: miss.id}, expires: miss.token.Expires, payload: string(payload)}
			s.visitMu.Lock()
			s.velaRows.Add(miss.id, row)
			s.visitMu.Unlock()
			out[miss.id] = row
		}
	}
	return out, nil
}
