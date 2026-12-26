package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// QualitySyncReport is the outcome of one imported-profile sync.
type QualitySyncReport struct {
	ProfilesUpdated int      `json:"profilesUpdated"`
	FormatsAdded    int      `json:"formatsAdded"`
	FormatsUpdated  int      `json:"formatsUpdated"`
	FormatsRemoved  int      `json:"formatsRemoved"`
	Warnings        []string `json:"warnings"`
}

// QualitySyncDeps wires an imported-profile sync.
type QualitySyncDeps struct {
	// Guides and Dictionarry are the long-lived guide clients; nil makes a
	// profile from that guide unsyncable.
	Guides      *TrashGuides
	Dictionarry *Dictionarry
	// Config returns the current settings (a snapshot is fine: Save
	// re-applies the change to the latest settings).
	Config func() config.Config
	// Save applies a mutation through the owner's validated config path.
	Save   func(mutate func(*config.Config) error) error
	Logger *slog.Logger
	Now    func() time.Time
}

// QualitySyncer keeps imported profiles and their format definitions in
// step with their source guide. One sync runs at a time; the config store's
// update/retry semantics protect a concurrent manual import.
type QualitySyncer struct {
	deps QualitySyncDeps
	sem  chan struct{}
}

// NewQualitySyncer returns a syncer for the given sources.
func NewQualitySyncer(deps QualitySyncDeps) *QualitySyncer {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	return &QualitySyncer{deps: deps, sem: make(chan struct{}, 1)}
}

// SyncDue reports whether the configured sync should run at now. An
// enabled sync with no start time is due at once; a missing interval means
// once a day.
func SyncDue(q config.QualitySync, now time.Time) bool {
	if !q.Enabled {
		return false
	}
	interval := q.Interval.D()
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	return q.LastRun.IsZero() || !now.Before(q.LastRun.Add(interval))
}

type qualitySyncTarget struct {
	name string
	key  syncProfileSource
	plan *QualityImportPlan
}

type syncProfileSource struct {
	source, app, profile, database string
}

func qualitySyncSource(imp *core.ProfileImport) syncProfileSource {
	return syncProfileSource{imp.Source, imp.App, imp.Profile, imp.Database}
}

func syncableImport(imp *core.ProfileImport) bool {
	return imp != nil && !imp.NoSync && strings.TrimSpace(imp.Source) != ""
}

// Sync fetches every source-backed imported profile and updates it in
// place. A profile whose fetch fails or whose import cannot work is skipped
// with a warning; the others still update. All changes (and the run's
// LastRun/LastError) go through one validated save.
func (s *QualitySyncer) Sync(ctx context.Context) (QualitySyncReport, error) {
	report := QualitySyncReport{Warnings: []string{}}
	if s == nil {
		return report, errors.New("quality profile sync is not configured")
	}
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return report, ctx.Err()
	}
	if s.deps.Config == nil || s.deps.Save == nil {
		return report, errors.New("quality profile sync is not configured")
	}
	cfg := s.deps.Config()
	var targets []qualitySyncTarget
	failed := false
	for _, prof := range cfg.Quality.Profiles {
		imp := prof.Import
		if !syncableImport(imp) {
			continue
		}
		targets = append(targets, qualitySyncTarget{name: prof.Name, key: qualitySyncSource(imp)})
		plan, err := s.plan(ctx, *imp, cfg)
		if err != nil {
			failed = true
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s: %s", prof.Name, syncReason(err)))
			continue
		}
		missing := false
		for _, format := range plan.Formats {
			missing = missing || format.Status == FormatMissing
		}
		if missing {
			failed = true
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s: incomplete custom format definitions; profile was kept", prof.Name))
			continue
		}
		if plan.Unusable != "" {
			failed = true
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s: %s", prof.Name, plan.Unusable))
			continue
		}
		if len(plan.Skipped) > 0 {
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s: %s", prof.Name, skippedQualitiesWarning(plan.Skipped)))
		}
		if plan.MinimumWarning != "" {
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s: %s", prof.Name, plan.MinimumWarning))
		}
		targets[len(targets)-1].plan = &plan
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	now := s.deps.Now().UTC()
	var ambiguous bool
	err := s.deps.Save(func(c *config.Config) error {
		// Update may re-run this mutation against fresher settings.
		report.ProfilesUpdated = 0
		before := make(map[string]core.CustomFormat, len(c.Resolver.CustomFormats))
		for _, def := range c.Resolver.CustomFormats {
			before[formatID(def)] = def
		}
		matches, reserved, hasAmbiguousMatches := matchSyncProfiles(targets, c.Quality.Profiles)
		ambiguous = hasAmbiguousMatches
		incomplete := failed || ambiguous
		desired := map[string]bool{}
		for i, prof := range c.Quality.Profiles {
			if prof.Import != nil && !reserved[i] {
				for id := range prof.CustomFormatScores {
					desired[id] = true
				}
			}
		}
		for i, t := range targets {
			if matches[i] < 0 || t.plan == nil {
				continue
			}
			for _, f := range t.plan.Formats {
				if f.Status == FormatPresent || f.Status == FormatAdd {
					desired[f.ID] = true
				}
			}
			s.apply(c, matches[i], *t.plan, now, &report)
		}
		if !incomplete {
			pruneManagedFormats(c, desired)
		}
		report.FormatsAdded, report.FormatsUpdated = 0, 0
		for _, def := range c.Resolver.CustomFormats {
			id := formatID(def)
			if previous, ok := before[id]; !ok {
				report.FormatsAdded++
			} else if !sameFormatDefinition(previous, def) {
				report.FormatsUpdated++
			}
			delete(before, id)
		}
		report.FormatsRemoved = len(before)
		if c.Quality.Sync.Enabled && c.Quality.Sync.Interval.D() <= 0 {
			// A config that predates the interval keeps working on the
			// documented once-a-day default.
			c.Quality.Sync.Interval = config.Duration(24 * time.Hour)
		}
		if !incomplete {
			c.Quality.Sync.LastRun = now
		}
		if len(report.Warnings) > 0 {
			c.Quality.Sync.LastError = strings.Join(report.Warnings, " ")
		} else if !incomplete {
			c.Quality.Sync.LastError = ""
		}
		return nil
	})
	if err != nil {
		// The run still happened; keep the reason visible in settings.
		_ = s.deps.Save(func(c *config.Config) error {
			c.Quality.Sync.LastError = err.Error()
			return nil
		})
		return report, err
	}
	if ambiguous {
		s.deps.Logger.Warn("quality profile sync skipped ambiguous renames")
	}
	return report, nil
}

// plan fetches imp's current source profile and formats.
func (s *QualitySyncer) plan(ctx context.Context, imp core.ProfileImport, cfg config.Config) (QualityImportPlan, error) {
	app := strings.ToLower(strings.TrimSpace(imp.App))
	if !validApp(app) {
		return QualityImportPlan{}, fmt.Errorf("the saved profile's app %q is not radarr or sonarr", imp.App)
	}
	source := strings.ToLower(strings.TrimSpace(imp.Source))
	profileID := strings.TrimSpace(imp.Profile)
	if profileID == "" {
		return QualityImportPlan{}, errors.New("the saved profile has no source profile id")
	}
	switch source {
	case ImportSourceTrash:
		if s.deps.Guides == nil {
			return QualityImportPlan{}, errors.New("TRaSH Guides is not configured")
		}
		loaded, err := s.deps.Guides.loadTrashImport(ctx, app, profileID, imp.TrashID, nil)
		if err != nil {
			return QualityImportPlan{}, err
		}
		if loaded.parseErr != nil {
			return QualityImportPlan{}, loaded.parseErr
		}
		if loaded.groupErr != nil {
			return QualityImportPlan{}, fmt.Errorf("default format groups: %w", loaded.groupErr)
		}
		if loaded.formatErr != nil {
			return QualityImportPlan{}, fmt.Errorf("custom formats: %w", loaded.formatErr)
		}
		for _, id := range loaded.profile.FormatIDs {
			if _, ok := loaded.formats[id]; !ok {
				return QualityImportPlan{}, fmt.Errorf("custom format %q is missing from the guide", id)
			}
		}
		plan := PlanQualityImport(loaded.profile, loaded.app, loaded.formats, cfg)
		plan.Database = strings.TrimSpace(imp.Database)
		return plan, nil
	case ImportSourceDictionarry, ImportSourceProfilarr:
		if s.deps.Dictionarry == nil {
			return QualityImportPlan{}, errors.New("Profilarr (Dictionarry) is not configured")
		}
		client := s.deps.Dictionarry
		dbID := strings.TrimSpace(imp.Database)
		if dbID != "" {
			foundDB := false
			for _, db := range cfg.Quality.Databases {
				if db.ID == dbID {
					norm, err := config.NormalizeProfileDatabase(db.Repo, db.Branch)
					if err != nil {
						return QualityImportPlan{}, fmt.Errorf("custom database %q: %w", dbID, err)
					}
					client = s.deps.Dictionarry.ForDatabase(dbID, norm.ArchiveURL)
					foundDB = true
					break
				}
			}
			if !foundDB {
				return QualityImportPlan{}, fmt.Errorf("custom database %q is no longer configured", dbID)
			}
		}
		qimp, found, err := client.importSaved(ctx, app, profileID)
		if err != nil {
			return QualityImportPlan{}, err
		}
		if qimp.App != "" {
			app = qimp.App
		}
		plan := PlanQualityImport(qimp, app, found, cfg)
		plan.Database = dbID
		return plan, nil
	default:
		return QualityImportPlan{}, fmt.Errorf("unknown import source %q", imp.Source)
	}
}

// matchSyncProfiles reserves unchanged names before looking for renames.
func matchSyncProfiles(targets []qualitySyncTarget, profiles []core.QualityProfile) (matches []int, reserved []bool, ambiguous bool) {
	matches = make([]int, len(targets))
	reserved = make([]bool, len(profiles))
	byName := make(map[string]int, len(profiles))
	for i, p := range profiles {
		if syncableImport(p.Import) {
			byName[p.Name] = i
		}
	}
	unmatchedTargets := make(map[syncProfileSource][]int)
	for i, t := range targets {
		matches[i] = -1
		if j, ok := byName[t.name]; ok && !reserved[j] && qualitySyncSource(profiles[j].Import) == t.key {
			matches[i], reserved[j] = j, true
		} else {
			unmatchedTargets[t.key] = append(unmatchedTargets[t.key], i)
		}
	}
	unmatchedProfiles := make(map[syncProfileSource][]int)
	for j, p := range profiles {
		if !reserved[j] && syncableImport(p.Import) {
			key := qualitySyncSource(p.Import)
			unmatchedProfiles[key] = append(unmatchedProfiles[key], j)
		}
	}
	for key, from := range unmatchedTargets {
		to := unmatchedProfiles[key]
		if len(from) == 1 && len(to) == 1 {
			matches[from[0]], reserved[to[0]] = to[0], true
		} else if len(to) > 0 {
			ambiguous = true
		}
	}
	return matches, reserved, ambiguous
}

// apply updates a matched saved profile and upserts the definitions its plan scores.
func (s *QualitySyncer) apply(c *config.Config, idx int, plan QualityImportPlan, now time.Time, report *QualitySyncReport) {
	cur := c.Quality.Profiles[idx]
	app := plan.App
	next := mergeRefreshedProfile(cur, plan.Profile)
	imported := next.Import
	imported.App = app
	imported.ScoreSet = plan.ScoreSet
	imported.SyncedAt = now
	if plan.TrashID != "" {
		imported.TrashID = plan.TrashID
	}
	if imported.Source == "" {
		imported.Source = plan.Source
	}
	if imported.Profile == "" || plan.Source == ImportSourceDictionarry {
		imported.Profile = plan.ProfileID
	}

	for _, def := range plan.Definitions {
		id := formatID(def)
		if id == "" {
			continue
		}
		if def.App == "" {
			def.App = app
		}
		if plan.Source != "" {
			def.ManagedBy = managedBySource(plan.Source, plan.Database, app)
		}
		at := -1
		for i := range c.Resolver.CustomFormats {
			if formatID(c.Resolver.CustomFormats[i]) == id {
				at = i
				break
			}
		}
		if at < 0 {
			// No other profile lists the new format, so it scores 0 there.
			c.Resolver.CustomFormats = append(c.Resolver.CustomFormats, def)
			continue
		}
		if c.Resolver.CustomFormats[at].ManagedBy != "" && !sameFormatDefinition(c.Resolver.CustomFormats[at], def) {
			c.Resolver.CustomFormats[at] = def
		}
	}
	if !sameProfileDefinition(cur, next) {
		report.ProfilesUpdated++
	}
	c.Quality.Profiles[idx] = next
}

// sameProfileDefinition compares the guide-owned and owner-tuned profile
// fields, ignoring provenance (SyncedAt changes on every run) and runtime
// fields. A sync with no real change must not report the profile updated.
func sameProfileDefinition(a, b core.QualityProfile) bool {
	a.Import, b.Import = nil, nil
	a.SelectionKey, b.SelectionKey = "", ""
	a.ConfiguredMaxHeight, b.ConfiguredMaxHeight = 0, 0
	a.ConfiguredMinHeight, b.ConfiguredMinHeight = 0, 0
	aj, err := json.Marshal(a)
	if err != nil {
		return false
	}
	bj, err := json.Marshal(b)
	return err == nil && bytes.Equal(aj, bj)
}

// pruneManagedFormats removes guide-owned definitions no profile scores
// any more. A 0 score is what an import or manual save backfills for every
// other format, so only nonzero references count; desired holds the formats
// the synced plans still reference at any score. Manual definitions are
// never removed.
func pruneManagedFormats(c *config.Config, desired map[string]bool) {
	used := map[string]bool{}
	for id := range desired {
		used[id] = true
	}
	for _, p := range c.Quality.Profiles {
		for id, score := range p.CustomFormatScores {
			if score != 0 {
				used[id] = true
			}
		}
	}
	kept := make([]core.CustomFormat, 0, len(c.Resolver.CustomFormats))
	for _, f := range c.Resolver.CustomFormats {
		id := formatID(f)
		if f.ManagedBy != "" && !used[id] {
			// Every reference is a backfilled 0; drop the dangling key so
			// the saved score maps only name formats that still exist.
			for i := range c.Quality.Profiles {
				delete(c.Quality.Profiles[i].CustomFormatScores, id)
			}
			continue
		}
		kept = append(kept, f)
	}
	c.Resolver.CustomFormats = kept
}

func sameFormatDefinition(a, b core.CustomFormat) bool {
	return a.ID == b.ID && a.Name == b.Name && a.App == b.App && a.ManagedBy == b.ManagedBy &&
		maps.Equal(a.Scores, b.Scores) && sameSpecifications(a.Specifications, b.Specifications)
}

// sameSpecifications compares the semantics, not the raw JSON formatting:
// Fields holds json.RawMessage values, and a config save rewrites their
// whitespace, so reflect.DeepEqual reported a change on every sync.
func sameSpecifications(a, b []core.FormatSpecification) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		aj, err := json.Marshal(a[i])
		if err != nil {
			return false
		}
		bj, err := json.Marshal(b[i])
		if err != nil || !bytes.Equal(aj, bj) {
			return false
		}
	}
	return true
}

// syncReason is err as the owner should read it.
func syncReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "the guide did not answer in time"
	case errors.Is(err, ErrTrashNotFound):
		return "the profile no longer exists in TRaSH Guides"
	case errors.Is(err, ErrDictionarryNotFound):
		return "the profile no longer exists in Profilarr (Dictionarry)"
	default:
		return err.Error()
	}
}
