package collections

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
)

const describeCacheMax = 256

// The draft, name resolution and bounded candidates share one deadline. A
// detached search request cannot inherit the caller's short response budget.
const describeJobTimeout = core.DescriptiveSearchBudget

// CollectionDraftAgent is the console Describe it tool loop, run headlessly.
// Kept as a dependency to avoid coupling collection evaluation to the agent.
type CollectionDraftAgent interface {
	DescribeCollectionAvailable() bool
	DescribeCollection(context.Context, string) (*core.CollectionSpec, error)
}

func (s *Service) SetDescribeAgent(agent CollectionDraftAgent) {
	s.depsMu.Lock()
	s.describeAgent = agent
	s.depsMu.Unlock()
}

func (s *Service) collectionDraftAgent() CollectionDraftAgent {
	s.depsMu.RLock()
	defer s.depsMu.RUnlock()
	return s.describeAgent
}

type describeDraft struct {
	done         chan struct{}
	listeners    map[int]func(*core.CollectionSpec, []core.Title)
	nextListener int
	cancel       context.CancelFunc
	partialSpec  *core.CollectionSpec
	partialItems []core.Title
	spec         *core.CollectionSpec
	err          error
	at           time.Time
}
type describeSubscriber struct {
	stop     func() bool
	complete func()
}

type describeJob struct {
	partial     chan struct{}
	done        chan struct{}
	cancel      context.CancelFunc
	waiters     int
	subscribers map[context.Context]describeSubscriber
	detached    bool
	superseded  bool
	result      core.DescriptiveResult
	err         error
	at          time.Time
}

func (s *Service) DescriptiveSearchAvailable() bool {
	agent := s.collectionDraftAgent()
	return agent != nil && agent.DescribeCollectionAvailable()
}

// DescribeCached reports whether query already has a live (in-progress or
// cached) descriptive search job for user without starting a new job.
func (s *Service) DescribeCached(user *core.User, query string) bool {
	query = strings.TrimSpace(query)
	if query == "" || len(query) > 1000 {
		return false
	}
	normalized := strings.Join(strings.Fields(strings.ToLower(query)), " ")
	key := fmt.Sprintf("%d|%q|%q|%s", vibeOwner(user), "", "", normalized)
	s.describeMu.Lock()
	defer s.describeMu.Unlock()
	job := s.describeJobs[key]
	if job == nil {
		return false
	}
	select {
	case <-job.done:
		ttl := 10 * time.Minute
		if job.err != nil {
			ttl = time.Minute
		}
		return s.now().Sub(job.at) < ttl
	default:
		return true
	}
}

// CancelDescribeSearch cancels an in-progress descriptive search job for query
// when no active callers remain waiting on it (e.g. superseded keystroke text).
func (s *Service) CancelDescribeSearch(user *core.User, query string) {
	query = strings.TrimSpace(query)
	if query == "" || len(query) > 1000 {
		return
	}
	normalized := strings.Join(strings.Fields(strings.ToLower(query)), " ")
	key := fmt.Sprintf("%d|%q|%q|%s", vibeOwner(user), "", "", normalized)
	s.describeMu.Lock()
	defer s.describeMu.Unlock()
	job := s.describeJobs[key]
	if job != nil {
		s.cancelUnwantedDescribeLocked(key, job)
	}
}

func (s *Service) cancelUnwantedDescribeLocked(key string, job *describeJob) {
	if s.describeJobs[key] != job || job.waiters > 0 || job.detached {
		return
	}
	for lifetime, sub := range job.subscribers {
		if lifetime.Err() == nil {
			return
		}
		sub.stop()
		delete(job.subscribers, lifetime)
	}
	select {
	case <-job.done:
	default:
		job.superseded = true
		delete(s.describeJobs, key)
		job.cancel()
	}
}

// DescribeSearch schedules at most two jobs. Cache hits never call the model.
// Drafts are shared by normalized query; results and taste are viewer scoped.
// Errors back off for a minute. Maps are lazy and bounded, with no sweeper.
func (s *Service) DescribeSearch(ctx context.Context, user *core.User, query string, wait bool) (core.DescriptiveResult, error) {
	return s.DescribeScopedSearch(ctx, user, query, wait, "", "")
}

// DescribeScopedSearch uses the same worker with a separate cache for the
// console's selected media kind and library.
func (s *Service) DescribeScopedSearch(ctx context.Context, user *core.User, query string, wait bool, mediaType, scope string) (core.DescriptiveResult, error) {
	if !s.DescriptiveSearchAvailable() {
		return core.DescriptiveResult{State: "unavailable"}, nil
	}
	query = strings.TrimSpace(query)
	if query == "" || len(query) > 1000 {
		return core.DescriptiveResult{}, fmt.Errorf("invalid descriptive search")
	}
	if err := ctx.Err(); err != nil {
		return core.DescriptiveResult{}, err
	}
	normalized := strings.Join(strings.Fields(strings.ToLower(query)), " ")
	lifetime, complete := core.DescribeSubscriptionFrom(ctx)
	key := fmt.Sprintf("%d|%q|%q|%s", vibeOwner(user), mediaType, scope, normalized)
	draftKey := fmt.Sprintf("%q|%q|%s", mediaType, scope, normalized)
	s.describeMu.Lock()
	if lifetime != nil && lifetime.Err() != nil {
		s.describeMu.Unlock()
		return core.DescriptiveResult{}, lifetime.Err()
	}
	job := s.describeJobs[key]
	if job != nil {
		select {
		case <-job.done:
			ttl := 10 * time.Minute
			if job.err != nil {
				ttl = time.Minute
			}
			if s.now().Sub(job.at) >= ttl {
				delete(s.describeJobs, key)
				job = nil
			}
		default:
		}
	}
	if job == nil {
		if err := ctx.Err(); err != nil {
			s.describeMu.Unlock()
			return core.DescriptiveResult{}, err
		}
		if s.describeActive >= 2 {
			s.describeMu.Unlock()
			return core.DescriptiveResult{State: "busy", RetryAfterSeconds: 2}, nil
		}
		if s.describeJobs == nil {
			s.describeJobs = map[string]*describeJob{}
		}
		if len(s.describeJobs) >= describeCacheMax {
			for k, j := range s.describeJobs {
				select {
				case <-j.done:
					delete(s.describeJobs, k)
				default:
				}
				if len(s.describeJobs) < describeCacheMax {
					break
				}
			}
		}
		parent, done, admitted := s.background.Enter(context.WithoutCancel(ctx))
		if !admitted {
			s.describeMu.Unlock()
			return core.DescriptiveResult{}, context.Canceled
		}
		jobCtx, jobCancel := context.WithCancel(parent)
		job = &describeJob{done: make(chan struct{}), partial: make(chan struct{}), cancel: jobCancel, at: s.now()}
		s.describeJobs[key] = job
		s.describeActive++
		var viewer *core.User
		if user != nil {
			copy := *user
			viewer = &copy
		}
		go func() {
			defer done()
			s.runDescribe(jobCtx, viewer, draftKey, query, job, mediaType, scope)
		}()
	}
	select {
	case <-job.done:
	default:
		if lifetime != nil {
			if _, exists := job.subscribers[lifetime]; !exists {
				if job.subscribers == nil {
					job.subscribers = make(map[context.Context]describeSubscriber)
				}
				stop := context.AfterFunc(lifetime, func() {
					s.describeMu.Lock()
					defer s.describeMu.Unlock()
					delete(job.subscribers, lifetime)
					s.cancelUnwantedDescribeLocked(key, job)
				})
				job.subscribers[lifetime] = describeSubscriber{stop: stop, complete: complete}
			}
		} else if !wait && job.waiters == 0 && len(job.subscribers) == 0 {
			job.detached = true
		}
	}
	if wait {
		job.waiters++
	}
	s.describeMu.Unlock()
	if wait {
		defer func() {
			s.describeMu.Lock()
			job.waiters--
			s.cancelUnwantedDescribeLocked(key, job)
			s.describeMu.Unlock()
		}()
		select {
		case <-ctx.Done():
			return core.DescriptiveResult{}, ctx.Err()
		case <-job.done:
		case <-job.partial:
			s.describeMu.Lock()
			provisional := job.result
			s.describeMu.Unlock()
			if provisional.State == "partial" {
				core.PublishDescribeProgress(ctx, copyDescribeSpec(provisional.Spec), copyDescribeTitles(provisional.Items))
			}
			select {
			case <-ctx.Done():
				return core.DescriptiveResult{}, ctx.Err()
			case <-job.done:
			}
		}
	}
	s.describeMu.Lock()
	result, jobErr, at := job.result, job.err, job.at
	s.describeMu.Unlock()
	if result.State == "" {
		result.State, result.RetryAfterSeconds = "pending", 2
	}
	if result.State == "failed" {
		result.RetryAfterSeconds = max(1, int(math.Ceil((time.Minute - s.now().Sub(at)).Seconds())))
	}
	result.Items = copyDescribeTitles(result.Items)
	result.Items = slices.DeleteFunc(result.Items, func(t core.Title) bool {
		enf := contentrating.EffectiveEnforcement(t.EnforcementRating, t.ContentRating, t.Adult, t.Keywords)
		return t.Adult || (user != nil && contentrating.EnforceExceeds(enf, user.MaxContentRating))
	})
	result.Spec = copyDescribeSpec(result.Spec)
	return result, jobErr
}

func (s *Service) describeSpec(ctx context.Context, key, query string, publish func(*core.CollectionSpec, []core.Title)) (*core.CollectionSpec, error) {
	s.describeMu.Lock()
	if s.describeDrafts == nil {
		s.describeDrafts = map[string]*describeDraft{}
	}
	draft := s.describeDrafts[key]
	if draft != nil {
		select {
		case <-draft.done:
			ttl := 6 * time.Hour
			if draft.err != nil {
				ttl = time.Minute
			}
			if s.now().Sub(draft.at) < ttl {
				s.describeMu.Unlock()
				return draft.spec, draft.err
			}
			delete(s.describeDrafts, key)
			draft = nil
		default:
		}
	}
	if draft == nil {
		if len(s.describeDrafts) >= describeCacheMax {
			for k, d := range s.describeDrafts {
				select {
				case <-d.done:
					delete(s.describeDrafts, k)
				default:
				}
				if len(s.describeDrafts) < describeCacheMax {
					break
				}
			}
		}
		parent, done, admitted := s.background.Enter(context.WithoutCancel(ctx))
		if !admitted {
			s.describeMu.Unlock()
			return nil, context.Canceled
		}
		draftCtx, cancel := context.WithTimeout(parent, describeJobTimeout)
		draft = &describeDraft{
			done: make(chan struct{}), cancel: cancel,
			listeners: make(map[int]func(*core.CollectionSpec, []core.Title)),
		}
		s.describeDrafts[key] = draft
		go func() {
			defer done()
			s.runDescribeDraft(draftCtx, key, query, draft)
		}()
	}
	id := draft.nextListener
	draft.nextListener++
	draft.listeners[id] = publish
	partialSpec, partialItems := draft.partialSpec, draft.partialItems
	s.describeMu.Unlock()
	defer func() {
		s.describeMu.Lock()
		defer s.describeMu.Unlock()
		delete(draft.listeners, id)
		select {
		case <-draft.done:
		default:
			if len(draft.listeners) == 0 {
				delete(s.describeDrafts, key)
				draft.cancel()
			}
		}
	}()
	if len(partialItems) > 0 {
		publish(partialSpec, partialItems)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-draft.done:
		return draft.spec, draft.err
	}
}

func (s *Service) runDescribeDraft(ctx context.Context, key, query string, draft *describeDraft) {
	defer draft.cancel()
	// Run exactly the console's Describe it agent, not the one-shot generator.
	var spec *core.CollectionSpec
	var err error
	if agent := s.collectionDraftAgent(); agent != nil {
		progress := func(spec *core.CollectionSpec, items []core.Title) {
			s.describeMu.Lock()
			// Only retain the first useful candidates while the agent refines. The
			// final draft always replaces these and runs normal taste ordering.
			if len(draft.partialItems) > 0 {
				s.describeMu.Unlock()
				return
			}
			draft.partialItems = copyDescribeTitles(items)
			draft.partialSpec = copyDescribeSpec(spec)
			listeners := make([]func(*core.CollectionSpec, []core.Title), 0, len(draft.listeners))
			for _, listener := range draft.listeners {
				listeners = append(listeners, listener)
			}
			partialSpec, partialItems := draft.partialSpec, draft.partialItems
			s.describeMu.Unlock()
			for _, listener := range listeners {
				listener(partialSpec, partialItems)
			}
		}
		spec, err = agent.DescribeCollection(core.WithDescribeProgress(WithSearchPreview(core.WithoutCatalogViewer(ctx)), progress), query)
	} else {
		err = ErrLLMDisabled
	}
	if err == nil && spec == nil {
		err = fmt.Errorf("collection agent returned no draft")
	}
	if err == nil {
		// Rules only: never log the request, model explanation or credentials.
		log := s.log
		if log == nil {
			log = slog.Default()
		}
		log.Debug("descriptive search rules", "media_type", spec.MediaType, "match", spec.Match, "rules", spec.Rules, "exclude", spec.Exclude)
	}
	s.describeMu.Lock()
	draft.spec, draft.err, draft.at = copyDescribeSpec(spec), err, s.now()
	draft.listeners = nil
	draft.partialItems, draft.partialSpec = nil, nil
	if errors.Is(err, context.Canceled) && s.describeDrafts[key] == draft {
		delete(s.describeDrafts, key)
	}
	close(draft.done)
	s.describeMu.Unlock()
}

func (s *Service) runDescribe(parent context.Context, user *core.User, key, query string, job *describeJob, mediaType, scope string) {
	ctx, cancel := context.WithTimeout(parent, describeJobTimeout)
	defer cancel()
	if job.cancel != nil {
		defer job.cancel()
	}
	started := time.Now()
	stage := "draft"
	var draftDuration, candidateDuration, scoringDuration time.Duration
	publish := func(spec *core.CollectionSpec, items []core.Title) {
		if ctx.Err() != nil || len(items) == 0 || (spec != nil && describesNothing(*spec)) {
			return
		}
		result := core.DescriptiveResult{State: "partial", RetryAfterSeconds: 2, Items: items}
		if spec != nil {
			sp := cloneSpec(*spec)
			result.Spec, result.Title = &sp, sp.Name
		}
		s.describeMu.Lock()
		select {
		case <-job.partial:
		default:
			close(job.partial)
		}
		job.result = result
		s.describeMu.Unlock()
	}
	const candidateLimit = 200
	previewCtx := WithSearchPreview(core.WithoutCatalogViewer(ctx))
	if mediaType != "" || scope != "" {
		var scopes []string
		if scope != "" {
			scopes = []string{scope}
		}
		previewCtx = WithDescribeScope(previewCtx, mediaType, scopes)
	}
	fastCtx, stopFast := context.WithTimeout(previewCtx, 4*time.Second)
	spec, preview, err := s.fastDescribe(fastCtx, query, mediaType, scope, candidateLimit)
	stopFast()
	if (err != nil || preview == nil || len(preview.Items) == 0) && ctx.Err() == nil {
		preview = nil
		spec, err = s.describeSpec(previewCtx, key, query, publish)
	}
	draftDuration = time.Since(started)
	result := core.DescriptiveResult{State: "failed"}
	if err == nil && describesNothing(*spec) {
		err = core.ErrNothingDescribed
	}
	if errors.Is(err, core.ErrNothingDescribed) {
		if spec == nil {
			spec = &core.CollectionSpec{Name: query, Sources: []core.CollectionSource{{Kind: "catalog"}}}
		}
		result = core.DescriptiveResult{State: "ready", Title: spec.Name, Spec: spec}
	}
	if err == nil {
		stage = "candidates"
		candidatesStarted := time.Now()
		// The console's collection_draft uses Preview too: preserve its source
		// handling, rule evaluation, exclusions, ordering and spec limit.
		sc := s.personalScorer()
		personal := spec.Sort == "personal" && sc != nil && user != nil
		poolSpec := *spec
		if personal {
			// Use the same bounded pool for every requested list length.
			poolSpec.Limit = candidateLimit
		}
		if preview == nil {
			preview, err = s.Preview(previewCtx, poolSpec, candidateLimit)
		}
		if err == nil {
			result.Items = copyDescribeTitles(preview.Items)
		}
		candidateDuration = time.Since(candidatesStarted)
		if err == nil {
			result.State, result.Title = "ready", spec.Name
			result.Spec = spec
			// Taste only orders rule-matching candidates; it cannot add titles.
			stage = "scoring"
			scoringStarted := time.Now()
			if personal && len(result.Items) > 1 {
				if scores, e := sc.ScoreTitles(ctx, user, result.Items); e == nil {
					slices.SortStableFunc(result.Items, func(a, b core.Title) int {
						x, y := scores[a.Key], scores[b.Key]
						if math.IsNaN(x) || math.IsInf(x, 0) {
							x = 0
						}
						if math.IsNaN(y) || math.IsInf(y, 0) {
							y = 0
						}
						if x > y {
							return -1
						}
						if x < y {
							return 1
						}
						return 0
					})
				}
			}
			if spec.Limit > 0 && len(result.Items) > spec.Limit {
				result.Items = result.Items[:spec.Limit]
			}
			scoringDuration = time.Since(scoringStarted)
		}
	}
	if errors.Is(err, core.ErrNothingDescribed) {
		err = nil
	}
	log := s.log
	if log == nil {
		log = slog.Default()
	}
	log.Debug("descriptive search timings", "draft_duration", draftDuration, "candidate_duration", candidateDuration, "scoring_duration", scoringDuration, "duration", time.Since(started), "candidates", len(result.Items))
	if err == nil {
		err = ctx.Err()
	}
	s.describeMu.Lock()
	superseded := job.superseded
	s.describeMu.Unlock()
	if err != nil {
		result.State = "failed"
		if !superseded {
			class := "upstream"
			var netErr net.Error
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				class = "timeout"
			case errors.Is(err, context.Canceled):
				class = "cancelled"
			case errors.As(err, &netErr) && netErr.Timeout():
				class = "timeout"
			case stage == "candidates":
				class = "catalog"
			}
			log.Warn("descriptive search failed", "query_hash", fmt.Sprintf("%x", sha256.Sum256([]byte(key))), "stage", stage, "error_class", class, "duration", time.Since(started))
		}
	}
	s.describeMu.Lock()
	if len(result.Items) == 0 && job.result.State == "partial" && len(job.result.Items) > 0 {
		// The agent already evaluated this draft successfully. A later empty
		// refinement or a timed-out explanation must not discard its titles.
		result = job.result
		result.State, result.RetryAfterSeconds, err = "ready", 0, nil
	}
	job.result, job.err, job.at = result, err, s.now()
	subscribers := job.subscribers
	job.subscribers = nil
	for _, sub := range subscribers {
		sub.stop()
	}
	s.describeActive--
	close(job.done)
	s.describeMu.Unlock()
	for _, sub := range subscribers {
		if sub.complete != nil {
			sub.complete()
		}
	}
}

var _ core.DescriptiveSearchController = (*Service)(nil)

// describesNothing detects a bare catalogue draft with the default order.
func describesNothing(spec core.CollectionSpec) bool {
	if len(spec.Rules)+len(spec.Exclude)+len(spec.ExcludeKeys) > 0 || spec.HasLibraryScope() || spec.RankedTop10 {
		return false
	}
	if spec.ReleaseMode == "upcoming" || spec.ReleaseMode == "mixed" || (spec.Sort != "" && spec.Sort != "popularity") {
		return false
	}
	for _, src := range spec.Sources {
		if src.Kind != "catalog" || strings.TrimSpace(src.Params["topic"]) != "" {
			return false
		}
	}
	return true
}

func copyDescribeSpec(spec *core.CollectionSpec) *core.CollectionSpec {
	if spec == nil {
		return nil
	}
	copy := cloneSpec(*spec)
	return &copy
}

func copyDescribeTitles(items []core.Title) []core.Title {
	out := slices.Clone(items)
	for i := range out {
		t := &out[i]
		t.Genres = slices.Clone(t.Genres)
		t.Keywords = slices.Clone(t.Keywords)
		t.AlternativeTitles = slices.Clone(t.AlternativeTitles)
		t.ShowAlternativeTitles = slices.Clone(t.ShowAlternativeTitles)
		t.Studios = slices.Clone(t.Studios)
		t.Countries = slices.Clone(t.Countries)
		t.Cast = slices.Clone(t.Cast)
		t.Directors = slices.Clone(t.Directors)
		t.Writers = slices.Clone(t.Writers)
		t.Crew = slices.Clone(t.Crew)
		t.ContentRatings = maps.Clone(t.ContentRatings)
		t.ChildCounts = maps.Clone(t.ChildCounts)
		t.MediaParents = slices.Clone(t.MediaParents)
		t.MediaCredits = slices.Clone(t.MediaCredits)
		t.MediaFacts = slices.Clone(t.MediaFacts)
		if t.MediaReading != nil {
			reading := *t.MediaReading
			t.MediaReading = &reading
		}
		if t.KindPresentation != nil {
			presentation := *t.KindPresentation
			if presentation.ViewerActions != nil {
				actions := slices.Clone(*presentation.ViewerActions)
				presentation.ViewerActions = &actions
			}
			if presentation.DetailFacts != nil {
				facts := slices.Clone(*presentation.DetailFacts)
				presentation.DetailFacts = &facts
			}
			t.KindPresentation = &presentation
		}
	}
	return out
}
