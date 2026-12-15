package app

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/langfeat"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// automaticSubtitleWork runs in the shared broker's bounded playback worker.
func (a *App) automaticSubtitleWork(ctx context.Context, b *sessions.Broker, start sessions.PlayingSubtitleSession) {
	if a.subtitles == nil || a.playback == nil || a.trackprefs == nil || a.db == nil || a.cfg == nil {
		return
	}
	cfg := a.cfg.Read()
	lookup := cfg.OpenSubtitles.AutomaticPreferred
	atStart := start.OnStartTrack != nil
	// The startup worker only looks for an existing subtitle. Accepted playing
	// telemetry can translate after reusing the recorded, release-specific miss.
	translate := !atStart && cfg.Subtitles.TranslateMissing && a.lang != nil
	if !lookup && !translate {
		return
	}
	leaseSource := a.playback.LeaseSubtitleSource
	if atStart {
		leaseSource = a.playback.LeaseStartingSubtitleSource
	}
	lease, err := leaseSource(ctx, start.SourceID, start.SourceRevision)
	if err != nil {
		return
	}
	defer lease.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(lease.Context, cancel)
	defer stop()
	intents := sessions.NewSubtitleIntents(a.db)
	intent, err := intents.Snapshot(ctx, start.Access.Viewer.ID, start.Item)
	if err != nil {
		return
	}
	if intent.Manual || start.ManualSubtitle {
		a.log.Info("automatic subtitle skipped", "viewer", start.Access.Viewer.ID, "key", start.Item, "protocol", start.Access.Protocol, "reason", "manual_selection")
		return
	}
	current := func(ctx context.Context) (subtitles.AutomaticPlayback, error) {
		if cfg := a.cfg.Read(); !cfg.OpenSubtitles.AutomaticPreferred && !cfg.Subtitles.TranslateMissing {
			return subtitles.AutomaticPlayback{}, core.ErrNotAvailable
		}
		live, err := b.RevalidateSubtitleSession(ctx, start)
		if err != nil {
			return subtitles.AutomaticPlayback{}, err
		}
		if live.SourceID != start.SourceID || live.SourceRevision != start.SourceRevision || live.ManualSubtitle {
			return subtitles.AutomaticPlayback{}, core.ErrSourceChanged
		}
		now, err := intents.Snapshot(ctx, start.Access.Viewer.ID, start.Item)
		if err != nil {
			return subtitles.AutomaticPlayback{}, err
		}
		if now != intent {
			return subtitles.AutomaticPlayback{}, core.ErrSourceChanged
		}
		title, err := a.catalog.Get(ctx, start.Item)
		if err != nil {
			return subtitles.AutomaticPlayback{}, err
		}
		scope := trackprefs.Scope{Device: start.Access.Device.ID}
		if title.ShowKey != 0 {
			scope.Series = strconv.FormatInt(int64(title.ShowKey), 10)
		} else if title.Key.Kind() == core.KindEpisode {
			scope.Series = strconv.FormatInt(int64(core.ShowKey(title.Key.TMDB())), 10)
		}
		if section, ok := brokerSectionFor(func(core.MediaType) (int, bool) { return 0, false })(title.Type); ok {
			scope.Library = strconv.Itoa(section)
		}
		rules, understood, remembered, err := a.trackprefs.AutomaticSubtitleRules(ctx, start.Access.Viewer.ID, start.Item, title.Language, scope)
		if err != nil {
			return subtitles.AutomaticPlayback{}, err
		}
		source, ok := a.playback.Session(start.SourceID)
		if !ok || core.SourceRevision(source) != start.SourceRevision {
			return subtitles.AutomaticPlayback{}, core.ErrSourceChanged
		}
		release := ""
		if source.Resolution != nil {
			release = source.Resolution.Release.Name
		} else if translate && source.Source != nil {
			release = source.Source.Name()
		}
		audio := ""
		for _, stream := range source.Info.Streams {
			if stream.Type == "audio" && stream.Index == live.Options.AudioStream {
				audio = stream.Language
				break
			}
		}
		return subtitles.AutomaticPlayback{Title: title, Viewer: start.Access.Viewer.ID, Playing: true, AtStart: atStart, Remembered: remembered, Languages: rules.SubtitleLanguages, UnderstoodAudio: understood, SelectedAudio: audio, Preferences: subtitles.Preferences{Mode: rules.SubtitleMode, Style: rules.SubtitleStyle}, Streams: source.Info.Streams, Release: release}, nil
	}
	selectionUnavailable := "server_selection_unsupported"
	var selectTrack func(core.StreamInfo) error
	var publishTranslation func(core.StreamInfo)
	if frontendHostPolicy(start.Access.Protocol).AutomaticSubtitleSelection && a.frontends != nil {
		if inst, ok := a.frontends.registry.Instance(start.Access.Protocol); ok {
			if publisher, ok := inst.Handler().(interface {
				PublishPlayingTranslation(frontend.SessionAccess, core.RatingKey, string, core.StreamInfo)
			}); ok {
				publishTranslation = func(track core.StreamInfo) {
					publisher.PublishPlayingTranslation(start.Access, start.Item, start.SourceID, track)
				}
			}
			if selector, ok := inst.Handler().(interface {
				SelectAutomaticSubtitle(frontend.SessionAccess, core.RatingKey, core.StreamInfo) error
			}); ok {
				selectTrack = func(track core.StreamInfo) error {
					return selector.SelectAutomaticSubtitle(start.Access, start.Item, track)
				}
			} else {
				selectionUnavailable = "frontend_selection_handler_unavailable"
			}
		} else {
			selectionUnavailable = "frontend_not_mounted"
		}
	}
	target := subtitles.AutomaticTarget{Current: current, Attach: func(ctx context.Context, expected subtitles.AutomaticPlayback, track core.StreamInfo) error {
		// A worker begun at Open holds a found track until the stream has
		// started; every check below then runs as if it had started here.
		if atStart && start.AwaitPublication != nil {
			if err := start.AwaitPublication(ctx); err != nil {
				return err
			}
		}
		cfg := a.cfg.Read()
		isTranslation := strings.Contains(track.Title, langfeat.TranslatedSubtitleLabel)
		if (isTranslation && !cfg.Subtitles.TranslateMissing) || (!isTranslation && !cfg.OpenSubtitles.AutomaticPreferred) {
			return core.ErrNotAvailable
		}
		latest, err := current(ctx)
		if err != nil {
			return err
		}
		if latest.Release != expected.Release || latest.Preferences != expected.Preferences || !slices.Equal(latest.Languages, expected.Languages) || !slices.Contains(subtitles.NeededAutomaticLanguages(latest), track.Language) {
			return core.ErrSourceChanged
		}
		// Listing additional languages must not replace the viewer's primary
		// subtitle choice, including an embedded track in that language.
		primary := ""
		if latest.Remembered != nil {
			primary = langtag.Normalize(latest.Remembered.Language)
		} else {
			for _, lang := range latest.Languages {
				if primary = langtag.Normalize(lang); primary != "" {
					break
				}
			}
		}
		if isTranslation && preferredTranslationLanguage(latest) != track.Language {
			return core.ErrSourceChanged
		}
		selection := selectionUnavailable
		if track.Language != primary {
			selection = "additional_language"
		}
		err = lease.WithPublication(ctx, func(attach func(core.StreamInfo) (core.StreamInfo, error)) error {
			return intents.Publish(ctx, start.Access.Viewer.ID, start.Item, intent, func() error {
				return b.WithSubtitlePublication(start.Access.Viewer.ID, start.Item, func() error {
					var err error
					track, err = attach(track)
					if err != nil {
						return err
					}
					if isTranslation && publishTranslation != nil {
						publishTranslation(track)
					} else if selectTrack != nil && track.Language == primary {
						if err = selectTrack(track); err != nil {
							selection = "server_selection_failed"
						} else {
							selection = "server_selected"
						}
					}
					return nil
				})
			})
		})
		if err != nil {
			return err
		}
		if atStart {
			start.OnStartTrack(track)
		}
		if !isTranslation {
			a.subtitles.StartCorrection(lease.Context, latest.Title, track.ExternalURL, a.subtitleLeaseAccess(lease, latest.Release))
		}
		a.log.Info("automatic subtitle attached", "viewer", start.Access.Viewer.ID, "key", start.Item, "protocol", start.Access.Protocol, "stream", track.Index, "selection", selection)
		return nil
	}}
	var missing []string
	if lookup && a.subtitles.Enabled() {
		if translate {
			target.NoMatch = func(lang string) { missing = append(missing, lang) }
		}
		lookupCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		err = a.subtitles.RunAutomatic(lookupCtx, subtitles.NewAutomaticBudget(a.db), target)
		cancel()
		if err != nil && ctx.Err() == nil {
			a.log.Warn("automatic subtitle unavailable", "viewer", start.Access.Viewer.ID, "key", start.Item, "status", "error")
		}
	}
	if !translate || !a.cfg.Read().Subtitles.TranslateMissing {
		return
	}
	p, err := current(ctx)
	if err != nil {
		return
	}
	// A cached manual/provider pick may be absent from older clients' session
	// snapshots. It still satisfies the normal lookup before we spend on AI.
	p.Streams = append(slices.Clone(p.Streams), a.subtitles.ManualSidecars(p.Title, p.Streams)...)
	lang := preferredTranslationLanguage(p)
	if lang == "" || (lookup && a.subtitles.Enabled() && !slices.Contains(missing, lang)) {
		return
	}
	st, err := a.lang.TranslateForPlay(ctx, p.Title, lang, start.SourceRevision, p.Preferences.Style, func(ctx context.Context) (string, string, error) {
		if !a.cfg.Read().Subtitles.TranslateMissing {
			return "", "", core.ErrNotAvailable
		}
		latest, err := current(ctx)
		if err != nil {
			return "", "", err
		}
		latest.Streams = append(slices.Clone(latest.Streams), a.subtitles.ManualSidecars(latest.Title, latest.Streams)...)
		if preferredTranslationLanguage(latest) != lang {
			return "", "", core.ErrSourceChanged
		}
		return a.playingSubtitleText(ctx, latest.Title, lease, latest.Streams, lang, latest.Preferences.Style)
	})
	if err == nil && a.cfg.Read().Subtitles.TranslateMissing {
		_ = target.Attach(ctx, p, st)
	}
}

func (a *App) subtitleLeaseAccess(lease *playback.SubtitleSource, release string) subtitles.ReleaseAccess {
	info := core.CloneMediaInfo(lease.Session.Info)
	source := lease.Session.Source.ReleaseID()
	access := subtitles.ReleaseAccess{
		URL: lease.InputURL, Duration: info.Duration, Info: &info, Release: release,
		Source: source, EmbeddedCues: a.cachedEmbeddedCues(source, &info), Hold: lease.Hold,
	}
	if a.transcoder != nil {
		access.FFmpeg = a.transcoder.FFmpegPath()
	}
	return access
}

func preferredTranslationLanguage(p subtitles.AutomaticPlayback) string {
	wanted := p.Languages
	if p.Remembered != nil {
		wanted = []string{p.Remembered.Language}
	}
	needed := subtitles.NeededAutomaticLanguages(p)
	for _, raw := range wanted {
		lang := subtitles.SupportedLanguage(raw)
		if lang == "" {
			continue
		}
		if slices.Contains(needed, lang) {
			return lang
		}
		break
	}
	return ""
}
