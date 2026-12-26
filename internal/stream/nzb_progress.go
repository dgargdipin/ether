package stream

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

type earlyNZBStatsKey struct{}

type earlyNZBStats struct {
	present sync.Map
	bodies  sync.Map // at most one media article and one PAR2 article
}

type openingArticle struct {
	id   string
	done chan struct{}
	data []byte
	part core.ArticlePart
}

func openingArticleFor(ctx context.Context, id string) *openingArticle {
	early, _ := ctx.Value(earlyNZBStatsKey{}).(*earlyNZBStats)
	if early != nil {
		if head, ok := early.bodies.Load(id); ok {
			return head.(*openingArticle)
		}
	}
	return nil
}

// completedOpeningSegment shares only a completed, validated article. A slow
// or failed speculative read leaves the regular provider path available.
func (e *Engine) completedOpeningSegment(pf *postedFile, slot int, head *openingArticle) *segData {
	select {
	case <-head.done:
		if len(head.data) > 0 && pf.validateArticleIdentity(slot, head.data, head.part) == nil {
			seg, err := e.normalize(pf, slot, head.data, head.part)
			if err == nil {
				seg.tag(head.id)
				seg.fetchedBy(nil) // fetched while opening, for no session yet
				return seg
			}
		}
	default:
	}
	return nil
}

func openingSTATPresent(ctx context.Context, id string) bool {
	early, _ := ctx.Value(earlyNZBStatsKey{}).(*earlyNZBStats)
	if early == nil {
		return false
	}
	_, ok := early.present.Load(id)
	return ok
}

// BeginNZBOpening gives one actual Play candidate a bounded connection and
// article head start. Only a positive answer for the exact message ID can count
// toward the normal sample. Missing and undecided IDs follow normal health
// checks, including alternate and repair handling.
func (e *Engine) BeginNZBOpening(ctx context.Context, releaseID string) (context.Context, func()) {
	warm, ok := e.fetcher.(interface{ WarmPlayConnection(context.Context) error })
	if !ok {
		return ctx, func() {}
	}
	type article struct {
		id       string
		postedAt time.Time
		head     *openingArticle
	}
	mediaBody := make(chan article, 1)
	par2Body := make(chan article, 1)
	stat := make(chan article, 1)
	state := &earlyNZBStats{}
	work, cancel := context.WithTimeout(ctx, 4*time.Second)
	ref := logredact.Fingerprint(releaseID)
	started := time.Now()
	var workers sync.WaitGroup
	workers.Go(func() {
		err := warm.WarmPlayConnection(work)
		e.log.DebugContext(work, "cold Usenet connection warm", "release_ref", ref,
			"dial_ms", time.Since(started).Milliseconds(), "outcome", logredact.ErrorKind(err))
	})
	// Each opening request can start as soon as its ID is known. A STAT,
	// a PAR2 read, or a connection warm-up must not occupy the media lane.
	fetchBody := func(queue <-chan article) {
		select {
		case a := <-queue:
			at := time.Now()
			data, part, err := e.fetcher.BodyPart(core.WithPostedAt(work, a.postedAt), a.id, nil, core.PriorityReadahead)
			if err == nil {
				state.present.Store(a.id, struct{}{})
				a.head.data, a.head.part = data, part
			}
			close(a.head.done)
			e.log.DebugContext(work, "cold Usenet opening BODY", "release_ref", ref,
				"start_ms", at.Sub(started).Milliseconds(), "body_ms", time.Since(at).Milliseconds(),
				"outcome", logredact.ErrorKind(err))
		case <-work.Done():
		}
	}
	workers.Go(func() { fetchBody(mediaBody) })
	workers.Go(func() { fetchBody(par2Body) })
	workers.Go(func() {
		select {
		case a := <-stat:
			at := time.Now()
			present, err := e.fetcher.Stat(core.WithPostedAt(work, a.postedAt), a.id)
			if present && err == nil {
				state.present.Store(a.id, struct{}{})
			}
			e.log.DebugContext(work, "cold Usenet opening STAT", "release_ref", ref,
				"start_ms", at.Sub(started).Milliseconds(), "stat_ms", time.Since(at).Milliseconds(),
				"present", present, "outcome", logredact.ErrorKind(err))
		case <-work.Done():
		}
	})
	ctx = context.WithValue(ctx, earlyNZBStatsKey{}, state)
	var mediaOffered atomic.Int32
	var par2Offered atomic.Bool
	ctx = core.WithNZBSegmentObserver(ctx, func(id string, postedAt time.Time, par2 bool) {
		var n int32
		if par2 {
			if !par2Offered.CompareAndSwap(false, true) {
				return
			}
		} else if n = mediaOffered.Add(1); n > 2 {
			return
		}
		a := article{id: id, postedAt: postedAt}
		queue := stat
		if par2 || n == 1 {
			queue = mediaBody
			if par2 {
				queue = par2Body
			}
			a.head = &openingArticle{id: id, done: make(chan struct{})}
			if _, exists := state.bodies.LoadOrStore(id, a.head); exists {
				return
			}
		}
		select {
		case queue <- a:
		case <-work.Done():
		}
	})
	return ctx, func() {
		cancel()
		workers.Wait()
	}
}
