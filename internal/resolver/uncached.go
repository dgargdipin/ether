package resolver

import (
	"context"
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/store"
)

// downloadQueuer is an indexer that can send an uncached torrent release to
// the owner's debrid service to download (debrid.Indexer).
type downloadQueuer interface {
	QueueDownload(ctx context.Context, rel core.Release) ([]byte, error)
}

// usenetInventory reports whether a Usenet provider is set up
// (debrid.Indexer).
type usenetInventory interface {
	UsenetReady() bool
}

// maxQueueAttempts bounds how many releases one resolve offers for
// download when the debrid service refuses the best ones.
const maxQueueAttempts = 3

// uncachedOutcome settles a resolve with confirmed cache misses, deferred
// torrent checks, title mismatches, or confirmed broken Usenet releases.
// Deferred checks contribute no cache evidence. If a list lookup was deferred
// and there are no confirmed misses, ask the player to retry.
//
// With cached-only on (or for a warm-up, which never starts downloads) the
// answer is a *core.UncachedError. With it off, the best uncached release in
// ranked order is sent to download through the indexer (QueueDownload): the
// answer then wraps core.ErrDownloadQueued, or core.ErrDownloadRefused /
// core.ErrDownloadLimit when the service would not take it; a release the
// provider turns out to hold plays at once (index >= 0). The trace error
// says the same thing the player is told, for Releases › History.
func (s *Service) uncachedOutcome(ctx context.Context, ranked []candidate, results []core.Release, tr *Trace) (index int, payload []byte, err error, ok bool) {
	var uncached []int
	usenetTried := false
	var lookupDeferred error
	var wrongContent error
	for i, c := range ranked {
		ct := &tr.Candidates[c.trace]
		if !ct.Attempted || !ct.Rejected {
			continue
		}
		switch {
		case errors.Is(ct.err, core.ErrDebridAddPaced):
			continue // no provider answer for this candidate
		case ct.err != nil && errors.Is(ct.err, core.ErrNotCached):
			if protocolOf(c.rel) == core.ProtocolTorrent {
				uncached = append(uncached, i)
			}
		case debrid.IsListLookupDeferred(ct.err):
			lookupDeferred = ct.err
		case errors.Is(ct.err, core.ErrWrongContent) && !errors.Is(ct.err, core.ErrTrackNotInRelease):
			if wrongContent == nil {
				wrongContent = ct.err
			}
		case protocolOf(c.rel) == core.ProtocolUsenet && (ct.err == nil || permanentFailure(ct.err)):
			usenetTried = true // unhealthy or missing articles
		default:
			return -1, nil, nil, false
		}
	}
	if ctx.Err() != nil || core.PlaybackAudioSearch(ctx).Remaining() >= 0 {
		return -1, nil, nil, false
	}
	if len(uncached) == 0 {
		if lookupDeferred != nil {
			tr.Err = lookupDeferred.Error()
			return -1, nil, fmt.Errorf("%w: %w", core.ErrDownloadWaiting, lookupDeferred), true
		}
		if wrongContent != nil && !usenetTried {
			tr.Err = core.CopyTitleMismatchMessage
			return -1, nil, wrongContent, true
		}
		return -1, nil, nil, false
	}
	usenet := ""
	if inv, ok := s.indexer.(usenetInventory); ok && inv.UsenetReady() {
		usenet = core.UsenetNone
		for _, r := range results {
			if protocolOf(r) == core.ProtocolUsenet {
				usenet = core.UsenetFailed
				break
			}
		}
		if usenetTried {
			usenet = core.UsenetFailed
		}
	}
	var errs []error
	var queueable []int
	allPrivate := true
	for _, i := range uncached {
		ct := &tr.Candidates[ranked[i].trace]
		errs = append(errs, ct.err)
		rel := ranked[i].rel
		if (rel.Private || errors.Is(ct.err, core.ErrPrivateUncached)) &&
			!rel.HasTorrentDownloadSource() {
			continue
		}
		allPrivate = false
		queueable = append(queueable, i)
	}
	out := &core.UncachedError{Err: errors.Join(errs...), CachedOnly: s.cachedOnly(), Usenet: usenet}

	if allPrivate {
		tr.Err = uncachedSummary(out, nil, true)
		return -1, nil, out, true
	}

	q, canQueue := s.indexer.(downloadQueuer)
	if out.CachedOnly || core.IsBackgroundCheck(ctx) || core.IsSpeculative(ctx) || core.IndexerPurpose(ctx) == core.IndexerPurposeWarmup {
		tr.Err = uncachedSummary(out, nil, false)
		return -1, nil, out, true
	}
	if !canQueue {
		out.Err = fmt.Errorf("%w: download queuing is unavailable", core.ErrDownloadRefused)
		tr.Err = uncachedSummary(out, out.Err, false)
		return -1, nil, out, true
	}
	var refused []error
	var hold error
	addDeferred := false
	for n, i := range queueable {
		if n == maxQueueAttempts {
			break
		}
		rel := ranked[i].rel
		if tr.TitleKey != 0 {
			rel.QueueTitleKey = tr.TitleKey
		}
		b, qerr := q.QueueDownload(ctx, rel)
		ct := &tr.Candidates[ranked[i].trace]
		if qerr == nil {
			ct.Rejected, ct.Healthy, ct.err = false, true, nil
			ct.Reason = "cached on the debrid service when sent to download"
			return i, b, nil, true
		}
		if ctx.Err() != nil {
			return -1, nil, ctx.Err(), true
		}
		if !errors.Is(qerr, core.ErrDebridAddPaced) {
			ct.Reason = qerr.Error()
		}
		if errors.Is(qerr, core.ErrDownloadQueued) {
			out.Err = qerr
			tr.Err = uncachedSummary(out, qerr, false)
			return -1, nil, out, true
		}
		switch {
		case errors.Is(qerr, core.ErrDebridAddPaced), debrid.IsListLookupDeferred(qerr):
			addDeferred = true
			if errors.Is(ct.err, core.ErrDownloadLimit) {
				refused = append(refused, ct.err)
			}
			continue
		case errors.Is(qerr, core.ErrDebridThrottled):
			hold = qerr
			continue
		}
		refused = append(refused, qerr)
		if errors.Is(qerr, core.ErrDownloadLimit) {
			// The account takes no new download at all: another release
			// would only get the same answer.
			break
		}
	}
	if len(refused) == 0 {
		if hold != nil {
			tr.Err = hold.Error()
			return -1, nil, hold, true
		}
		if addDeferred {
			tr.Err = core.ErrDownloadWaiting.Error()
			return -1, nil, core.ErrDownloadWaiting, true
		}
	}
	out.Err = errors.Join(refused...)
	if !errors.Is(out.Err, core.ErrDownloadRefused) {
		// Nothing was refused by a provider (a transient add failure):
		// still a refusal from the viewer's point of view.
		out.Err = fmt.Errorf("%w: %w", core.ErrDownloadRefused, out.Err)
	}
	tr.Err = uncachedSummary(out, out.Err, false)
	return -1, nil, out, true
}

// Preparation delays describe the attempt without ruling out the release.
func rejectsCandidate(err error) bool {
	return !errors.Is(err, core.ErrPreparing) && !store.IsDatabaseWriteContention(err) &&
		!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, core.ErrPlaybackSourceTimeout)
}

func candidateErrorReason(err error) string {
	if errors.Is(err, core.ErrDebridAddPaced) {
		return core.CopyCheckTimeoutMessage
	}
	if errors.Is(err, core.ErrNotMediaFile) {
		return core.ReasonNotMediaFile
	}
	if errors.Is(err, core.ErrPrivateUncached) {
		return core.PrivateTorrentReason
	}
	return err.Error()
}

// uncachedSummary is the history line for an uncached outcome.
func uncachedSummary(e *core.UncachedError, queued error, privateOnly bool) string {
	var msg string
	switch {
	case privateOnly:
		msg = core.PrivateTorrentReason
	case queued != nil && errors.Is(queued, core.ErrDownloadQueued):
		msg = "not cached on the debrid service: " + queued.Error()
	case queued != nil && errors.Is(queued, core.ErrStoredLimit):
		msg = "not cached, and the debrid account holds as many items as it may store: nothing was sent to download"
	case queued != nil && errors.Is(queued, core.ErrDownloadLimit):
		msg = "not cached, and the debrid account is at its active-download limit: nothing was sent to download"
	case queued != nil:
		msg = "not cached, and the debrid service did not take it to download: " + queued.Error()
	case e.CachedOnly:
		msg = "not cached by any debrid provider (Cached torrents only is on)"
	default:
		msg = "not cached by any debrid provider"
	}
	switch e.Usenet {
	case core.UsenetNone:
		msg += "; Usenet found no release"
	case core.UsenetFailed:
		msg += "; the Usenet releases found failed"
	}
	return msg
}
