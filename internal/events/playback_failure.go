package events

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/store"
)

// ReportablePlaybackFailure excludes background work and intermediate retry responses.
func ReportablePlaybackFailure(ctx context.Context, caps core.ClientCaps, err error) bool {
	return err != nil && !caps.NoPlaybackTelemetry && !core.IsBackgroundAnalysis(ctx) && !core.IsPlaybackProbe(ctx) &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, core.ErrPrepareSlow) && !errors.Is(err, core.ErrPreparing) &&
		!errors.Is(err, core.ErrDownloadQueued) && !errors.Is(err, core.ErrJobsBusy)
}

// PlaybackConsoleReason reads a diagnostic kept separate from the public error.
func PlaybackConsoleReason(err error) string {
	var failure interface{ PlaybackConsoleReason() string }
	if errors.As(err, &failure) {
		return logredact.Source(failure.PlaybackConsoleReason())
	}
	return ""
}

// PlaybackHistoryOutcome adds the diagnostic only when writing owner history.
func PlaybackHistoryOutcome(outcome core.AttemptOutcome, consoleReason string) core.AttemptOutcome {
	if consoleReason != "" {
		outcome.State = core.AttemptFailed
		outcome.Code = "plugin_source_open_failed"
		outcome.Detail = consoleReason
	}
	return outcome
}

// SetPlaybackFailureReason describes the failure without exposing provider URLs or credentials.
func (p *PlaybackSessionFailedPayload) SetPlaybackFailureReason(err error, title *core.Title) {
	var picked *core.PickedVersionError
	if errors.As(err, &picked) && picked.Cause != nil {
		err = picked.Cause
	}
	var pin *core.PinnedReleaseError
	var unreleased *core.UnreleasedError
	var limit *core.ServerStreamLimitError
	var viewerLimit *core.ViewerStreamLimitError
	var bedtime *core.ErrBedtime
	var providerLimit *core.ProviderConnectionCapError
	var audio *core.RequiredAudioLanguageError
	var indexers *core.IndexersPausedError
	var sourceAuth *core.SourceAuthError
	var refusal core.PlaybackRefusal
	var throttled *core.DebridThrottleError
	var profile *core.NoProfileReleaseError
	var differentTitles *core.OnlyDifferentTitlesError
	var copies interface{ OtherCopiesTried() bool }
	p.OtherCopiesTried = errors.As(err, &copies) && copies.OtherCopiesTried()
	var ownerReason interface{ PlaybackOwnerReason() string }
	var delivery interface{ PlaybackDeliveryDetail() string }
	indexerBudget := core.IndexerBudgetDetail(err)
	p.ReasonCode, p.Reason = "playback_failed", cmp.Or(p.Error, "playback stopped unexpectedly")
	switch {
	case errors.Is(err, core.ErrSourceAuth):
		name := ""
		if errors.As(err, &sourceAuth) {
			name = logredact.Source(core.IndexerDisplayLabel(sourceAuth.Indexer))
		}
		p.Indexer = name
		p.ReasonSubject = name
		p.ReasonCode = "indexer_login_rejected"
		p.Reason = cmp.Or(p.Indexer, "An indexer") + " rejected Ether's login — check its API key in Sources > Indexers"
	case errors.Is(err, core.ErrPreparing), errors.Is(err, core.ErrPrepareSlow), errors.Is(err, core.ErrJobsBusy), store.IsDatabaseWriteContention(err):
		p.ReasonCode, p.Reason = "preparing", "The source is still getting ready"
	case errors.Is(err, core.ErrDownloadQueued):
		p.ReasonCode, p.Reason = "download_queued", "The download is queued"
	case !core.SourceRetryAt(err).IsZero():
		p.ReasonCode, p.Reason = "source_cooldown", p.Error
		var cooldown core.EarliestSourceCooldown
		cooldown.Add(err)
		if failure := cooldown.Failure(); failure != nil {
			if name := core.IndexerDisplayLabel(failure.Account); name != "" {
				failure.Account = name
			} else {
				failure.Account = "Download service"
			}
			p.Reason = failure.Error()
		}
	case errors.Is(err, core.ErrLocalRootOffline), errors.As(err, &pin) && errors.Is(pin.Cause, core.ErrLocalRootOffline):
		p.ReasonCode, p.Reason = "local_root_offline", core.LocalRootOfflineMessage
	case errors.As(err, &pin):
		p.ReasonCode, p.Reason = "pinned_release_failed", "pinned release couldn't play: "+logredact.Source(cmp.Or(pin.Reason, "the source could not be opened"))
	case errors.As(err, &unreleased):
		p.TitleName = cmp.Or(p.TitleName, unreleased.Title)
		p.ReasonCode, p.Reason = "unreleased", "not released yet"
		if !unreleased.Date.IsZero() {
			p.ReleaseDate = unreleased.Date.Format("2006-01-02")
			p.Reason = "not released until " + unreleased.Date.Format("2 Jan 2006")
			if unreleased.ExpectedDigital {
				p.Reason = "digital release expected on " + unreleased.Date.Format("2 Jan 2006")
			}
		} else if unreleased.ExpectedDigital {
			p.Reason = "the digital release date hasn't been confirmed"
		}
	case errors.Is(err, core.ErrUnreleased):
		p.ReasonCode, p.Reason = "unreleased", "not released yet"
		if title != nil && !title.Released.IsZero() {
			p.ReleaseDate = title.Released.Format("2006-01-02")
			p.Reason = "not released until " + title.Released.Format("2 Jan 2006")
		}
	case errors.Is(err, core.ErrContentRating):
		p.ReasonCode, p.Reason = "content_rating", "blocked by this viewer's content rating"
	case errors.Is(err, core.ErrPlaybackContentPolicy):
		p.ReasonCode, p.Reason = "content_policy", "this viewer can't play this title under their access rules"
	case errors.As(err, &bedtime):
		switch bedtime.Limit {
		case core.TimeLimitDailyWatch:
			p.ReasonCode, p.Reason = bedtime.Code(), "this viewer's daily watch time is used up"
		case core.TimeLimitItemsInARow:
			p.ReasonCode, p.Reason = bedtime.Code(), "this viewer reached their episodes-in-a-row limit"
		default:
			p.ReasonCode, p.Reason = "bedtime", "playback is blocked by this viewer's bedtime settings"
		}
	case errors.As(err, &refusal):
		p.ReasonCode = string(refusal)
		p.ReasonSubject = logredact.Source(cmp.Or(p.Viewer.DisplayName, p.Viewer.Username))
		viewer := cmp.Or(p.ReasonSubject, "this viewer")
		switch refusal {
		case core.PlaybackViewerMissing:
			p.Reason = "Ether could not find the viewer for this request"
		case core.PlaybackViewerInactive:
			p.Reason = viewer + " is inactive"
		case core.PlaybackRemoteDisabled:
			p.Reason = "Remote streaming is off for " + viewer
		case core.PlaybackPolicyUnavailable:
			p.Reason = "Ether could not read the playback rules for " + viewer
		case core.PlaybackPolicyDenied:
			p.Reason = "The playback rules for " + viewer + " refused this request"
		case core.PlaybackClientMissing:
			p.Reason = "The device sent no client ID"
		case core.PlaybackSessionViewerClash:
			p.Reason = "Another viewer's session is using this ID"
		case core.PlaybackSessionClientClash:
			p.Reason = "Another device's session is using this ID"
		case core.PlaybackSessionProtocolClash:
			p.Reason = "Another app's session is using this ID"
		case core.PlaybackSessionIDInvalid:
			p.Reason = "The app sent an invalid session ID"
		case core.PlaybackRequestInvalid:
			p.Reason = "The app sent an invalid playback request"
		case core.PlaybackPlanExpired:
			p.Reason = "The app waited too long to start playback"
		case core.PlaybackBitrateChanged:
			p.Reason = "The stream would exceed the current quality limit"
		default:
			p.Reason = "This viewer isn't allowed to play here"
		}
	case errors.Is(err, core.ErrPlexSignInRejected):
		p.ReasonCode, p.Reason = "plex_sign_in_rejected", core.ErrPlexSignInRejected.Error()
	case errors.Is(err, core.ErrUnauthorized):
		p.ReasonCode, p.Reason = "access_denied", "this viewer isn't allowed to play here"
	case errors.As(err, &providerLimit):
		p.ReasonCode, p.Reason = "provider_stream_limit", logredact.Source(providerLimit.Error())
		if providerLimit.Max > 0 && providerLimit.InUse > 0 {
			p.Reason += fmt.Sprintf(" (%d of %d in use)", providerLimit.InUse, providerLimit.Max)
		}
	case errors.As(err, &viewerLimit):
		p.ReasonCode, p.Reason = "stream_limit", fmt.Sprintf("stream limit reached (%d of %d in use)", viewerLimit.InUse, viewerLimit.Limit)
	case errors.As(err, &limit) && limit.Limit > 0:
		p.ReasonCode, p.Reason = "stream_limit", fmt.Sprintf("server stream limit reached (%d of %d in use)", limit.Limit, limit.Limit)
	case errors.As(err, &delivery):
		p.ReasonCode, p.Reason = "playback_capacity", logredact.Source(delivery.PlaybackDeliveryDetail())
	case errors.Is(err, core.ErrStreamLimit):
		p.ReasonCode, p.Reason = "stream_limit", "stream limit reached"
	case errors.Is(err, core.ErrVersionUnavailable):
		p.ReasonCode, p.Reason = "version_unavailable", "the selected version is no longer available"
	case errors.Is(err, core.ErrClientConversionRefused):
		p.ReasonCode, p.Reason = "client_conversion_refused", "The app asked to play without converting, and no version can play that way."
	case errors.Is(err, core.ErrVideoTranscodingDisabled):
		p.ReasonCode, p.Reason = "video_conversion_off", "this device needs video conversion, which is turned off"
	case errors.As(err, &audio):
		p.ReasonCode, p.Reason = "required_audio_missing", logredact.Source(audio.Error())
	case errors.Is(err, core.ErrTrackNotInRelease):
		p.ReasonCode, p.Reason = "track_not_in_release", core.TrackNotInReleaseMessage
	case errors.Is(err, core.ErrKindCandidatesRejected):
		p.ReasonCode, p.Reason = "no_matching_version", core.KindNoPlayableVersionMessage
		if errors.As(err, &ownerReason) {
			p.Reason = cmp.Or(ownerReason.PlaybackOwnerReason(), p.Reason)
		}
	case errors.As(err, &throttled):
		p.ReasonCode, p.Reason = "download_service_busy", "Download service asked Ether to slow down"
		if name := core.IndexerDisplayLabel(throttled.Provider); name != "" {
			p.Reason = name + " asked Ether to slow down"
		}
	case indexerBudget != "":
		p.ReasonCode = "indexer_budget_exhausted"
		p.Reason = indexerBudget
	case errors.Is(err, core.ErrBudgetExhausted):
		p.ReasonCode, p.Reason = "source_budget_exhausted", "A source reached its limit"
	case errors.As(err, &indexers):
		p.ReasonCode, p.Reason = "search_paused", "Indexer searches paused after repeated timeouts"
		var names []string
		for _, name := range indexers.Names {
			if name = core.IndexerDisplayLabel(name); name != "" {
				names = append(names, name)
			}
		}
		if len(names) > 0 {
			p.Reason = strings.Join(names, ", ") + " paused after repeated timeouts"
		}
	case errors.Is(err, core.ErrArchiveUnstreamable):
		p.ReasonCode, p.Reason = "unsupported_archive", "the release uses an archive format Ether can't play"
	case errors.Is(err, core.ErrArticleMissing):
		p.ReasonCode, p.Reason = "source_missing", "part of the release is missing from the provider"
	case errors.Is(err, core.ErrArticleCorrupt):
		p.ReasonCode, p.Reason = "source_damaged", "part of the release is damaged"
	case errors.Is(err, core.ErrDebridAuth):
		p.ReasonCode, p.Reason = "provider_sign_in_failed", "the download provider rejected the server's sign-in"
	case errors.Is(err, core.ErrPlaybackAlreadyStopped):
		p.ReasonCode, p.Reason = core.PlaybackAlreadyStoppedCode, core.ErrPlaybackAlreadyStopped.Error()
	case errors.Is(err, context.Canceled) && (p.Error == "" || p.Error == core.AppStoppedWaiting):
		p.ReasonCode, p.Reason = "canceled", core.AppStoppedWaiting
	case errors.Is(err, core.ErrPlaybackSourceTimeout):
		p.ReasonCode, p.Reason = "timeout", core.CopyCheckTimeoutMessage
	case errors.Is(err, context.DeadlineExceeded):
		p.ReasonCode, p.Reason = "timeout", "the source took too long to respond"
	case errors.Is(err, core.ErrNoSources), errors.Is(err, core.ErrNoTorrentSources):
		p.ReasonCode, p.Reason = "no_sources", "No sources are set up to search for this title"
	case errors.Is(err, core.ErrDownloadPaused):
		p.ReasonCode, p.Reason = "downloads_paused", "Downloads paused after the download service refused requests"
	case errors.Is(err, core.ErrDownloadLimit):
		p.ReasonCode, p.Reason = "download_limit", "The download service has no room for another download"
	case errors.Is(err, core.ErrDownloadRefused):
		p.ReasonCode, p.Reason = "download_refused", "The download service refused to start the download"
	case errors.Is(err, core.ErrNotCached):
		p.ReasonCode, p.Reason = "copy_not_ready", core.CopyNotReadyMessage
	case errors.Is(err, core.ErrReleaseRejected) && errors.As(err, &ownerReason):
		p.ReasonCode, p.Reason = "release_unavailable", cmp.Or(ownerReason.PlaybackOwnerReason(), core.ErrReleaseRejected.Error())
	case errors.Is(err, core.ErrReleaseIdentity):
		p.ReasonCode, p.Reason = "release_identity_rejected", core.CopyTitleMismatchMessage
	case errors.Is(err, core.ErrWrongContent):
		p.ReasonCode, p.Reason = "wrong_content", core.CopyTitleMismatchMessage
	case errors.Is(err, core.ErrDebridAddPaced):
		p.ReasonCode, p.Reason = "source_unavailable", core.CopyCheckTimeoutMessage
	case errors.Is(err, core.ErrSourceUnavailable):
		p.ReasonCode, p.Reason = "source_unavailable", "the media source is temporarily unavailable"
		if errors.As(err, &ownerReason) {
			p.Reason = cmp.Or(ownerReason.PlaybackOwnerReason(), p.Reason)
		}
	case errors.Is(err, core.ErrNoCopyFound):
		p.ReasonCode, p.Reason = "no_release", core.ErrNoCopyFound.Error()
		if errors.As(err, &differentTitles) {
			p.Reason = logredact.Source(differentTitles.Error())
		}
	case errors.As(err, &profile):
		p.QualityProfile = profile.Profile
		p.ReasonCode, p.Reason = "release_unavailable", logredact.Source(profile.Error())
	case errors.Is(err, core.ErrNotAvailable):
		p.ReasonCode, p.Reason = "no_release", "no release found yet"
		if p.Error != "" && p.Error != core.ErrNotAvailable.Error() {
			p.ReasonCode, p.Reason = "release_unavailable", p.Error
		}
	case errors.Is(err, core.ErrNotFound):
		p.ReasonCode, p.Reason = "title_not_found", "the title could not be found"
	}
}

// PublishPlaybackAttemptFailure reports failures that occur before a session exists.
func (b *Bus) PublishPlaybackAttemptFailure(ctx context.Context, stage string, user *core.User, key core.RatingKey, title *core.Title, caps core.ClientCaps, err error, detail string, requested time.Time) {
	if b == nil || (user == nil && !errors.Is(err, core.ErrPlexSignInRejected)) || !ReportablePlaybackFailure(ctx, caps, err) {
		return
	}
	p := PlaybackSessionFailedPayload{Stage: stage, Error: strings.TrimSpace(logredact.Source(detail)), ConsoleReason: PlaybackConsoleReason(err)}
	if !requested.IsZero() {
		p.RequestedAtMS = requested.UnixMilli()
	}
	if user != nil {
		p.Viewer = PlaybackViewerContext{ID: user.ID, Username: user.Username, DisplayName: user.Title}
	}
	p.Client = PlaybackClientContext{
		AttemptID: caps.ClientAttemptID, ID: caps.ClientID, Name: cmp.Or(caps.DeviceName, caps.Device), Product: caps.Product,
		Platform: caps.Platform, Protocol: string(caps.Protocol), Version: caps.Version,
	}
	if key != 0 {
		p.TitleKey = key.String()
	} else if title != nil {
		p.TitleKey = title.Title
	}
	if title != nil {
		p.TitleName, p.ShowTitle = title.Title, title.ShowTitle
		p.Season, p.Episode = title.Season, title.Episode
		if title.Type == core.TypeEpisode {
			p.MediaType = "episode"
		}
	}
	p.SetPlaybackFailureReason(err, title)
	_ = b.PublishTyped(EventPlaybackSessionFailed, p, WithCorrelation(Correlation{
		ViewerID: p.Viewer.ID, TitleID: p.TitleKey, DeviceID: caps.ClientID,
	}), WithPlaybackQueryStats(ctx))
}

// AttemptOutcome exposes the same reason already sent to event subscribers.
func (p PlaybackSessionFailedPayload) AttemptOutcome() core.AttemptOutcome {
	state := core.AttemptFailed
	switch p.ReasonCode {
	case "canceled":
		state = core.AttemptCanceled
	case "source_cooldown", "indexer_budget_exhausted", "source_budget_exhausted", "search_paused", "download_service_busy", "preparing", "download_queued", "more_candidates":
		state = core.AttemptDeferred
	case "content_rating", "content_policy", "bedtime", "access_denied", "plex_sign_in_rejected", core.PlaybackAlreadyStoppedCode,
		string(core.PlaybackViewerMissing), string(core.PlaybackViewerInactive), string(core.PlaybackRemoteDisabled),
		string(core.PlaybackPolicyUnavailable), string(core.PlaybackPolicyDenied), string(core.PlaybackClientMissing),
		string(core.PlaybackSessionViewerClash), string(core.PlaybackSessionClientClash), string(core.PlaybackSessionProtocolClash),
		string(core.PlaybackSessionIDInvalid), string(core.PlaybackRequestInvalid), string(core.PlaybackPlanExpired), string(core.PlaybackBitrateChanged),
		"release_identity_rejected", "wrong_content", "release_rejected":
		state = core.AttemptRejected
	case "no_release", "no_matching_version":
		state = core.AttemptEmpty
	}
	return core.AttemptOutcome{
		State: state, Code: p.ReasonCode, Stage: p.Stage,
		Detail: logredact.Source(cmp.Or(p.Reason, p.Error)), Subject: p.ReasonSubject, ReleaseDate: p.ReleaseDate,
		Profile: p.QualityProfile, OtherCopies: p.OtherCopiesTried,
	}
}

// DetailedPlaybackFailure identifies start failures with an owner-only reason.
func DetailedPlaybackFailure(err error) bool {
	var refusal core.PlaybackRefusal
	return errors.As(err, &refusal) || errors.Is(err, core.ErrSourceAuth)
}

func PlaybackStartOutcome(stage string, err error, title *core.Title, detail string, user *core.User) core.AttemptOutcome {
	p := PlaybackSessionFailedPayload{Stage: stage, Error: detail}
	if user != nil {
		p.Viewer = PlaybackViewerContext{DisplayName: user.Title, Username: user.Username}
	}
	p.SetPlaybackFailureReason(err, title)
	return p.AttemptOutcome()
}

// ClassifyAttempt uses the playback failure vocabulary for resolver searches
// and local diagnostics too. It does not affect admission or retry decisions.
func ClassifyAttempt(stage string, err error, title *core.Title, detail string) core.AttemptOutcome {
	if err == nil {
		return core.AttemptOutcome{State: core.AttemptSucceeded, Stage: stage}
	}
	p := PlaybackSessionFailedPayload{Stage: stage, Error: logredact.Source(detail)}
	p.SetPlaybackFailureReason(err, title)
	switch {
	case errors.Is(err, core.ErrMoreCandidates):
		p.ReasonCode = "more_candidates"
	case errors.Is(err, core.ErrWrongContent) && p.ReasonCode != "track_not_in_release":
		p.ReasonCode = "wrong_content"
	case errors.Is(err, core.ErrReleaseRejected) && p.ReasonCode == "playback_failed":
		p.ReasonCode = "release_rejected"
	}
	outcome := p.AttemptOutcome()
	outcome.RetryAt = core.SourceRetryAt(err)
	return outcome
}
