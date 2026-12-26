package availability

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

type publishedEvidenceReader interface {
	PublishedDiscoveryEvidence(context.Context, []core.RatingKey, []core.RatingKey, core.Filter) (map[core.RatingKey]core.PublishedDiscoveryEvidence, error)
}

type publishedEvidenceMemoKey struct{}

type publishedEvidenceScope struct {
	memo                 *core.SearchMemo
	gateRevision         string
	visibilityGeneration uint64
}

// publishedEvidenceMemo is one policy's raw gate evidence for a request, by
// title. It remembers every series and release the request asked about, and a
// read that finds any of its own titles unread reads every remembered unread
// title at once.
type publishedEvidenceMemo struct {
	// reading is held while a batch is read. Reads that arrive meanwhile
	// remember their titles first, so the next batch takes all of them.
	reading sync.Mutex

	mu              sync.Mutex // guards the fields below
	checked         map[core.RatingKey]core.PublishedDiscoveryEvidence
	shows, releases []core.RatingKey // remembered, unread
	queued          map[core.RatingKey]bool
	pages           map[*core.PublishedShowPage]bool
}

// requestEvidenceMemoKey names the request memo entry holding a request's
// published evidence.
const requestEvidenceMemoKey = "availability:published-evidence"

// requestEvidenceMemo returns the request's evidence memo, shared by every
// context of one GET or HEAD, or nil outside a request.
func requestEvidenceMemo(ctx context.Context) *core.SearchMemo {
	if !reqmemo.Active(ctx) {
		return nil
	}
	memo, _ := reqmemo.Do(ctx, requestEvidenceMemoKey, func() (*core.SearchMemo, error) {
		return &core.SearchMemo{}, nil
	})
	return memo
}

// readPublishedEvidence lets later checks in the same search or request
// reuse raw gate evidence. Title policy, scope, dates and playback pins are
// still evaluated for each projection. Fresh policy proofs use an unmarked
// context.
func (s *Service) readPublishedEvidence(ctx context.Context, reader publishedEvidenceReader, shows, releases []core.RatingKey, f core.Filter, input discoverySnapshot) (map[core.RatingKey]core.PublishedDiscoveryEvidence, error) {
	scope, _ := ctx.Value(publishedEvidenceMemoKey{}).(publishedEvidenceScope)
	if scope.memo == nil {
		return reader.PublishedDiscoveryEvidence(ctx, shows, releases, f)
	}
	id := fmt.Sprintf("published-discovery:%p:%s:%d:%s:%d:%d:%d:%d:%d:%t:%t:%t",
		s, scope.gateRevision, scope.visibilityGeneration, f.GatePolicy, f.GateRev, f.GateNow, f.ShowGateCutoff, f.EpisodeGateCutoff, f.GateSeedCutoff, f.GateShowAired, f.DigitalDiscovery, f.DigitalDateEvidence)
	value, ok := scope.memo.Load(id)
	if !ok {
		value = scope.memo.LoadOrStore(id, &publishedEvidenceMemo{checked: map[core.RatingKey]core.PublishedDiscoveryEvidence{}, queued: map[core.RatingKey]bool{}})
	}
	batch := value.(*publishedEvidenceMemo)
	batch.mu.Lock()
	remember := func(queue *[]core.RatingKey, keys []core.RatingKey) {
		for _, key := range keys {
			if _, done := batch.checked[key]; !done && !batch.queued[key] {
				batch.queued[key] = true
				*queue = append(*queue, key)
			}
		}
	}
	remember(&batch.shows, shows)
	remember(&batch.releases, releases)
	batch.mu.Unlock()

	batch.reading.Lock()
	defer batch.reading.Unlock()
	batch.mu.Lock()
	newShows, newReleases := batch.shows, batch.releases
	if len(newShows)+len(newReleases) > 0 {
		readShows := newShows
		if page := core.PublishedShowPageFrom(ctx); len(newShows) > 0 && len(newReleases) == 0 && page != nil && !batch.pages[page] {
			if batch.pages == nil {
				batch.pages = make(map[*core.PublishedShowPage]bool)
			}
			batch.pages[page] = true
			var extra []core.RatingKey
			seen := make(map[core.RatingKey]bool)
			for _, title := range page.Titles {
				if _, checked := batch.checked[title.Key]; checked || batch.queued[title.Key] || seen[title.Key] || !input.needsEvidence(title) {
					continue
				}
				seen[title.Key] = true
				extra = append(extra, title.Key)
			}
			if len(extra) > 0 {
				readShows = slices.Concat(newShows, extra)
			}
		}
		batch.mu.Unlock()
		found, err := reader.PublishedDiscoveryEvidence(ctx, readShows, newReleases, f)
		if err != nil && len(readShows) > len(newShows) && ctx.Err() == nil {
			// Keep the original read and its fallback independent of errors
			// on the additional page candidates.
			readShows = newShows
			found, err = reader.PublishedDiscoveryEvidence(ctx, newShows, newReleases, f)
		}
		if err != nil {
			// Nothing was read: the titles stay remembered for the next read.
			return nil, err
		}
		batch.mu.Lock()
		for _, keys := range [][]core.RatingKey{readShows, newReleases} {
			for _, key := range keys {
				batch.checked[key] = found[key]
				delete(batch.queued, key)
			}
		}
		batch.shows = slices.Delete(batch.shows, 0, len(newShows))
		batch.releases = slices.Delete(batch.releases, 0, len(newReleases))
		if len(readShows) > len(newShows) {
			// Another check may have queued one of the additional shows
			// while the page read was in flight.
			batch.shows = slices.DeleteFunc(batch.shows, func(key core.RatingKey) bool {
				_, checked := batch.checked[key]
				return checked
			})
		}
	}
	defer batch.mu.Unlock()
	found := make(map[core.RatingKey]core.PublishedDiscoveryEvidence, len(shows)+len(releases))
	for _, keys := range [][]core.RatingKey{shows, releases} {
		for _, key := range keys {
			found[key] = batch.checked[key]
		}
	}
	return found, nil
}
