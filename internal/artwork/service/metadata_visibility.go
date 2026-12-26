package service

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// BatchVisibility lets the workers decide the source's discovery visibility
// for queued titles together; each job's own check reuses that decision. The
// source's availability filter must honour frontend.VisibilityDecisions.
// Configure before serving.
func (q *MetadataQueue) BatchVisibility(source Source) {
	q.mu.Lock()
	q.visibility = &source
	q.mu.Unlock()
}

func (q *MetadataQueue) prepareJobs(ready chan<- artworkMetadataJob) {
	defer q.workers.Done()
	for {
		select {
		case <-q.ctx.Done():
			return
		case first := <-q.jobs:
			q.mu.Lock()
			source := q.visibility
			q.mu.Unlock()

			jobs := []artworkMetadataJob{first}
			// An isolated job cannot warm multiple title keys. Dispatch it immediately.
			if source != nil && len(q.jobs) > 0 {
				jobs = q.collectVisibilityBatch(jobs)
				if q.ctx.Err() != nil {
					return
				}
				// Each job inherits the batch's decisions through its viewer
				// evidence, and jobContext supplies the job's own deadline.
				decisions := &frontend.VisibilityDecisions{}
				ctx, cancel := context.WithTimeout(frontend.WithVisibilityDecisions(q.ctx, decisions), 2*time.Second)
				source.warmMetadataVisibility(ctx, q.active, jobs)
				cancel()
			}
			for _, job := range jobs {
				select {
				case <-q.ctx.Done():
					return
				case ready <- job:
				}
			}
		}
	}
}

func (q *MetadataQueue) collectVisibilityBatch(jobs []artworkMetadataJob) []artworkMetadataJob {
	// A page can submit jobs in quick succession. Give it a short window to
	// join this batch, without delaying a full queue.
	timer := time.NewTimer(5 * time.Millisecond)
	defer timer.Stop()
	for len(jobs) < cap(q.jobs) {
		select {
		case job := <-q.jobs:
			jobs = append(jobs, job)
		case <-timer.C:
			return jobs
		case <-q.ctx.Done():
			return jobs
		}
	}
	return jobs
}

// warmMetadataVisibility reads each viewer's visibility evidence for the
// batch's titles once and gives it to the viewer's jobs, so hashing an image
// re-checks its title against the batch instead of reading per title.
func (a Source) warmMetadataVisibility(ctx context.Context, active func(context.Context, int64) (*core.User, error), jobs []artworkMetadataJob) {
	vis := a.Visibility
	if a.Catalog == nil || active == nil {
		return
	}
	keysByViewer := make(map[int64]map[core.RatingKey]struct{})
	for _, job := range jobs {
		req := job.request
		if req.Viewer == nil || req.Channel != "" || isNonCatalogArtworkKey(req.Item) {
			continue
		}
		switch req.Item.Kind() {
		case core.KindMovie, core.KindShow, core.KindSeason, core.KindEpisode, core.KindLocal:
			keys := keysByViewer[req.Viewer.ID]
			if keys == nil {
				keys = make(map[core.RatingKey]struct{})
				keysByViewer[req.Viewer.ID] = keys
			}
			keys[req.Item] = struct{}{}
		}
	}
	evidence := make(map[int64]context.Context, len(keysByViewer))
	defer func() {
		for i := range jobs {
			if req := jobs[i].request; req.Viewer != nil {
				jobs[i].evidence = evidence[req.Viewer.ID]
			}
		}
	}()
	for id, keys := range keysByViewer {
		if len(keys) < 2 || ctx.Err() != nil {
			continue
		}
		viewer, err := active(ctx, id)
		if err != nil || viewer == nil || viewer.ID != id {
			continue
		}
		if policy, ok := vis.Policy.(core.UserPolicySource); ok {
			viewer = policy.UserPolicy(viewer)
			if viewer == nil || viewer.ID != id {
				continue
			}
		}
		viewerCtx := core.WithCatalogViewer(ctx, viewer)
		candidates := make([]core.Title, 0, len(keys))
		for key := range keys {
			title, err := a.title(ctx, key)
			if err == nil && title != nil && title.Key == key {
				candidates = append(candidates, *title)
			}
		}
		viewerCtx = vis.PrepareTitles(viewerCtx, viewer, candidates)
		if ctx.Err() == nil {
			evidence[id] = viewerCtx
		}
		// The standard artwork source uses section checks. Custom title scopes
		// can put different evidence filters in the context for individual titles.
		if vis.FilterAvailable == nil || vis.TitleScope != nil {
			continue
		}
		titles := make([]core.Title, 0, len(candidates))
		for i := range candidates {
			if title := &candidates[i]; title.IsReleased(a.now()) && vis.TitleAllowedContext(viewerCtx, viewer, title) {
				titles = append(titles, *title)
			}
		}
		if len(titles) > 1 {
			// The verdicts are intentionally discarded. Read still checks the
			// active viewer, title and parent policy, and current sessions. Its
			// discovery check reuses the batch's decision only while the title
			// facts, availability policy and visibility revision match.
			vis.Available(viewerCtx, viewer, titles)
		}
	}
}
