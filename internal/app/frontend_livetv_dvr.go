package app

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

var (
	_ frontend.LiveRecordingRuleCreator = surfaceLiveTV{}
	_ frontend.LiveDVR                  = surfaceLiveTV{}
	_ frontend.LiveRecordingCatalogue   = surfaceLiveTV{}
)

type liveTVRecordingResult struct {
	Recording frontend.LiveRecording
	Rule      frontend.LiveRecordingRule
	Created   bool
}

type liveRecordInvalidError string

func (e liveRecordInvalidError) Error() string { return string(e) }
func (e liveRecordInvalidError) Is(target error) bool {
	return target == frontend.ErrLiveRecordingInvalid
}

// recorder resolves the signed-in viewer for a recording call. A delegated
// credential keeps its flag, so it can never record.
func (s surfaceLiveTV) recorder(ctx context.Context, v *core.Viewer) (*core.User, error) {
	u, err := s.viewer(ctx, v)
	if err != nil {
		return nil, err
	}
	copy := *u
	u = &copy
	u.Delegated = u.Delegated || v.Delegated
	if err := liveRecordError(s.app.livetv.DVRRecordAccess(ctx, u)); err != nil {
		return nil, err
	}
	return u, nil
}

func (s surfaceLiveTV) LiveRecordAccess(ctx context.Context, v *core.Viewer) error {
	_, err := s.recorder(ctx, v)
	return err
}

func (s surfaceLiveTV) LiveRecordings(ctx context.Context, v *core.Viewer, from, until time.Time) ([]frontend.LiveRecording, []frontend.LiveRecordingRule, error) {
	u, err := s.recorder(ctx, v)
	if err != nil {
		return nil, nil, err
	}
	jobs, err := s.app.livetv.DVRViewerJobs(ctx, u, from, until)
	if err != nil {
		return nil, nil, liveRecordError(err)
	}
	rules, err := s.app.livetv.DVRViewerRules(ctx, u)
	if err != nil {
		return nil, nil, liveRecordError(err)
	}
	out := make([]frontend.LiveRecording, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, liveRecording(j))
	}
	outRules := make([]frontend.LiveRecordingRule, 0, len(rules))
	for _, r := range rules {
		outRules = append(outRules, liveRecordingRule(r))
	}
	return out, outRules, nil
}

func (s surfaceLiveTV) RecordLiveProgramme(ctx context.Context, v *core.Viewer, programmeID string) (frontend.LiveRecording, error) {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), v)
		in.ID = programmeID
		return callLiveTVWorker[frontend.LiveRecording](ctx, s.app, "dvr-once", in)
	}
	u, err := s.recorder(ctx, v)
	if err != nil {
		return frontend.LiveRecording{}, err
	}
	j, err := s.app.livetv.DVRRecordProgramme(s.withApp(ctx), u, programmeID)
	if err != nil {
		return frontend.LiveRecording{}, liveRecordError(err)
	}
	return liveRecording(j), nil
}

func (s surfaceLiveTV) RecordLiveSeries(ctx context.Context, v *core.Viewer, programmeID string) (frontend.LiveRecordingRule, error) {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), v)
		in.ID = programmeID
		return callLiveTVWorker[frontend.LiveRecordingRule](ctx, s.app, "dvr-series", in)
	}
	u, err := s.recorder(ctx, v)
	if err != nil {
		return frontend.LiveRecordingRule{}, err
	}
	r, err := s.app.livetv.DVRRecordSeries(s.withApp(ctx), u, programmeID)
	if err != nil {
		return frontend.LiveRecordingRule{}, liveRecordError(err)
	}
	return liveRecordingRule(r), nil
}

func (s surfaceLiveTV) CreateLiveRecordingRule(ctx context.Context, v *core.Viewer, programmeID string) (frontend.LiveRecordingRuleResult, error) {
	u, err := s.recorder(ctx, v)
	if err != nil {
		return frontend.LiveRecordingRuleResult{}, err
	}
	ctx = s.withApp(ctx)
	if s.app.liveTVRemote() {
		in := liveTVWorkFor(ctx, u)
		in.ID = programmeID
		return callLiveTVWorker[frontend.LiveRecordingRuleResult](ctx, s.app, "dvr-create-rule", in)
	}
	return s.app.createLiveRecordingRule(ctx, u, programmeID)
}

func (a *App) createLiveRecordingRule(ctx context.Context, u *core.User, programmeID string) (frontend.LiveRecordingRuleResult, error) {
	rule, job, outcome, err := a.livetv.DVRCreateSeriesForAiring(ctx, u, programmeID)
	if err != nil {
		return frontend.LiveRecordingRuleResult{}, liveRecordError(err)
	}
	result := frontend.LiveRecordingRuleResult{Rule: liveRecordingRule(rule), Outcome: outcome}
	if job.ID != "" {
		rec := liveRecording(job)
		result.Recording = &rec
	}
	return result, nil
}

func (s surfaceLiveTV) CancelLiveRecording(ctx context.Context, v *core.Viewer, id string) error {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), v)
		in.ID = id
		_, err := callLiveTVWorker[any](ctx, s.app, "dvr-cancel", in)
		return err
	}
	u, err := s.recorder(ctx, v)
	if err != nil {
		return err
	}
	_, err = s.app.livetv.DVRCancelJob(ctx, u, id)
	return liveRecordError(err)
}

func (s surfaceLiveTV) DeleteLiveRecordingRule(ctx context.Context, v *core.Viewer, id string) error {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), v)
		in.ID = id
		_, err := callLiveTVWorker[any](ctx, s.app, "dvr-delete", in)
		return err
	}
	u, err := s.recorder(ctx, v)
	if err != nil {
		return err
	}
	return liveRecordError(s.app.livetv.DVRDeleteRule(ctx, u, id))
}

func liveRecordError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, livetv.ErrDVROff):
		return frontend.ErrLiveRecordingOff
	case errors.Is(err, livetv.ErrDVRNotAllowed):
		return frontend.ErrLiveRecordingNotAllowed
	case errors.Is(err, livetv.ErrDVRRecordingElsewhere):
		return frontend.ErrLiveRecordingElsewhere
	case errors.Is(err, livetv.ErrDVRInvalid):
		return liveRecordInvalidError(err.Error())
	}
	return err
}

func liveRecording(j dvr.Job) frontend.LiveRecording {
	return frontend.LiveRecording{
		ID: j.ID, ProgrammeID: j.Programme.ID, ChannelID: j.Programme.ChannelID, Title: j.Programme.Title,
		Start: j.Programme.Start, End: j.Programme.End, Status: string(j.Status), RuleID: j.RuleID,
		Options: frontend.LiveRecordingOptions{PrePad: &j.PrePad, PostPad: &j.PostPad},
		Programme: frontend.LiveTVProgramme{ID: j.Programme.ID, ChannelID: j.Programme.ChannelID, Start: j.Programme.Start, End: j.Programme.End,
			Item: frontend.LiveTVItem{Title: j.Programme.Title, Summary: j.Programme.Summary, GUID: j.Programme.GUID,
				ShowGUID: j.Programme.ShowGUID, ShowTitle: j.Programme.ShowTitle, EpisodeTitle: j.Programme.EpisodeTitle,
				MediaType: j.Programme.MediaType, Thumb: j.Programme.Thumb, Rating: j.Programme.Rating,
				Genres: append([]string(nil), j.Programme.Genres...), Season: j.Programme.Season, Episode: j.Programme.Episode,
				Premiere: j.Programme.Premiere, ReleasedMS: j.Programme.ReleasedMS}},
	}
}

func liveRecordingRule(r dvr.Rule) frontend.LiveRecordingRule {
	opts := frontend.LiveRecordingOptions{PrePad: &r.PrePad, PostPad: &r.PostPad, ChannelID: &r.ChannelID, SlotMinute: &r.SlotMinute, NewOnly: &r.NewOnly}
	keep := 0
	switch r.Keep.Mode {
	case dvr.KeepUntilWatched:
		opts.KeepMode = frontend.LiveRecordingUntilWatched
	case dvr.KeepUntilSpace:
		opts.KeepMode = frontend.LiveRecordingUntilSpace
	case dvr.KeepLatest:
		keep = r.Keep.N
	case dvr.KeepDays:
		keep = -r.Keep.N
	}
	if opts.KeepMode == "" {
		opts.KeepLatest = &keep
	}
	return frontend.LiveRecordingRule{ID: r.ID, Title: r.Title, ChannelID: r.ChannelID, ProgrammeID: r.ProgrammeID, ShowGUID: r.ShowGUID,
		Kind: frontend.LiveRecordingRuleKind(r.Kind), Options: opts}
}

func (s surfaceLiveTV) LiveDVRDefaults(ctx context.Context, v *core.Viewer, change *frontend.LiveRecordingOptions) (frontend.LiveRecordingOptions, error) {
	u, err := s.recorder(ctx, v)
	if err != nil {
		return frontend.LiveRecordingOptions{}, err
	}
	if change != nil {
		if !u.IsOwner {
			return frontend.LiveRecordingOptions{}, frontend.ErrForbidden
		}
		if err := s.app.cfg.Update(func(c *config.Config) error {
			if change.PrePad != nil {
				c.LiveTV.DVR.PrePadSeconds = int(change.PrePad.Seconds())
			}
			if change.PostPad != nil {
				c.LiveTV.DVR.PostPadSeconds = int(change.PostPad.Seconds())
			}
			return nil
		}); err != nil {
			return frontend.LiveRecordingOptions{}, err
		}
	}
	pre, post := s.app.livetv.DVRDefaultPadding()
	return frontend.LiveRecordingOptions{PrePad: &pre, PostPad: &post}, nil
}

func (s surfaceLiveTV) LiveDVRLibrary(ctx context.Context, v *core.Viewer, movie, ensure bool) (core.LibraryID, error) {
	if _, err := s.recorder(ctx, v); err != nil {
		return 0, err
	}
	l := s.app.liveDVRLibrary
	if l == nil || l.libs == nil {
		return 0, core.ErrNotAvailable
	}
	if ensure {
		if err := l.registerOnce(ctx); err != nil {
			return 0, err
		}
	}
	lib, err := s.LiveRecordingLibrary(ctx, v, movie)
	return lib.LibraryID, err
}

func (s surfaceLiveTV) LiveRecordingLibrary(ctx context.Context, v *core.Viewer, movie bool) (frontend.View, error) {
	if _, err := s.viewer(ctx, v); err != nil {
		return frontend.View{}, err
	}
	if s.app.libraries == nil {
		return frontend.View{}, core.ErrNotAvailable
	}
	kind := dvrTVKind
	if movie {
		kind = dvrMoviesKind
	}
	lib, err := s.app.libraries.ByPluginKind(ctx, dvrLibraryPlugin, kind)
	if errors.Is(err, libraries.ErrDeleted) {
		return frontend.View{}, core.ErrNotFound
	}
	if err != nil {
		return frontend.View{}, err
	}
	return frontend.View{LibraryID: lib.ID, Name: lib.Name}, nil
}

func (s surfaceLiveTV) CreateLiveSubscription(ctx context.Context, v *core.Viewer, id string, series bool, opts frontend.LiveRecordingOptions) (frontend.LiveRecording, frontend.LiveRecordingRule, bool, error) {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), v)
		in.ID = id
		in.Series, in.Recording = series, opts
		result, err := callLiveTVWorker[liveTVRecordingResult](ctx, s.app, "dvr-create", in)
		return result.Recording, result.Rule, result.Created, err
	}
	u, err := s.recorder(ctx, v)
	if err != nil {
		return frontend.LiveRecording{}, frontend.LiveRecordingRule{}, false, err
	}
	ctx = s.withApp(ctx)
	if series {
		r, created, err := s.app.livetv.DVRCreateSeries(ctx, u, id, opts)
		return frontend.LiveRecording{}, liveRecordingRule(r), created, liveRecordError(err)
	}
	j, created, err := s.app.livetv.DVRCreateOnce(ctx, u, id, opts)
	return liveRecording(j), frontend.LiveRecordingRule{}, created, liveRecordError(err)
}

func (s surfaceLiveTV) UpdateLiveSubscription(ctx context.Context, v *core.Viewer, id string, series bool, opts frontend.LiveRecordingOptions) error {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), v)
		in.ID = id
		in.Series, in.Recording = series, opts
		_, err := callLiveTVWorker[any](ctx, s.app, "dvr-update", in)
		return err
	}
	u, err := s.recorder(ctx, v)
	if err != nil {
		return err
	}
	err = s.app.livetv.DVRUpdateSubscription(s.withApp(ctx), u, id, series, opts)
	if errors.Is(err, dvr.ErrRunning) {
		return frontend.ErrLiveRecordingBusy
	}
	return liveRecordError(err)
}

func (s surfaceLiveTV) ReplanLiveSubscriptions(ctx context.Context, v *core.Viewer) error {
	if s.appsOffered() && s.app.liveTVRemote() {
		in := liveTVWorkFor(s.withApp(ctx), v)
		_, err := callLiveTVWorker[any](ctx, s.app, "dvr-replan", in)
		return err
	}
	u, err := s.recorder(ctx, v)
	if err != nil {
		return err
	}
	return liveRecordError(s.app.livetv.DVRReplan(ctx, u))
}
