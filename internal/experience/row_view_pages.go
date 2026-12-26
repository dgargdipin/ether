package experience

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// ResolveRowViews shares hydration, current-policy proofs and receipt admission
// across a bounded home page. It never scans titles outside these visits.
func (s *RowViewService) ResolveRowViews(ctx context.Context, reqs []frontend.RowViewPageRequest) ([]frontend.RowViewPage, error) {
	pages, err := s.resolveRowViews(ctx, reqs, true)
	if errors.Is(err, viewerpolicy.ErrChanged) {
		return nil, ErrRowViewStale
	}
	return pages, err
}

func (s *RowViewService) ValidateRowViews(ctx context.Context, reqs []frontend.RowViewPageRequest) error {
	_, err := s.resolveRowViews(ctx, reqs, false)
	return err
}

func (s *RowViewService) resolveRowViews(ctx context.Context, reqs []frontend.RowViewPageRequest, issueReceipts bool) ([]frontend.RowViewPage, error) {
	if len(reqs) == 0 {
		return []frontend.RowViewPage{}, nil
	}
	if len(reqs) > 100 {
		return nil, ErrRowViewNotFound
	}
	first := reqs[0]
	u, err := s.viewer(ctx, first.Viewer, first.Device, first.Protocol)
	if err != nil {
		return nil, err
	}
	ids := make([]any, len(reqs))
	seen := map[string]bool{}
	for n, q := range reqs {
		if !reflect.DeepEqual(q.Viewer, first.Viewer) || q.Device != first.Device || q.Protocol != first.Protocol || q.ID == "" || q.Offset < 0 || q.Limit < 1 || q.Limit > 100 || seen[q.ID] {
			return nil, ErrRowViewNotFound
		}
		seen[q.ID] = true
		ids[n] = normalizeRowViewID(q.ID)
	}
	type record struct {
		snapshot RowViewSnapshot
		expires  int64
	}
	load := func(loadCtx context.Context, tx *sql.Tx) (map[string]record, error) {
		args := []any{u.ID, first.Device.ID, string(first.Protocol)}
		pending := s.pendingVisits(rowVisitScope{u.ID, first.Device.ID, string(first.Protocol)})
		out := make(map[string]record, len(ids))
		decode := func(id, payload string, expires int64) error {
			var rec record
			rec.expires = expires
			if expires <= s.o.Now().UnixMilli() || json.Unmarshal([]byte(payload), &rec.snapshot) != nil || rowtext.Locale(rec.snapshot.Locale) != rowtext.Locale(first.Device.Language) {
				return ErrRowViewStale
			}
			out[id] = rec
			return nil
		}
		var velaIDs []string
		for _, id := range ids {
			if strings.HasPrefix(id.(string), velaRowPrefix) {
				velaIDs = append(velaIDs, id.(string))
				continue
			}
			if row, ok := pendingVisitSnapshot(pending, id.(string)); ok {
				if err := decode(id.(string), row.payload, row.expires); err != nil {
					return nil, err
				}
			} else {
				args = append(args, id)
			}
		}
		if len(velaIDs) > 0 {
			rows, err := s.loadVelaRows(loadCtx, velaIDs, first)
			if err != nil {
				return nil, err
			}
			for _, id := range velaIDs {
				row := rows[id]
				if err := decode(id, row.payload, row.expires); err != nil {
					return nil, err
				}
			}
		}
		if len(args) > 3 {
			query := `SELECT snapshot,expires,payload FROM experience_row_views WHERE viewer_id=? AND device_id=? AND protocol=? AND snapshot IN (` + store.Placeholders(len(args)-3) + `)`
			var db rowVisitQueryer = s.o.DB
			if tx != nil {
				db = tx
				if store.DialectOf(s.o.DB) == store.Postgres {
					query += ` FOR SHARE`
				}
			}
			rows, err := db.QueryContext(loadCtx, query, args...)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			for rows.Next() {
				var id, payload string
				var expires int64
				if err := rows.Scan(&id, &expires, &payload); err != nil {
					return nil, err
				}
				if err := decode(id, payload, expires); err != nil {
					return nil, err
				}
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
		}
		if len(out) != len(ids) {
			return nil, ErrRowViewStale
		}
		return out, nil
	}
	records, err := load(ctx, nil)
	if err != nil {
		return nil, err
	}
	if s.o.ScopePlacement != nil {
		snap := records[ids[0].(string)].snapshot
		samePlacement := true
		for _, id := range ids[1:] {
			other := records[id.(string)].snapshot
			if other.Placement != snap.Placement || other.ViewID != snap.ViewID {
				samePlacement = false
				break
			}
		}
		if samePlacement {
			ctx = s.o.ScopePlacement(ctx, u, snap.Placement, snap.ViewID)
		}
	}
	var refs []core.NeutralEntryRef
	spans := make([]int, len(reqs)+1)
	totals := make([]int, len(reqs))
	for n, id := range ids {
		entries := records[id.(string)].snapshot.Entries
		q := reqs[n]
		if strings.HasPrefix(id.(string), velaRowPrefix) {
			// Vela's revision-scoped visits already hold ordered identities.
			// Enforce current title policy on exactly the page being offered;
			// a later cursor has to prove its own titles before it can serve.
			var page []core.NeutralEntryRef
			for _, ref := range entries {
				if !rowViewKindAllowed(q.Kinds, frontend.RowEntryKind(ref.Kind)) {
					continue
				}
				if totals[n] >= q.Offset && len(page) < q.Limit {
					page = append(page, ref)
				}
				totals[n]++
			}
			entries = page
		}
		refs = append(refs, entries...)
		spans[n+1] = len(refs)
	}
	validate := func(active *core.User, current bool) ([]frontend.RowEntry, error) {
		policyCtx := ctx
		var e error
		if s.o.PreparePolicy != nil {
			policyCtx, e = s.o.PreparePolicy(policyCtx, active)
			if e != nil {
				return nil, e
			}
		}
		if current {
			policyCtx = context.WithValue(policyCtx, rowViewPolicyPreflightKey{}, &rowViewPolicyPreflight{})
		}
		if s.o.PrepareSnapshots != nil && len(ids) > 0 {
			snaps := make([]RowViewSnapshot, len(ids))
			for i, id := range ids {
				snaps[i] = records[id.(string)].snapshot
			}
			policyCtx, e = s.o.PrepareSnapshots(policyCtx, active, snaps)
			if e != nil {
				return nil, e
			}
		}
		for _, id := range ids {
			if !s.o.ValidRow(policyCtx, active, first.Device, first.Protocol, records[id.(string)].snapshot) {
				return nil, ErrRowViewStale
			}
		}
		return s.resolveAll(policyCtx, active, first.Device, first.Protocol, refs)
	}
	if !issueReceipts {
		if _, err := validate(u, true); err != nil {
			return nil, err
		}
		_, err := load(ctx, nil)
		return nil, err
	}
	resolved, err := validate(u, false)
	if err != nil {
		return nil, err
	}
	pages := make([]frontend.RowViewPage, len(reqs))
	var subjects []ReceiptSubject
	offsets := make([]int, len(reqs))
	for n, q := range reqs {
		rec := records[ids[n].(string)]
		snap := rec.snapshot
		entries := resolved[spans[n]:spans[n+1]]
		total := totals[n]
		start := min(q.Offset, total)
		end := start + len(entries)
		if !strings.HasPrefix(ids[n].(string), velaRowPrefix) {
			filtered := make([]frontend.RowEntry, 0, len(entries))
			for _, entry := range entries {
				if rowViewKindAllowed(q.Kinds, entry.Kind) {
					filtered = append(filtered, entry)
				}
			}
			total = len(filtered)
			start = min(q.Offset, total)
			end = start + min(q.Limit, total-start)
			entries = filtered[start:end]
		}
		// ResolveAll copies the entries for each occurrence in the visit.
		for i := range entries {
			entries[i].Handle = ""
		}
		description := &frontend.RowViewDescription{
			RowView:    frontend.RowView{ID: q.ID, Key: snap.Row.ID, Title: snap.Row.Title, Kind: snap.Row.Kind, Purpose: snap.Row.Purpose, Layout: snap.Row.Layout, Rank: snap.Row.Rank, ExpiresAt: time.UnixMilli(rec.expires)},
			Collection: snap.Row.Collection, Placement: snap.Placement, ViewID: snap.ViewID, Tab: snap.Tab, Item: snap.Item,
		}
		page := frontend.RowViewPage{Description: description, ExpiresAt: time.UnixMilli(rec.expires), RankedTop10: snap.Row.RankedTop10 || snap.Row.Layout.RankedTop10, Total: total, TotalExact: !snap.Truncated, Truncated: snap.Truncated, More: end < total, Entries: entries}
		pages[n] = page
		offsets[n] = len(subjects)
		if len(page.Entries) == 0 {
			continue
		}
		imp := &core.NeutralImpression{RowID: snap.Row.ID, Kind: snap.Row.Kind, Title: snap.Row.Title, Purpose: snap.Row.Purpose, Rank: snap.Row.Rank, Situation: snap.Situation, Collection: snap.Row.Collection, Placement: string(snap.Placement), ViewID: snap.ViewID, Item: snap.Item}
		for _, entry := range page.Entries {
			imp.Entries = append(imp.Entries, core.NeutralEntryRef{Kind: string(entry.Kind), ID: entryIdentity(entry), Watchlist: entry.Watchlist, DetailCollectionMember: entry.DetailCollectionMember})
			if entry.Title != nil {
				imp.Items = append(imp.Items, entry.Title.Key)
			}
		}
		subjects = append(subjects, ReceiptSubject{Kind: "row", ID: snap.Row.ID, Purpose: snap.Row.Purpose, Rank: snap.Row.Rank, Impression: imp})
		for _, entry := range page.Entries {
			subjects = append(subjects, ReceiptSubject{Kind: string(entry.Kind), ID: fmt.Sprintf("%s/%s/%s", snap.Row.ID, entry.Kind, entryIdentity(entry)), Purpose: snap.Row.Purpose, Rank: snap.Row.Rank, Impression: imp})
		}
	}
	current := func() bool {
		if _, e := load(ctx, nil); e != nil {
			return false
		}
		active, e := s.viewer(ctx, u, first.Device, first.Protocol)
		if e != nil {
			return false
		}
		if _, e = validate(active, true); e != nil {
			return false
		}
		_, e = load(ctx, nil)
		return e == nil
	}
	if len(subjects) == 0 {
		if !current() {
			return nil, ErrRowViewStale
		}
		return pages, nil
	}
	expiry := time.Unix(s.o.Receipts.opts.Now().Add(s.o.Receipts.opts.TTL).Unix(), 0)
	// Use exactly the single-page keys, so a wire refresh or later row page
	// keeps its live receipts. The existing 512-page admission bound applies.
	reuse := first.Protocol == "vela" && s.o.Receipts.opts.Generation == nil
	keys := make([][32]byte, len(pages))
	var epoch int64
	var tokens []string
	if reuse {
		epoch, err = viewerpolicy.Read(ctx, s.o.DB)
		if err != nil {
			return nil, err
		}
		cachedTokens := make([]string, 0, len(subjects))
		allCached := true
		for n, q := range reqs {
			if len(pages[n].Entries) == 0 {
				continue
			}
			end := offsets[n] + len(pages[n].Entries) + 1
			b, e := json.Marshal([]any{u, q.Device.ID, q.Protocol, q.ID, q.Offset, q.Limit, q.Kinds, subjects[offsets[n]:end]})
			if e != nil {
				return nil, e
			}
			keys[n] = sha256.Sum256(b)
			s.receiptMu.Lock()
			cached, found := s.pageReceipts[keys[n]]
			s.receiptMu.Unlock()
			if !found || cached.expires <= s.o.Receipts.opts.Now().Unix() || cached.epoch != epoch {
				allCached = false
				continue
			}
			cachedTokens = append(cachedTokens, cached.tokens...)
			if time.Unix(cached.expires, 0).Before(expiry) {
				expiry = time.Unix(cached.expires, 0)
			}
		}
		if allCached {
			if !current() {
				return nil, ErrRowViewStale
			}
			after, e := viewerpolicy.Read(ctx, s.o.DB)
			if e != nil {
				return nil, e
			}
			if after != epoch {
				return nil, ErrRowViewStale
			}
			live, e := s.o.Receipts.receiptsLive(ctx, u.ID, first.Device.ID, first.Protocol, cachedTokens)
			if e != nil {
				return nil, e
			}
			if live {
				tokens = cachedTokens
			}
		}
	}
	if tokens == nil {
		expiry = time.Unix(s.o.Receipts.opts.Now().Add(s.o.Receipts.opts.TTL).Unix(), 0)
		tokens, err = s.o.Receipts.issueBatchChecked(ctx, u, first.Device, first.Protocol, subjects, current, func(fenceCtx context.Context, tx *sql.Tx) error { _, e := load(fenceCtx, tx); return e })
		if errors.Is(err, viewerpolicy.ErrChanged) {
			return nil, ErrRowViewStale
		}
		if err != nil {
			return nil, err
		}
		if reuse {
			s.receiptMu.Lock()
			if s.pageReceipts == nil {
				s.pageReceipts = make(map[[32]byte]rowPageReceipts)
			}
			for key, cached := range s.pageReceipts {
				if cached.expires <= s.o.Receipts.opts.Now().Unix() {
					delete(s.pageReceipts, key)
				}
			}
			for n := range pages {
				if len(pages[n].Entries) == 0 {
					continue
				}
				if _, exists := s.pageReceipts[keys[n]]; !exists && len(s.pageReceipts) >= 512 {
					continue
				}
				end := offsets[n] + len(pages[n].Entries) + 1
				s.pageReceipts[keys[n]] = rowPageReceipts{tokens: append([]string(nil), tokens[offsets[n]:end]...), expires: min(pages[n].ExpiresAt.Unix(), expiry.Unix()), epoch: epoch}
			}
			s.receiptMu.Unlock()
		}
	}

	for n := range pages {
		page := &pages[n]
		if len(page.Entries) == 0 {
			continue
		}
		page.ImpressionHandle = tokens[offsets[n]]
		for j := range page.Entries {
			page.Entries[j].Handle = tokens[offsets[n]+j+1]
		}
		if expiry.Before(page.ExpiresAt) {
			page.ExpiresAt = expiry
		}
	}
	return pages, nil
}

func rowViewKindAllowed(kinds []frontend.RowEntryKind, kind frontend.RowEntryKind) bool {
	return len(kinds) == 0 || slices.Contains(kinds, kind)
}
