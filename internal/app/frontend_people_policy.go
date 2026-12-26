package app

import (
	"context"
	"maps"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/viewerpolicy"
)

// validPeopleReadTimes bounds elapsed monotonic time when available and
// rejects an observed wall-clock reversal. Two samples cannot rule out an
// unobserved forward-and-back jump; no uninterrupted wall-clock truth is claimed.
func validPeopleReadTimes(started, checked time.Time) bool {
	elapsed := checked.Sub(started)
	return !checked.UTC().Before(started.UTC()) && elapsed >= 0 && elapsed <= 4*time.Second
}

type peoplePolicy struct {
	viewerID int64
	policy   safety.Policy
	tags     safety.OwnerTagSource
}

func (p peoplePolicy) Allowed(viewer *core.User, title *core.Title) bool {
	return viewer != nil && viewer.ID == p.viewerID && safety.AllowedWithPolicyTags(viewer, title, p.policy, p.tags)
}

// beginPeopleRead takes no joint locks and does not hold the policy lock while
// reading metadata. The snapshot is a copy. The final epoch fence validates
// epoch-covered membership and visibility inputs alongside the shared config
// version in a single statement snapshot.
// Playback hours do not restrict metadata navigation: this uses Allowed's rule
// body, not CanPlay. Release/home-release gates use one captured time and only
// become more permissive as time advances; a backwards clock fails closed.
// Optional catalog_people IMDb metadata is a joined cached observation, not an
// epoch-protected visibility input or a promise of stable person metadata.
func (a *App) beginPeopleRead(ctx context.Context, viewer *core.User) (experience.PeopleRead, error) {
	if viewer == nil || viewer.ID <= 0 || a.cfg == nil || a.catalog == nil || a.db == nil || a.safety == nil || a.users == nil {
		return experience.PeopleRead{}, core.ErrNotAvailable
	}
	lease, err := a.cfg.AcquirePolicySnapshot(ctx)
	if err != nil {
		return experience.PeopleRead{}, err
	}
	failed := true
	defer func() {
		if failed {
			lease.Close()
		}
	}()
	cfg := lease.Config()
	evidence, matches := a.catalog.CaptureConfigEvidence(cfg.Catalog)
	if !matches {
		return experience.PeopleRead{}, viewerpolicy.ErrChanged
	}
	// Artwork grants issued during a GET can share the durable restrictions
	// already read by playback previews on the same detail page. A final
	// epoch fence still protects the result, including on a retry.
	page := reqmemo.PageSnapshot(ctx) && frontend.QuietIdentity(ctx)
	var epoch int64
	var owned *core.User
	var policy safety.Policy
	if page {
		owned, policy, epoch, err = a.safety.PageViewerPolicy(ctx, viewer)
	} else {
		epoch, err = viewerpolicy.Read(ctx, a.db)
		if err == nil {
			owned, err = a.users.PolicyUser(ctx, viewer.ID)
		}
		if err == nil && owned != nil {
			policy, err = a.safety.FreshPolicy(ctx, owned.ID)
		}
	}
	if err != nil {
		return experience.PeopleRead{}, err
	}
	if owned == nil || owned.ID != viewer.ID {
		return experience.PeopleRead{}, core.ErrUnauthorized
	}
	var facts core.TitleFacts
	if len(policy.BlockedGenres) > 0 {
		facts |= core.FactGenres
	}
	if len(policy.BlockedKeywords) > 0 {
		facts |= core.FactKeywords
	}
	var needsAvailabilityFacts func(core.Title) bool
	if a.availability != nil {
		needsAvailabilityFacts = a.availability.JudgedOnFacts(ctx)
	}
	started := time.Now()
	now := started.UTC()
	version, clustered := lease.SharedVersion()
	var portraitParents map[core.RatingKey]core.Title
	readPortraits := func(ctx context.Context, refs []experience.PersonCreditRef, recheck bool) (map[core.RatingKey]core.Title, error) {
		subjects := make(map[core.RatingKey][]int64)
		for _, ref := range refs {
			subjects[ref.Item] = append(subjects[ref.Item], ref.TMDB)
		}
		if page {
			// Each proof pass reads fresh child and parent policy together.
			// Some catalogue visibility inputs are outside the epoch fence.
			titles, parents, err := a.catalog.PagePortraitTitles(ctx, subjects, cfg.Catalog, now, facts, needsAvailabilityFacts, recheck)
			portraitParents = parents
			return titles, err
		}
		if recheck {
			return a.catalog.RecheckPortraitTitles(ctx, subjects, cfg.Catalog, now, facts, needsAvailabilityFacts)
		}
		return a.catalog.CachedPortraitTitles(ctx, subjects, cfg.Catalog, now, facts, needsAvailabilityFacts)
	}
	access := experience.PeopleRead{
		Viewer:     owned,
		SectionFor: experienceVisibility(nil, nil, nil, nil, serverLibraries(a.spikeLibrary != nil)).SectionFor,
		Policy:     peoplePolicy{viewerID: owned.ID, policy: policy, tags: a.safety.OwnerTags()},
		Titles: func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			return a.catalog.CachedCreditTitles(ctx, keys, cfg.Catalog, now)
		},
		VisibleTitles: func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			return a.catalog.CachedVisibleTitles(ctx, keys, cfg.Catalog, now, facts, needsAvailabilityFacts)
		},
		ParentTitles: func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			if len(portraitParents) == 0 {
				return a.catalog.CachedPeopleParents(ctx, keys, cfg.Catalog, now, facts, needsAvailabilityFacts)
			}
			out := make(map[core.RatingKey]core.Title, len(keys))
			var missing []core.RatingKey
			for _, key := range keys {
				if title, covered := portraitParents[key]; !covered {
					missing = append(missing, key)
				} else if title.Key != 0 {
					out[key] = title
				}
			}
			if len(missing) != 0 {
				rows, err := a.catalog.CachedPeopleParents(ctx, missing, cfg.Catalog, now, facts, needsAvailabilityFacts)
				if err != nil {
					return nil, err
				}
				maps.Copy(out, rows)
			}
			return out, nil
		},
		PortraitTitles: func(ctx context.Context, refs []experience.PersonCreditRef) (map[core.RatingKey]core.Title, error) {
			return readPortraits(ctx, refs, false)
		},
		RecheckPortraitTitles: func(ctx context.Context, refs []experience.PersonCreditRef) (map[core.RatingKey]core.Title, error) {
			return readPortraits(ctx, refs, true)
		},
		Close: lease.Close,
		Finish: func(ctx context.Context) error {
			if !validPeopleReadTimes(started, time.Now()) || !evidence.Current() {
				return viewerpolicy.ErrChanged
			}
			if err := viewerpolicy.CheckReadSnapshot(ctx, a.db, epoch, version, clustered); err != nil {
				if page {
					a.safety.ForgetPageViewerPolicy(ctx, viewer.ID)
				}
				return err
			}
			if !validPeopleReadTimes(started, time.Now()) || !evidence.Current() {
				return viewerpolicy.ErrChanged
			}
			return nil
		},
	}
	if a.availability != nil {
		access.FilterAvailable = a.availability.FilterDiscoveryCurrent
	}
	failed = false
	return access, nil
}
