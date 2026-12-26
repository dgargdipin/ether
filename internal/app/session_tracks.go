package app

import (
	"context"
	"strconv"

	"github.com/braedonsaunders/ether/internal/releasepolicy"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

type scopedTrackSource struct {
	*trackprefs.Service
	scope trackprefs.Scope
}

func (s scopedTrackSource) Select(ctx context.Context, viewer int64, key core.RatingKey, info core.MediaInfo, original string) (trackprefs.Selection, error) {
	selection, applied, err := s.Service.SelectScoped(ctx, viewer, key, info, original, s.scope)
	if err != nil || applied {
		return selection, err
	}
	return s.Service.Select(ctx, viewer, key, info, original)
}

// selectBrokerTracks translates wire stream indexes to the experience
// service's slice positions, then translates its result back for the encoder.
func selectBrokerTracks(ctx context.Context, prefs experience.TrackPreferences, viewer *core.Viewer, title *core.Title, info core.MediaInfo, opts core.DecideOptions, audioSet, subtitleSet bool, onError func(error)) (core.DecideOptions, error) {
	position := func(kind string, index int) (int, bool) {
		for i, stream := range info.Streams {
			if stream.Type == kind && stream.Index == index {
				return i, true
			}
		}
		return -1, false
	}
	selection := experience.TrackSelection{Audio: -1, Subtitle: -1, AudioSet: audioSet, SubtitleSet: subtitleSet}
	// An index that names no stream of that kind is no choice, as on real
	// Jellyfin: Streamyfin sends AudioStreamIndex 0 (the video stream) when
	// the item it read had no default audio index. The viewer's preferences
	// pick the track instead of failing the plan as NoCompatibleStream.
	if audioSet {
		if opts.AudioStream < 0 {
			selection.Audio, selection.AudioSet = -1, false
			opts.AudioStream = -1
		} else if pos, ok := position("audio", opts.AudioStream); ok {
			selection.Audio = pos
		} else {
			selection.Audio, selection.AudioSet = -1, false
			opts.AudioStream = -1
		}
	}
	if subtitleSet && opts.SubtitleStream >= 0 {
		var ok bool
		if selection.Subtitle, ok = position("subtitle", opts.SubtitleStream); !ok {
			selection.Subtitle, selection.SubtitleSet = -1, false
			opts.SubtitleStream = -1
		}
	}
	selected, err := prefs.Select(ctx, viewer, title.Key, info, title.Language, selection)
	if err != nil && onError != nil {
		onError(err)
	}
	if selected.AudioSet {
		if selected.Audio < 0 {
			opts.AudioStream = -1
		} else if selected.Audio >= len(info.Streams) || info.Streams[selected.Audio].Type != "audio" {
			return opts, core.ErrNotAvailable
		} else {
			opts.AudioStream = info.Streams[selected.Audio].Index
		}
	}
	if selected.SubtitleSet {
		if selected.Subtitle < 0 {
			opts.SubtitleStream = -1
		} else if selected.Subtitle >= len(info.Streams) || info.Streams[selected.Subtitle].Type != "subtitle" {
			return opts, core.ErrNotAvailable
		} else {
			opts.SubtitleStream = info.Streams[selected.Subtitle].Index
		}
	}
	filters, err := prefs.AudioFilters(ctx, viewer, info, selected, opts.AudioProcessing)
	if err != nil {
		if onError != nil {
			onError(err)
		}
	} else {
		opts.AudioFilters = filters
	}
	return opts, nil
}

// projectVersionAudio gives the detail serializers the same choice as the
// broker, keeping the original container dispositions intact.
func (a *App) projectVersionAudio(ctx context.Context, req core.ResolveRequest, versions []core.ReleaseVariant) {
	if req.Title == nil || req.User == nil || (req.Client.Protocol != "vela" && req.Client.Protocol != "jellyfin" && req.Client.Protocol != "emby") {
		return
	}
	for j := range versions {
		v := &versions[j]
		if v.Info.Estimated || len(v.Info.Streams) == 0 {
			continue
		}
		selector := v.ID
		if v.Auto && req.ResumePlayback && v.Release.ID == req.PlayedRelease {
			selector = req.PlayedSelector
		}
		lang := core.VersionSlotLanguage(selector)
		index := releasepolicy.AudioStreamForLanguage(v.Info, lang)
		showSubtitle := req.Client.Protocol == "vela" && v.Auto
		if index >= 0 {
			v.PreferredAudioStream = &index
			if !showSubtitle {
				continue
			}
		}
		if a.trackprefs == nil {
			continue
		}
		scope := playbackTrackScope(req.Client.ClientID, req.Title, brokerSectionFor(func(core.MediaType) (int, bool) { return 0, false }))
		source := scopedTrackSource{Service: a.trackprefs, scope: scope}
		media := v.Info
		if index >= 0 {
			media.PreferredAudioLanguage = lang
		}
		if tracks, err := source.Select(ctx, req.User.ID, req.Title.Key, media, req.Title.Language); err == nil {
			if index < 0 && tracks.Audio >= 0 {
				audio := media.Streams[tracks.Audio].Index
				v.PreferredAudioStream = &audio
			}
			if showSubtitle {
				subtitle := -1
				if tracks.Subtitle >= 0 {
					subtitle = media.Streams[tracks.Subtitle].Index
				}
				v.PreferredSubtitleStream = &subtitle
			}
		}
	}
}

// cachedCopyViewer applies the same scoped language rules as playback.
func (a *App) cachedCopyViewer(ctx context.Context, req core.ResolveRequest) (*core.User, error) {
	if req.User == nil || a.trackprefs == nil {
		return req.User, nil
	}
	scope := playbackTrackScope(req.Client.ClientID, req.Title, brokerSectionFor(func(core.MediaType) (int, bool) { return 0, false }))
	rules, _, err := a.trackprefs.ScopedRules(ctx, req.User.ID, scope)
	if err != nil {
		return nil, err
	}
	viewer := *req.User
	if len(rules.AudioLanguages) > 0 {
		viewer.AudioLanguages = rules.AudioLanguages
	}
	if len(rules.SubtitleLanguages) > 0 {
		viewer.SubtitleLanguages = rules.SubtitleLanguages
	}
	return &viewer, nil
}

func playbackTrackScope(deviceID string, title *core.Title, sectionFor func(core.MediaType) (int, bool)) trackprefs.Scope {
	scope := trackprefs.Scope{Device: deviceID}
	if title.ShowKey != 0 {
		scope.Series = title.ShowKey.String()
	} else if title.Key.Kind() == core.KindEpisode || title.Key.Kind() == core.KindSeason || title.Key.Kind() == core.KindShow {
		scope.Series = core.ShowKey(title.Key.TMDB()).String()
	}
	if section, ok := sectionFor(title.Type); ok {
		scope.Library = strconv.Itoa(section)
	}
	return scope
}
