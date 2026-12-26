package usenet

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/sockerr"
	"github.com/braedonsaunders/ether/internal/speedtest"
)

type speedArticle struct {
	id     string
	groups []string
}

func speedArticles(ctx context.Context, doc *nzb.NZB, attempted map[string]struct{}) []speedArticle {
	// Use distinct articles across the release and cap even season packs.
	const maxArticles = 32768
	var articles []speedArticle
	seen := make(map[string]struct{})
	for _, file := range doc.Files {
		if ctx.Err() != nil {
			return nil
		}
		if file == nil {
			continue
		}
		for _, seg := range file.Segments {
			id, err := normalizeMessageID(seg.MessageID)
			if err != nil {
				continue
			}
			if _, found := attempted[id]; found {
				continue
			}
			if _, found := seen[id]; found {
				continue
			}
			seen[id] = struct{}{}
			articles = append(articles, speedArticle{id, file.Groups})
			if len(articles) == maxArticles {
				return articles
			}
		}
	}
	return articles
}

type speedReads struct {
	start, end                                                  time.Duration
	bytes                                                       int64
	admitted, attempted, readers, opened, refused, hits, misses int
	usableMisses                                                int
	spare, yielded, failed                                      bool
}

// SpeedTest measures uncached BODY reads on exactly one saved provider.
func (f *Fetcher) SpeedTest(ctx context.Context, id string, docs []*nzb.NZB, playback bool, expected ...config.UsenetProvider) speedtest.Result {
	var p *pool
	f.mu.RLock()
	for _, candidate := range f.pools {
		if candidate.cfg.ID == id {
			p = candidate
			break
		}
	}
	f.mu.RUnlock()
	r := speedtest.Result{Status: "unavailable", SpareOnly: playback}
	if p == nil || (len(expected) > 0 && !sameIgnoringBackbone(p.cfg, expected[0])) {
		return r
	}
	if p.brk.idleAllowed() != nil {
		r.Status = "paused"
		return r
	}
	start := time.Now()
	deadline := start.Add(speedtest.Duration)
	testCtx, stop := context.WithDeadline(ctx, deadline)
	defer stop()
	attempted := make(map[string]struct{})
	addDiagnostics := func(run speedReads, articles []speedArticle) {
		for _, article := range articles[:run.attempted] {
			attempted[article.id] = struct{}{}
		}
		r.Opened += run.opened
		r.Refused += run.refused
		r.Misses += run.misses
		r.SpareOnly = r.SpareOnly || run.spare || run.yielded
		if run.admitted > 0 {
			r.Seconds = time.Since(start).Seconds()
		}
	}

	for _, doc := range docs {
		if testCtx.Err() != nil {
			break
		}
		if doc == nil {
			continue
		}
		articles := speedArticles(testCtx, doc, attempted)
		if len(articles) < 2 {
			continue
		}
		// Verify a spread of articles with BODY. STAT can return 223 for
		// articles the provider won't deliver. Keep probed IDs out of the
		// transfer so the rate doesn't depend on warming them at the server.
		n := max(1, min(8, len(articles)/2))
		probe := make([]speedArticle, 0, n)
		rest := articles[:0]
		for i, a := range articles {
			if len(probe) < n && i == len(probe)*len(articles)/n {
				probe = append(probe, a)
			} else {
				rest = append(rest, a)
			}
		}
		run := p.readSpeedArticles(testCtx, deadline, probe, 1, playback, n/2+1)
		addDiagnostics(run, probe)
		switch {
		case run.yielded || run.admitted == 0:
			r.Status = "busy"
			return r
		case run.misses > n/2:
			r.Status = "sample_missing"
			continue
		case run.hits+run.misses < n || run.hits == 0:
			r.Status = "unavailable"
			return r
		}
		run = p.readSpeedArticles(testCtx, deadline, rest, p.sem.stats().Size, playback, 0)
		addDiagnostics(run, rest)
		switch {
		case run.admitted == 0 || (run.yielded && run.readers == 0):
			r.Status = "busy"
			return r
		case run.usableMisses > run.hits:
			r.Status = "sample_missing"
		case ctx.Err() != nil || run.hits == 0 || run.readers == 0:
			r.Status = "unavailable"
			return r
		default:
			r.FinishTransfer("ok", run.bytes, run.end-run.start, run.readers)
			return r
		}
	}
	return r
}

func (p *pool) readSpeedArticles(ctx context.Context, deadline time.Time, articles []speedArticle, workers int, playback bool, missLimit int) speedReads {
	var run speedReads
	var wg sync.WaitGroup
	var next atomic.Int64
	goRead := make(chan struct{})
	results := make([]speedReads, min(workers, len(articles)))
	state := p.sem.stats()
	reserve := 0
	if playback || state.InUse > 0 {
		reserve = 1
		run.spare = true
	}

	for i := range results {
		worker, cancel := context.WithCancel(ctx)
		if !p.sem.trySpeedTest(&cancel, reserve) {
			cancel()
			state := p.sem.stats()
			run.spare = run.spare || state.InUse > run.admitted ||
				state.Waiting != [numPriorities]int{}
			break
		}
		run.admitted++
		wg.Go(func() {
			defer cancel()
			<-goRead
			local := &results[i]
			defer func() {
				local.yielded = worker.Err() == context.Canceled && ctx.Err() == nil
			}()
			c, fresh, err := p.checkout(worker, core.PriorityLive, false)
			if err != nil {
				p.sem.doneSpeedTest(&cancel)
				p.sem.Release(core.PriorityLive)
				if speedConnectionRefused(err) {
					local.refused++
				}
				return
			}
			defer func() {
				p.sem.doneSpeedTest(&cancel)
				p.put(c, core.PriorityLive)
			}()
			if fresh {
				local.opened++
			}
			for worker.Err() == nil {
				if p.brk.idleAllowed() != nil {
					return
				}
				i := int(next.Add(1) - 1)
				if i >= len(articles) {
					return
				}
				started := speedTransferTime()
				n, err := p.readSpeedBody(worker, c, articles[i])
				expired := speedtest.ReachedDeadline(worker, deadline, err)
				if n > 0 && (err == nil || expired) {
					if local.bytes == 0 {
						local.start = started
					}
					local.bytes += n
				}
				local.end = speedTransferTime()
				switch {
				case err == nil:
					if n > 0 {
						local.hits++
					}
					p.brk.bodyOK(c.recoveryProbe)
					c.recoveryProbe = 0
				case errors.Is(err, ErrNoSuchArticle):
					local.misses++
					p.commandFailed(c, err, !fresh, worker)
					if local.misses == missLimit {
						return
					}
				default:
					if speedConnectionRefused(err) {
						local.refused++
					}
					local.failed = !expired
					p.commandFailed(c, err, !fresh, worker)
					return
				}
				fresh = false
			}
		})
	}
	close(goRead)
	wg.Wait()
	run.attempted = int(min(next.Load(), int64(len(articles))))
	for _, local := range results[:run.admitted] {
		run.yielded = run.yielded || local.yielded
		run.opened += local.opened
		run.refused += local.refused
		run.misses += local.misses
		if local.failed || local.yielded {
			continue
		}
		run.end = max(run.end, local.end)
		run.hits += local.hits
		run.usableMisses += local.misses
		if local.bytes > 0 {
			if run.readers == 0 || local.start < run.start {
				run.start = local.start
			}
			run.readers++
			run.bytes += local.bytes
		}
	}
	return run
}

func speedConnectionRefused(err error) bool {
	return errors.Is(err, ErrServiceUnavailable) || sockerr.IsConnRefused(err)
}

func (p *pool) readSpeedBody(ctx context.Context, c *Conn, a speedArticle) (n int64, err error) {
	if p.o.UseGroup && len(a.groups) > 0 && !slices.Contains(a.groups, c.CurrentGroup()) {
		if err := c.Group(ctx, a.groups[0]); err != nil && !errors.Is(err, ErrNoSuchGroup) {
			return 0, err
		}
	}
	wire := newBodyWire(c)
	span := beginBodySpan(ctx, p, core.PriorityLive, false)
	defer func() { span.end(ctx, &wire, nil, 0, err) }()
	reader, err := c.Body(ctx, a.id)
	if err != nil {
		return 0, err
	}
	n, err = io.Copy(io.Discard, reader)
	if closeErr := reader.Close(); err == nil {
		err = closeErr
	}
	return n, err
}
