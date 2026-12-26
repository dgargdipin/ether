package app

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/langfeat"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

// velaAttachedSubtitles reads the live source so an attachment that finishes
// during or after the opening response is visible on the next plan refresh.
func (a *App) velaAttachedSubtitles(b *sessions.Broker) vela.AttachedSubtitleReader {
	return func(ctx context.Context, access frontend.SessionAccess, id string, item core.RatingKey, revision string, known []core.StreamInfo, publish func(string, []core.StreamInfo)) {
		if b == nil || a.playback == nil || access.Protocol != "vela" || access.Viewer == nil || access.Owner || revision == "" {
			return
		}
		// The usual refresh has nothing to offer. Only acquire the owner gate
		// and check media policy when the local source has a candidate.
		ps, ok := a.playback.Session(b.PlayIDFor(id))
		if !ok || ps == nil || ps.UserID != access.Viewer.ID || ps.Key != item || frontend.PlaybackSourceRevision(ps) != revision || len(unlistedSidecars(ps.Info, known)) == 0 {
			return
		}
		_ = b.WithManualSubtitleSource(ctx, access, item, frontend.SubtitlePlaybackTarget{SessionID: id}, func(_ string, current *core.PlaySession) error {
			if current == nil || current.ID != ps.ID || frontend.PlaybackSourceRevision(current) != revision {
				return core.ErrSourceChanged
			}
			return a.playback.WithSourceSelection(ctx, current.ID, core.SourceRevision(current), func(info core.MediaInfo) error {
				if tracks := unlistedSidecars(info, known); len(tracks) > 0 {
					publish(revision, tracks)
				}
				return nil
			})
		})
	}
}

func unlistedSidecars(info core.MediaInfo, known []core.StreamInfo) []core.StreamInfo {
	var tracks []core.StreamInfo
	for _, track := range info.Streams {
		if track.Index < 0 || track.Type != "subtitle" || !track.External || !strings.HasPrefix(track.ExternalURL, "ether-subtitle:") || !frontend.IsTextSubtitle(track.Codec) {
			continue
		}
		if !slices.ContainsFunc(known, func(st core.StreamInfo) bool { return st.Index == track.Index }) {
			track.ExternalURL = ""
			track.Default = false
			tracks = append(tracks, track)
		}
	}
	return tracks
}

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
	if !lookup && !translate && !atStart {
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
		if cfg := a.cfg.Read(); !atStart && !cfg.OpenSubtitles.AutomaticPreferred && !cfg.Subtitles.TranslateMissing {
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
		scope := subtitleTrackScope(title, start.Access.Device.ID)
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
		prepared := subtitles.IsPreparedTrack(track.ExternalURL)
		if (isTranslation && !cfg.Subtitles.TranslateMissing) || (!isTranslation && !prepared && !cfg.OpenSubtitles.AutomaticPreferred) {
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
					} else if selectTrack != nil && track.Language == primary && (!prepared || track.Default) {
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
		if !isTranslation && !prepared {
			a.subtitles.StartCorrection(lease.Context, latest.Title, track.ExternalURL, a.subtitleLeaseAccess(lease, latest.Release))
		}
		a.log.Info("automatic subtitle attached", "viewer", start.Access.Viewer.ID, "key", start.Item, "protocol", start.Access.Protocol, "stream", track.Index, "selection", selection)
		return nil
	}, Source: automaticSubtitleSource(lease),
		PreparedSource: subtitles.PreparedTrackSource{ReleaseID: lease.Session.Source.ReleaseID(), Revision: start.SourceRevision, Size: lease.Session.Source.Size()},
	}
	budget := subtitles.NewAutomaticBudget(a.db)
	target.UsePrepared = func(ctx context.Context, p subtitles.AutomaticPlayback, track core.StreamInfo) error {
		if !a.subtitles.CanSelectPreparedTrack(ctx, budget, p.Viewer, p.Title.Key, start.SourceID, target.PreparedSource, track.ExternalURL) {
			return nil
		}
		if start.Access.Protocol == "plex" {
			track.ExternalURL = core.PreparedSubtitleWireKey(track.ExternalURL)
			track.Default = selectTrack != nil
		}
		if err := target.Attach(ctx, p, track); err != nil {
			return err
		}
		if track.Default {
			a.subtitles.StartPreparedTrack(ctx, a.preparedSubtitleWorker(lease.Context), budget, p.Viewer, p.Title.Key, start.SourceID, target.PreparedSource, track.ExternalURL)
		}
		return nil
	}
	if atStart {
		p, err := current(ctx)
		if err != nil || lease.Session.Info.Estimated || lease.Session.Info.StreamListIncomplete {
			return
		}
		p.Searching = start.OnStartSearch
		tracks := a.subtitles.PrepareTracks(ctx, a.background.Start, budget, p, target.PreparedSource, time.Now().Add(45*time.Second))
		if len(tracks) != 0 && a.subtitles.CanSelectPreparedTrack(ctx, budget, p.Viewer, p.Title.Key, start.SourceID, target.PreparedSource, tracks[0].ExternalURL) {
			tracks[0].Default = a.cfg.Read().OpenSubtitles.AutomaticPreferred
			_ = target.Attach(ctx, p, tracks[0])
		}
		return
	}
	var missing []string
	if lookup && a.subtitles.Enabled() {
		if translate {
			target.NoMatch = func(lang string) { missing = append(missing, lang) }
		}
		lookupCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		err = a.subtitles.RunAutomatic(lookupCtx, budget, target)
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

// automaticSubtitleSource lets NapiProjekt read the leased file's
// hash ranges through the playback reader (background priority, shared block
// cache, no read-ahead). Nothing is read unless such a provider asks.
func automaticSubtitleSource(lease *playback.SubtitleSource) *subtitles.AutomaticSource {
	if lease == nil || lease.Session == nil {
		return nil
	}
	_, size := lease.SearchFile()
	if size <= 0 {
		return nil
	}
	fps := 0.0
	for _, stream := range lease.Session.Info.Streams {
		if stream.Type == "video" && stream.FrameRate > 0 {
			fps = stream.FrameRate
			break
		}
	}
	return &subtitles.AutomaticSource{Revision: core.SourceRevision(lease.Session), Size: size, FPS: fps, ReadAt: lease.ReadSearchAt}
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
