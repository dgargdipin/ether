package experience

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type continuePage struct {
	want  int
	admit func([]core.Title, map[core.RatingKey]core.WatchStatus) []core.Title
}

type continueWindowState interface {
	ContinueEpisodeAnchors(context.Context, int64, int) ([]core.HistoryEntry, error)
	ContinueSuccessorsBefore(context.Context, int64, time.Time, []core.RatingKey) (bool, error)
}

// AdmittedPage selects a mixed Continue Watching page. The caller supplies
// its remaining order-preserving admission checks and counts any overflow
// item in want. Exact totals and collection sorting use Row instead.
func (c Continue) AdmittedPage(ctx context.Context, viewer *core.User, want int, admit func([]core.Title, map[core.RatingKey]core.WatchStatus) []core.Title) ([]core.Title, map[core.RatingKey]core.WatchStatus) {
	items, state, _ := c.readCandidates(ctx, viewer, "", 0, true, false, &continuePage{want: want, admit: admit})
	return candidateTitles(items), state
}

func (c Continue) selectContinuePage(ctx context.Context, viewer *core.User, resumes []core.Title, state map[core.RatingKey]core.WatchStatus, unrestricted bool, page continuePage) []ContinueCandidate {
	history := c.nextHistory(ctx, viewer)
	selected := func(combined []core.Title) []ContinueCandidate {
		candidates := c.finishCandidates(ctx, viewer, "", resumes, combined[len(resumes):], state, unrestricted, true)
		items := page.admit(candidateTitles(candidates), state)
		if page.want > 0 {
			items = items[:min(len(items), page.want)]
		}
		roles := make(map[core.RatingKey]bool, len(candidates))
		for _, candidate := range candidates {
			roles[candidate.Title.Key] = candidate.Resume
		}
		out := make([]ContinueCandidate, 0, len(items))
		for _, title := range items {
			out = append(out, continueCandidate(title, roles[title.Key]))
		}
		return out
	}

	source, ok := c.State.(continueWindowState)
	if !ok || c.continueAnchorShows == nil || c.NextEpisodes == nil || c.IndexedHome == nil ||
		!c.IndexedHome(ctx) || page.want <= 0 || page.want >= len(history) {
		return selected(c.advanceHistory(ctx, viewer, resumes, state, history))
	}
	shows, ok := c.pageAnchorShows(ctx, history)
	if !ok {
		return selected(c.advanceHistory(ctx, viewer, resumes, state, history))
	}

	// The lightweight anchor window stays intact. Start the expensive
	// successor walk with a page-sized batch and use disjoint batches to
	// refill when the candidate or surface filters leave the page short.
	combined := resumes
	size := min(page.want*2, len(history))
	for start := 0; start < len(history) && ctx.Err() == nil; {
		end := min(start+size, len(history))
		combined = c.advanceHistory(ctx, viewer, combined, state, history[start:end])
		items := selected(combined)
		if end == len(history) || c.pageCoversHistoryTail(ctx, viewer, source, page.want, items, combined, state, history[end].ViewedAt, shows[end:]) {
			return items
		}
		start = end
		size *= 2
	}
	return selected(combined)
}

func (c Continue) pageAnchorShows(ctx context.Context, history []core.HistoryEntry) ([]core.RatingKey, bool) {
	keys := make([]core.RatingKey, len(history))
	for i, anchor := range history {
		keys[i] = anchor.Key
	}
	stored, err := c.continueAnchorShows(ctx, keys)
	if err != nil {
		return nil, false
	}
	shows := make([]core.RatingKey, len(history))
	seen := make(map[core.RatingKey]bool, len(history))
	for i, anchor := range history {
		// The state projection, grouped walk and stored successor walk must
		// agree on distinct shows before separate batches are equivalent.
		show := anchor.Key.Parent().Parent()
		if anchor.Snapshot != nil && anchor.Snapshot.ShowKey != 0 {
			show = anchor.Snapshot.ShowKey
		}
		if !anchor.Completed || show == 0 || show != stored[anchor.Key] || seen[show] {
			return nil, false
		}
		shows[i], seen[show] = show, true
	}
	return shows, true
}

func (c Continue) pageCoversHistoryTail(ctx context.Context, viewer *core.User, source continueWindowState, want int, items []ContinueCandidate, combined []core.Title,
	state map[core.RatingKey]core.WatchStatus, nextAnchor time.Time, tailShows []core.RatingKey) bool {
	if len(items) < want {
		return false
	}
	cutoff := state[items[0].Title.Key].LastViewedAt
	for _, item := range items[1:want] {
		if viewed := state[item.Title.Key].LastViewedAt; viewed.Before(cutoff) {
			cutoff = viewed
		}
	}
	// Use a strict comparison. Equal view dates still have update-time and
	// key tie breakers, and older favorite shows can rank ahead of the page.
	if !nextAnchor.Before(cutoff) {
		return false
	}
	if c.FavoriteShowsFor != nil {
		favorites, err := c.FavoriteShowsFor(ctx, viewer, tailShows)
		if err != nil || len(favorites) != 0 {
			return false
		}
	}
	accounted := make([]core.RatingKey, 0, len(combined))
	for _, title := range combined {
		accounted = append(accounted, title.Key)
	}
	before, err := source.ContinueSuccessorsBefore(ctx, viewer.ID, cutoff, accounted)
	return err == nil && before
}
