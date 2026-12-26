package silo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/caps"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
)

func (i *instance) installationID() string {
	return i.id[:8] + "-" + i.id[8:12] + "-" + "4" + i.id[13:16] + "-" + "8" + i.id[17:20] + "-" + i.id[20:]
}

// traceStartFailure records the exact stage a playback start died at
// (NV-2 instrument-first: cold first-Play failures previously left only a
// bare 422 with no stage, release or estimated flag to act on).
func (i *instance) traceStartFailure(stage string, err error, extra ...any) {
	if i.host.Log == nil {
		return
	}
	args := []any{"stage", stage, "err", err}
	args = append(args, extra...)
	i.host.Log.Error("silo playback start failed", args...)
}

func siloValidPosition(seconds float64) bool {
	return seconds >= 0 && seconds <= float64((1<<63-1)/int64(time.Second))
}

func installationChanged(w http.ResponseWriter) {
	problemReply(w, http.StatusConflict, map[string]any{"type": "/problems/installation_changed", "title": "Playback installation changed", "status": http.StatusConflict, "detail": "Refresh playback capabilities before retrying."})
}

type siloHDRDetails struct {
	HDR10           bool  `json:"hdr10"`
	HDR10Plus       bool  `json:"hdr10_plus"`
	HLG             bool  `json:"hlg"`
	DVProfiles      []int `json:"dolby_vision_profiles"`
	DVProfileLevels []struct {
		Profile int `json:"profile"`
	} `json:"dolby_vision_profile_levels"`
}

type startRequest struct {
	Context struct {
		Deliveries map[string]struct {
			Enabled     bool     `json:"enabled"`
			Supported   bool     `json:"supported_on_device"`
			Containers  []string `json:"containers"`
			VideoCodecs []string `json:"video_codecs"`
			// AudioDecode lists codecs the player decodes itself for this
			// delivery (for example ExoPlayer/FFmpeg software TrueHD/DTS on an
			// Android tablet without an AV receiver).
			AudioDecode []string `json:"audio_decode_codecs"`
			// AudioPassthrough lists codecs the device bitstreams to its
			// audio output (TrueHD, DTS-HD to an AV receiver) without decoding
			// them; codecs_audio lists only what it decodes.
			AudioPassthrough []string        `json:"audio_passthrough_codecs"`
			HDRDetails       *siloHDRDetails `json:"hdr_details"`
			Subtitles        struct {
				ASSStyling      bool  `json:"ass_styling"`
				FontAttachments bool  `json:"font_attachments"`
				SidecarText     *bool `json:"sidecar_text"`
				// NativeEmbedded lists the container/codec pairs the player
				// demuxes and renders itself from the original file.
				NativeEmbedded []struct {
					Container string   `json:"container"`
					Codecs    []string `json:"codecs"`
					Identity  string   `json:"track_identity"`
				} `json:"native_embedded"`
			} `json:"subtitles"`
		} `json:"deliveries"`
	} `json:"client_playback_context"`
	Features         []string `json:"client_features"`
	FileID           string   `json:"file_id"`
	AllowAlternates  *bool    `json:"allow_alternate_versions"`
	ProfileID        string   `json:"profile_id"`
	InstallationID   string   `json:"installation_id"`
	Attempt          string   `json:"playback_attempt_id"`
	Protocol         int      `json:"protocol_version"`
	Quality          string   `json:"quality_preference"`
	BandwidthKbps    int      `json:"bandwidth_estimate_kbps"`
	Position         float64  `json:"start_position"`
	Audio            *int     `json:"audio_track_index"`
	Subtitle         *int     `json:"subtitle_track_index"`
	SubtitleFidelity string   `json:"subtitle_fidelity_preference"`
	Capabilities     struct {
		Video            []string `json:"codecs_video"`
		Audio            []string `json:"codecs_audio"`
		Containers       []string `json:"containers"`
		HDR              bool     `json:"hdr"`
		Resolution       string   `json:"max_resolution"`
		AudioPassthrough struct {
			PassthroughCodecs []string `json:"passthrough_codecs"`
		} `json:"audio_passthrough"`
		HDRDetails *siloHDRDetails `json:"hdr_details"`
	} `json:"client_capabilities"`
}

func (i *instance) playbackStart(w http.ResponseWriter, r *http.Request) {
	requested := time.Now()
	v, _, err := i.deviceViewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Sessions == nil || i.host.Capabilities == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "Bad Request", 400)
		return
	}
	var b startRequest
	if json.Unmarshal(raw, &b) != nil || b.Protocol != 3 || b.InstallationID == "" || b.Attempt == "" || !siloValidPosition(b.Position) {
		http.Error(w, "Bad Request", 400)
		return
	}
	if b.InstallationID != i.installationID() {
		installationChanged(w)
		return
	}
	if b.ProfileID != "" && b.ProfileID != i.viewerWireID(r.Context(), v.ID) {
		http.Error(w, "Forbidden", 403)
		return
	}
	strict := negotiatesDirectDelivery(b.Features)
	if strict && (!v.IsOwner || v.Delegated) {
		directDeliveryProblem(w, http.StatusForbidden, frontend.DirectDeliveryOwnerRequired)
		return
	}
	d := device(r)
	height, _ := strconv.Atoi(strings.TrimSuffix(b.Capabilities.Resolution, "p"))
	qualityHeight, _ := strconv.Atoi(strings.TrimSuffix(b.Quality, "p"))
	mobile := caps.Mobile(frontend.ClientCaps{Product: d.Client, Platform: d.Platform, DeviceName: d.DeviceName})
	if (!mobile || frontend.IsCatchUpGUID(b.FileID)) && qualityHeight > 0 && (height == 0 || qualityHeight < height) {
		height = qualityHeight
	}
	// The original file plays any codec the device decodes (including player
	// software decoders listed under original_http.audio_decode_codecs on
	// tablets without an AV receiver) or bitstreams to a receiver.
	appendUnique := func(dst []string, items ...string) []string {
		for _, item := range items {
			if item = strings.ToLower(strings.TrimSpace(item)); item != "" && !slices.Contains(dst, item) {
				dst = append(dst, item)
			}
		}
		return dst
	}
	videoCodecs := appendUnique(nil, b.Capabilities.Video...)
	audioCodecs := appendUnique(nil, b.Capabilities.Audio...)
	audioCodecs = appendUnique(audioCodecs, b.Capabilities.AudioPassthrough.PassthroughCodecs...)
	containers := appendUnique(nil, b.Capabilities.Containers...)
	hdr10 := b.Capabilities.HDR
	var dvProfiles []int
	mergeHDR := func(h *siloHDRDetails) {
		if h == nil {
			return
		}
		if h.HDR10 || h.HDR10Plus || h.HLG {
			hdr10 = true
		}
		for _, p := range h.DVProfiles {
			if p > 0 && !slices.Contains(dvProfiles, p) {
				dvProfiles = append(dvProfiles, p)
			}
		}
		for _, pl := range h.DVProfileLevels {
			if pl.Profile > 0 && !slices.Contains(dvProfiles, pl.Profile) {
				dvProfiles = append(dvProfiles, pl.Profile)
			}
		}
	}
	mergeHDR(b.Capabilities.HDRDetails)
	if original, ok := b.Context.Deliveries["original_http"]; ok && original.Enabled && original.Supported {
		videoCodecs = appendUnique(videoCodecs, original.VideoCodecs...)
		audioCodecs = appendUnique(audioCodecs, original.AudioDecode...)
		audioCodecs = appendUnique(audioCodecs, original.AudioPassthrough...)
		containers = appendUnique(containers, original.Containers...)
		mergeHDR(original.HDRDetails)
	}
	budget := 0
	if (b.Quality == "" || b.Quality == "auto") && b.BandwidthKbps >= 100 && b.BandwidthKbps <= 1_000_000 {
		budget = probeBudget(b.BandwidthKbps)
	}
	cap, err := i.host.Capabilities.Build(i.identityContext(r), frontend.CapabilityRequest{Viewer: v, Device: caps.DeviceInfo{Protocol: "silo", ClientID: d.ID, Product: d.Client, Platform: d.Platform, Version: d.Version, DeviceName: d.DeviceName, VideoCodecs: videoCodecs, AudioCodecs: audioCodecs, Containers: containers, MaxHeight: height, MaxBitrateKbps: budget, HDR10: hdr10, DolbyVision: len(dvProfiles) > 0, DVProfiles: dvProfiles}, UserAgent: r.UserAgent()})
	if err != nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	// A server HLS stream carries the selected embedded text track as a WebVTT
	// rendition, read with the picture instead of extracted from the file.
	cap.Client.HLSTextRenditions = slices.Contains(b.Features, "hls_subtitle_renditions_v1")
	scope := frontend.VersionScope{Viewer: v, Device: d, Protocol: "silo", Caps: cap.Client}
	if frontend.IsCatchUpGUID(b.FileID) {
		if strict {
			directDeliveryProblem(w, http.StatusConflict, frontend.DirectDeliveryOriginalRequired)
			return
		}
		i.startCatchUp(w, r, v, b, cap.Client)
		return
	}
	// A channel GUID or live channel file_id tunes through the same live
	// session as Jellyfin and Plex instead of a catalogue file.
	channel, liveFile, err := i.resolveLiveFile(r, v, b.FileID)
	if err != nil {
		notFound(w)
		return
	}
	if strict && liveFile {
		directDeliveryProblem(w, http.StatusConflict, frontend.DirectDeliveryOriginalRequired)
		return
	}
	// One deadline spans offer resolution through the final match, inside
	// the TV client's 45s start bound, so a stalled candidate cannot hold
	// the POST open silently until the client gives up.
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	var offer frontend.SourceOffer
	var key frontend.RatingKey
	versionHandle := ""
	if !liveFile {
		if i.host.SourceOffers == nil {
			i.versionUnavailable(w, errors.New("source offers are not configured"), "source offers")
			return
		}
		offer, err = i.host.SourceOffers.Resolve(ctx, scope, b.FileID)
		if err != nil || offer.Target.Item == 0 || (offer.Target.VersionHandle == "") == (offer.Target.DetailSource == "") {
			if errors.Is(err, frontend.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			if err == nil {
				err = fmt.Errorf("offer for item %d has an invalid selector", offer.Target.Item)
			}
			i.versionUnavailable(w, err, "resolve source offer")
			return
		}
		key, versionHandle = offer.Target.Item, offer.Target.VersionHandle
	}
	planner, hasDetailPlanner := i.host.Sessions.(frontend.DetailPlanner)
	if (versionHandle != "" && i.host.VersionHandles == nil) || (offer.Target.DetailSource != "" && (!hasDetailPlanner || offer.Target.ETag == "")) {
		i.versionUnavailable(w, fmt.Errorf("version %q detail %q etag %q planner %v", versionHandle, offer.Target.DetailSource, offer.Target.ETag, hasDetailPlanner), "version handle")
		return
	}
	direct, hls := true, true
	if b.Context.Deliveries != nil {
		d, ok := b.Context.Deliveries["original_http"]
		direct = ok && d.Enabled && d.Supported
		h, ok := b.Context.Deliveries["hls"]
		hls = ok && h.Enabled && h.Supported
	}
	if !direct && !hls || (liveFile && !hls) {
		i.traceStartFailure("delivery-selection", nil, "file_id", b.FileID, "direct", direct, "hls", hls, "live", liveFile)
		http.Error(w, "Playback unavailable", 422)
		return
	}
	if strict && !direct {
		i.traceStartFailure("strict-delivery", nil, "file_id", b.FileID, "direct", direct, "hls", hls)
		directDeliveryProblem(w, http.StatusConflict, frontend.DirectDeliveryOriginalRequired)
		return
	}
	options := frontend.DecideOptions{DirectPlay: direct, DirectStream: hls, AudioStream: -1, SubtitleStream: -1}
	options.QualityPinned = qualityHeight > 0
	if mobile && qualityHeight > 0 {
		options.MaxHeight = qualityHeight
	}
	if (b.Audio != nil && *b.Audio < 0) || (b.Subtitle != nil && *b.Subtitle < -1) {
		http.Error(w, "Bad Request", 400)
		return
	}
	audioOrdinal, audioLanguage := b.Audio, ""
	if b.Audio != nil && offer.Target.EstimatedAudio != "" {
		// The client chose from the languages listed before the probe. That
		// position says nothing about the file's tracks, even if the probe
		// has finished since.
		audioOrdinal, audioLanguage = nil, offer.Target.AudioLanguageAt(*b.Audio)
	}
	pos := time.Duration(b.Position * float64(time.Second))
	if liveFile {
		// The live edge is the only start. A file position would seek a tuner.
		pos = 0
	} else if versionHandle != "" {
		pos = i.skipIntroAtStart(r.WithContext(ctx), v, scope, key, versionHandle, pos)
		b.Position = float64(pos) / float64(time.Second)
	}
	// The playback start is the viewer pressing Play.
	plan, err := i.host.Sessions.Plan(ctx, frontend.PlanRequest{Viewer: v, Device: d, Protocol: "silo", Item: key, Channel: channel, Version: versionHandle, ListedRelease: offer.Target.ListedRelease, DetailSource: offer.Target.DetailSource, ExpectedSourceETag: offer.Target.ETag, Caps: cap.Client, Intent: frontend.PlayIntent{ExactVersion: versionHandle != "", AllowVersionFallback: true, KeepVersion: b.AllowAlternates != nil && !*b.AllowAlternates, Options: options, AllowTranscoding: &hls, AudioOrdinal: audioOrdinal, AudioLanguage: audioLanguage, SubtitleOrdinal: b.Subtitle, Position: pos, PlaybackID: b.Attempt, ClientSessionID: b.InstallationID, DeclaredCaps: channel == "" && len(videoCodecs) > 0, ViewerPlay: true}})
	if err != nil {
		i.traceStartFailure("plan", err, "file_id", b.FileID, "version_handle", versionHandle, "direct", direct, "hls", hls)
		if writePlaybackSourceProblem(w, err, r.Header.Get("Accept-Language")) {
			return
		}
		if !detailedPlaybackError(err, r.Header.Get("Accept-Language")) {
			i.versionUnavailable(w, err, "plan")
			return
		}
		i.playbackError(w, v, err, r.Header.Get("Accept-Language"))
		return
	}
	if strict && plan.Decision.Kind != "directplay" {
		i.traceStartFailure("decision", nil, "file_id", b.FileID, "kind", plan.Decision.Kind, "release", plan.ReleaseID, "estimated", plan.Media.Estimated, "direct", direct, "hls", hls)
		directDeliveryProblem(w, http.StatusConflict, frontend.DirectDeliveryOriginalRequired)
		return
	}
	// The effective file id names the concrete file actually opened. When the
	// requested offer was logical (Auto/placeholder/detail), mint its durable
	// concrete pin now — before Open — so a track-switch restart reopens this
	// exact file instead of re-resolving the menu. Any failure keeps the
	// requested id; session matching below stays tied to the original offer.
	effectiveFileID := b.FileID
	if !liveFile && plan.ReleaseID != "" && i.host.VersionHandles != nil && i.host.SourceOffers != nil {
		requestedConcrete := false
		if versionHandle != "" {
			if target, terr := i.host.VersionHandles.Resolve(ctx, scope, versionHandle); terr == nil && target.Release == plan.ReleaseID {
				requestedConcrete = true
			}
		}
		if !requestedConcrete {
			// No concrete pin could be minted for the file actually opened:
			// say so with an empty effective id rather than echoing the
			// logical requested id, which a client would trust as a restart
			// pin and could reopen a different release on a track switch.
			effectiveFileID = ""
			if handle, herr := i.host.VersionHandles.Issue(ctx, scope, key, plan.ReleaseID); herr == nil && handle != "" {
				if recorder, ok := i.host.VersionHandles.(frontend.VersionOfferRecorder); ok {
					recorder.RememberVersionOffer(scope, handle, frontend.ReleaseVariant{
						ID: plan.ReleaseID, Release: frontend.Release{ID: plan.ReleaseID}, Info: plan.Media,
					})
				}
				offerCtx := ctx
				if r.Header.Get("X-Silo-Source-Offers") != "token-v1" {
					offerCtx = frontend.WithLegacySourceOffers(offerCtx)
				}
				if issued, ierr := i.host.SourceOffers.Issue(offerCtx, scope, frontend.SourceOfferTarget{Item: key, VersionHandle: handle}); ierr == nil && issued.ID != "" {
					effectiveFileID = issued.ID
				}
			}
		}
	}
	session, err := i.host.Sessions.Open(ctx, frontend.OpenRequest{Protocol: "silo", PlanID: plan.ID, Viewer: v, Device: d})
	openedAt := time.Now()
	if err != nil {
		i.traceStartFailure("open", err, "file_id", b.FileID, "release", plan.ReleaseID, "estimated", plan.Media.Estimated)
		if writePlaybackSourceProblem(w, err, r.Header.Get("Accept-Language")) {
			return
		}
		if !detailedPlaybackError(err, r.Header.Get("Accept-Language")) {
			i.versionUnavailable(w, err, "open")
			return
		}
		i.playbackError(w, v, err, r.Header.Get("Accept-Language"))
		return
	}
	unlockPlan := i.lockPlaybackPlan(session.ID)
	defer unlockPlan()
	if liveFile {
		hydrateLivePlan(&plan, session.Media)
	}
	access := frontend.SessionAccess{Viewer: v, Device: d, Protocol: "silo", Owner: strict}
	if liveFile {
		route := i.streamDecision(r, access, session.ID, plan.Decision)
		plan.Decision.Kind, plan.Decision.VideoCopy, plan.Decision.Reason = route.Kind, route.VideoCopy, route.Reason
	}
	matchOffer := func() error {
		if liveFile {
			return nil
		}
		current, err := i.host.SourceOffers.Resolve(ctx, scope, b.FileID)
		if err != nil {
			return err
		}
		if current.ID != offer.ID || current.Target != offer.Target {
			return frontend.ErrSourceGone
		}
		if offer.Target.DetailSource != "" {
			return planner.MatchDetailSession(ctx, scope, offer.Target.DetailSource, session.ID)
		}
		return i.host.VersionHandles.MatchSession(ctx, scope, versionHandle, session.ID)
	}
	if err = matchOffer(); err != nil {
		i.traceStartFailure("match-offer", err, "file_id", b.FileID, "release", plan.ReleaseID, "estimated", plan.Media.Estimated)
		i.stopFailedAdmission(r.Context(), access, session.ID)
		i.versionUnavailable(w, err, "match offer")
		return
	}
	if offer.Target.DetailSource != "" {
		pos = i.skipDetailSourceAtStart(r, scope, key, plan.Media, pos)
		b.Position = pos.Seconds()
	}
	if !liveFile {
		// The preferred subtitle lookup runs beside the stream start;
		// AddStartupSubtitle below claims it once the stream is up.
		frontend.BeginStartupSubtitle(r.Context(), i.host.Sessions, access, session.ID, &plan, requested, openedAt)
	}

	format := frontend.StreamDirect
	if liveFile || plan.Decision.Kind != "directplay" {
		format = frontend.StreamHLS
	}
	media, err := i.host.Sessions.StartStream(r.Context(), access, session.ID, frontend.StreamRequest{Format: format, Position: pos, RequireProviderRedirect: strict})
	if err != nil {
		i.traceStartFailure("start-stream", err, "file_id", b.FileID, "release", plan.ReleaseID, "estimated", plan.Media.Estimated, "kind", plan.Decision.Kind)
		i.stopFailedAdmission(r.Context(), access, session.ID)
		i.playbackError(w, v, err, r.Header.Get("Accept-Language"))
		return
	}
	// Admission finishes only after stream preparation and one last exact
	// selector check. Later expiry does not revoke the independent session.
	if err = matchOffer(); err != nil {
		i.traceStartFailure("match-offer-after-stream", err, "file_id", b.FileID, "release", plan.ReleaseID, "estimated", plan.Media.Estimated)
		i.stopFailedAdmission(r.Context(), access, session.ID)
		i.versionUnavailable(w, err, "match offer after stream")
		return
	}
	if !strings.HasPrefix(media, "/sessions/media/") {
		i.stopFailedAdmission(r.Context(), access, session.ID)
		http.Error(w, "Playback unavailable", 503)
		return
	}
	if !liveFile {
		ctx := frontend.WithStartupTrackDeadline(r.Context(), requested, openedAt)
		delivery := "original_http"
		if format == frontend.StreamHLS {
			delivery = "hls"
		}
		if sidecarText := b.Context.Deliveries[delivery].Subtitles.SidecarText; sidecarText != nil && !*sidecarText {
			ctx = frontend.WithStartupSubtitleSelection(ctx, false)
		}
		frontend.AddStartupSubtitle(ctx, i.host.Sessions, access, session.ID, &plan)
		subtitle := plan.SubtitleStream()
		plan.Decision = i.streamDecision(r, access, session.ID, plan.Decision)
		plan.SelectedSubtitle = &subtitle
	}
	output, requireAuthoredFidelity := i.projectPlayback(r, access, session.ID, b, plan, format, liveFile, cap.Client.HLSTextRenditions, "", b.Position)
	setEffectiveMediaFileID(output, effectiveFileID, b.FileID)
	delivery := siloDelivery(format, plan.Decision)
	if liveFile {
		if session.LiveQualityUnavailable {
			output["available_qualities"] = []any{}
		}
		live := (frontend.HostConfig{}).LiveTV
		if i.host.HostConfig != nil {
			live = i.host.HostConfig().LiveTV
		}
		output["livePolicy"] = live.LatencyPolicy()
	}
	document := siloPlanDocument(session.ID, output)
	i.rememberPlan(session.ID, playbackPlan{format: format, live: liveFile, strict: strict, effectiveFileID: effectiveFileID, baseID: plan.ID, delivery: delivery, requireAuthored: requireAuthoredFidelity, body: document, start: raw, media: plan.Media, hlsRenditions: cap.Client.HLSTextRenditions, decision: plan.Decision, baseDecision: plan.Decision, subtitle: plan.SubtitleStream(), viewerID: v.ID, deviceID: d.ID, liveQualityUnavailable: session.LiveQualityUnavailable, liveCaps: cap.Client})
	reply(w, 201, document)
}

func siloDelivery(format frontend.StreamFormat, decision frontend.Decision) string {
	if format == frontend.StreamDirect {
		return "original_http"
	}
	if decision.VideoCopy {
		return "server_remux_hls"
	}
	return "server_transcode_hls"
}

func (i *instance) streamDecision(r *http.Request, access frontend.SessionAccess, id string, fallback frontend.Decision) frontend.Decision {
	if reader, ok := i.host.Sessions.(frontend.StreamDecisionReader); ok {
		if decision, err := reader.StreamDecision(context.WithoutCancel(r.Context()), access, id); err == nil {
			return decision
		}
	}
	return fallback
}

func (i *instance) projectPlayback(r *http.Request, access frontend.SessionAccess, accessID string, b startRequest, plan frontend.PlayPlan, format frontend.StreamFormat, liveFile, renditions bool, revision string, position float64) (map[string]any, bool) {
	delivery := siloDelivery(format, plan.Decision)
	proto, mime := "http_progressive", "video/"+plan.Media.Container
	media := siloMediaURL(accessID, format)
	if format == frontend.StreamHLS {
		proto, mime = "hls", "application/vnd.apple.mpegurl"
	} else if revision != "" {
		media += "?sourceRevision=" + revision
	}
	media = appendDeliveryMarker(media, access.Owner && format == frontend.StreamDirect)
	source := map[string]any{"media_file_id": b.FileID, "hdr10_plus": false, "dv_enhancement_layer": "unknown"}
	if plan.Media.Estimated {
		// The client must probe this file itself before admitting it; the
		// server could not reach it to verify any facts.
		source["estimated"] = true
	}
	if !plan.Media.Estimated {
		if plan.Media.Duration > 0 {
			source["duration_seconds"] = plan.Media.Duration.Seconds()
		}
		if plan.Media.Container != "" {
			source["container"] = plan.Media.Container
		}
		if plan.Media.BitrateKbps > 0 {
			source["bitrate_kbps"] = plan.Media.BitrateKbps
		}
	}
	recipe := map[string]any{"video_codec": plan.Decision.VideoCodec, "audio_codec": plan.Decision.AudioCodec, "bitrate_kbps": plan.Decision.BitrateKbps}
	hdr10, hdr10Plus, hlg, dv := false, false, false, false
	sourceHeight := 0
	streams := plan.Media.Streams
	if plan.Media.Estimated {
		streams = nil
	}
	video := plan.Media.Video()
	for idx, s := range streams {
		if &streams[idx] == video {
			rangeName := siloObservedRange(plan.Media, s)
			if !plan.Media.Estimated && s.HDR10Plus != nil {
				source["hdr10_plus"] = *s.HDR10Plus
			}
			if !plan.Media.Estimated && s.DolbyVisionELPresent != nil && !*s.DolbyVisionELPresent {
				source["dv_enhancement_layer"] = "none"
			}
			if plan.Decision.VideoCopy && !plan.Decision.ToneMap {
				hdr10 = rangeName == "hdr10" || rangeName == "hdr10_plus"
				hdr10Plus = !plan.Media.Estimated && s.HDR10Plus != nil && *s.HDR10Plus
				hlg = rangeName == "hlg"
				dv = rangeName == "dolby_vision" && !plan.Decision.StripDolbyVision
			}
			source["video_codec"] = s.Codec
			source["width"] = s.Width
			source["height"] = s.Height
			if s.Height > sourceHeight {
				sourceHeight = s.Height
			}
			source["bit_depth"] = s.BitDepth
			source["video_profile"] = s.Profile
			source["video_level"] = s.Level
			source["frame_rate"] = s.FrameRate
			source["color_range"] = "unknown"
			if s.ColorRange != "" {
				source["color_range"] = s.ColorRange
			}
			if rangeName != "" {
				source["dynamic_range"] = rangeName
			}
			width, height := s.Width, s.Height
			if !plan.Decision.VideoCopy {
				width, height = frontend.OutputGeometry(&s, plan.Decision.MaxHeight)
			}
			if width > 0 && height > 0 {
				recipe["width"], recipe["height"] = width, height
			}
			if s.FrameRate > 0 {
				recipe["frame_rate"] = s.FrameRate
			}
			if plan.Decision.ToneMap {
				rangeName = "sdr"
			}
			if rangeName != "" {
				recipe["dynamic_range"] = rangeName
			}
		}
		if s.Type == "audio" && s.Index == plan.Decision.AudioStream {
			source["audio_codec"] = s.Codec
			source["audio_channels"] = s.Channels
			if s.ChannelLayout != "" {
				source["audio_layout"] = s.ChannelLayout
			}
			if plan.Decision.AudioCopy {
				if s.Channels > 0 {
					recipe["audio_channels"] = s.Channels
				}
				if s.ChannelLayout != "" {
					recipe["audio_layout"] = s.ChannelLayout
				}
			} else if plan.Decision.AudioChannels > 0 {
				recipe["audio_channels"] = plan.Decision.AudioChannels
			}
		}
	}
	selected, subtitle, fidelityPolicy, requireAuthoredFidelity, assStylingPreserved := i.siloTracks(siloTrackInputs{r: r, viewer: access.Viewer, access: access, sessionID: accessID, start: b, media: frontend.MediaInfo{Container: plan.Media.Container, Streams: streams}, format: format, delivery: delivery, live: liveFile, hlsRenditions: renditions, audioStream: plan.Decision.AudioStream, subtitleStream: plan.SubtitleStream(), burn: plan.Decision.BurnSubtitles})
	stream := map[string]any{"url": media, "protocol": proto, "container": plan.Media.Container, "mime_type": mime, "headers": map[string]string{"X-Silo-Device-Id": access.Device.ID}, "header_refresh": "none"}
	if format == frontend.StreamHLS {
		stream["container"] = "hls"
	}
	timeline := map[string]any{"source_start_seconds": position, "stream_origin_seconds": 0, "player_start_seconds": position, "timeline_offset_seconds": 0, "can_seek_anywhere": true, "seek_restoration": "player_position"}
	if format == frontend.StreamHLS {
		timeline["stream_origin_seconds"] = position
		timeline["player_start_seconds"] = 0
		timeline["timeline_offset_seconds"] = position
	}
	if liveFile {
		timeline["source_start_seconds"] = float64(0)
		timeline["stream_origin_seconds"] = float64(0)
		timeline["player_start_seconds"] = float64(0)
		timeline["timeline_offset_seconds"] = float64(0)
		timeline["can_seek_anywhere"] = false
	}
	audioClaim := map[string]any{"passthrough": false, "atmos_preserved": false}
	if plan.Decision.AudioCodec != "" {
		audioClaim["codec"] = plan.Decision.AudioCodec
	}
	if plan.Decision.Reason != "" {
		audioClaim["reason"] = plan.Decision.Reason
	}
	qualities := siloQualityMenu(sourceHeight)
	encodeHeight := sourceHeight
	if plan.Decision.MaxHeight > 0 {
		encodeHeight = plan.Decision.MaxHeight
	}
	output := map[string]any{"protocol_version": 3, "plan_id": plan.ID, "session_id": accessID, "delivery": delivery, "plan_attempt_key": plan.ID, "stream": stream, "timeline": timeline, "selected_tracks": selected, "effective_recipe": recipe, "claims": map[string]any{"video": map[string]any{"hdr10": hdr10, "hdr10_plus": hdr10Plus, "hlg": hlg, "dolby_vision": dv}, "audio": audioClaim, "subtitles": map[string]any{"ass_styling_preserved": assStylingPreserved, "bitmap_overlay": false, "bitmap_sidecar": false}}, "subtitle": subtitle, "transformations": siloTransformations(plan), "applied_quirks": []any{}, "runtime_corrections": []any{}, "degradation_warnings": []any{}, "decision_reason": plan.Decision.Reason, "requested_media_file_id": b.FileID, "effective_media_file_id": b.FileID, "source": source, "subtitle_fidelity_policy": fidelityPolicy, "available_qualities": qualities}
	if active := siloActiveQuality(b.Quality, qualities, !liveFile && plan.Decision.VideoCopy, encodeHeight); active != "" {
		output["active_quality"] = active
	}
	return output, requireAuthoredFidelity
}

// setEffectiveMediaFileID records the concrete file id actually opened on a
// projected plan. A failed concrete pin reports an empty effective id while
// the source keeps the requested file id.
func setEffectiveMediaFileID(output map[string]any, effective, requested string) {
	output["effective_media_file_id"] = effective
	source, _ := output["source"].(map[string]any)
	if source == nil {
		return
	}
	if effective != "" {
		source["media_file_id"] = effective
	} else {
		source["media_file_id"] = requested
	}
}

func hydrateLivePlan(plan *frontend.PlayPlan, sessionMedia *frontend.MediaInfo) {
	if sessionMedia != nil {
		plan.Media = *sessionMedia
	}
	if len(plan.Media.Streams) == 0 {
		plan.Media.Estimated = true
	}
	plan.Decision.VideoCopy = true
	plan.Decision.AudioCopy = true
	for _, s := range plan.Media.Streams {
		if s.Type == "video" && s.Codec != "" {
			plan.Decision.VideoCodec = s.Codec
		}
		if s.Type == "audio" && plan.Decision.AudioStream < 0 {
			plan.Decision.AudioStream = s.Index
			if s.Codec != "" {
				plan.Decision.AudioCodec = s.Codec
			}
			if s.Channels > 0 {
				plan.Decision.AudioChannels = s.Channels
			}
		}
	}
	if plan.Decision.VideoCodec == "" {
		plan.Decision.VideoCodec = "h264"
	}
	if plan.Decision.AudioCodec == "" {
		plan.Decision.AudioCodec = "aac"
	}
	if plan.Decision.Reason == "" {
		plan.Decision.Reason = "live_remux_hls"
	}
}

// siloMediaURL is the only stream address the Apple TV client will play.
// Direct play is the session itself. HLS, including remux and transcode, is
// the session master. A grant in the path is rejected before the request.
// resolveLiveFile maps an On Now play_content_id or live channel file_id to
// the neutral channel id. Any other file id is a catalogue offer. A channel id
// the viewer cannot tune is not a catalogue miss.
func (i *instance) resolveLiveFile(r *http.Request, v *frontend.Viewer, fileID string) (string, bool, error) {
	channelGUID := ""
	if _, err := ids.ParseGUID(ids.Channel, fileID); err == nil {
		channelGUID = fileID
	} else if isLiveChannelFileID(fileID) {
		channelGUID = i.resolveLiveChannelFileID(r.Context(), fileID)
		if channelGUID == "" {
			return "", false, frontend.ErrNotFound
		}
	} else {
		return "", false, nil
	}
	if i.host.LiveTV == nil {
		return "", false, frontend.ErrNotFound
	}
	ch, err := i.host.LiveTV.ResolveChannelGUID(r.Context(), v, channelGUID)
	if err != nil || ch.ID == "" {
		if err == nil {
			err = frontend.ErrNotFound
		}
		return "", false, err
	}
	return ch.ID, true, nil
}

func (i *instance) resolveLiveChannelFileID(ctx context.Context, fileID string) string {
	if !isLiveChannelFileID(fileID) {
		return ""
	}
	n, _ := ids.ParseDecimal(fileID)
	guid, err := i.host.IDs.Resolve(ctx, "silo", "live-channel", int32(n-compactSplit))
	if err == nil {
		if _, err := ids.ParseGUID(ids.Channel, guid); err == nil {
			return guid
		}
		return ""
	}
	if n <= derivedStart || !errors.Is(err, frontend.ErrNotFound) {
		return ""
	}
	channelID, err := i.host.IDs.Resolve(ctx, "xtream", "channel", int32(n-derivedStart))
	if err != nil {
		return ""
	}
	guid, _ = ids.StringGUID(ids.Channel, channelID)
	// The caller still checks the selected channel against this viewer.
	return guid
}

func siloMediaURL(sessionID string, format frontend.StreamFormat) string {
	if format == frontend.StreamHLS {
		return "/api/v2/playback/transcode/" + sessionID + "/master.m3u8"
	}
	return "/api/v2/stream/" + sessionID
}

type playbackPlan struct {
	replacement string
	format      frontend.StreamFormat
	live        bool
	// strict is the ether_direct_delivery_only_v1 negotiation this session
	// was started with. Every issued media URL for it keeps the marker.
	strict bool
	// effectiveFileID is the concrete file id the start plan actually opened.
	effectiveFileID string
	baseID          string
	delivery        string
	requireAuthored bool
	body            map[string]any
	// start is the start request the session was admitted with. A track or
	// quality change is planned again from it with the new selection.
	start []byte
	// media and hlsRenditions are what a track pick re-plans
	// against within the same session.
	media                  frontend.MediaInfo
	hlsRenditions          bool
	viewerID               int64
	deviceID               string
	lastUsed               time.Time
	receipts               map[string]map[string]any
	liveCaps               frontend.ClientCaps
	liveRecoveryPending    bool
	liveRecoveryHeight     *int
	liveQualityUnavailable bool
	decision, baseDecision frontend.Decision
	subtitle               int
	forcedEncode           bool
}

const playbackPlanIdle = 6 * time.Hour

func (i *instance) lockPlaybackPlan(id string) func() {
	mu := &i.planOperations[siloPlanStripe(id)]
	mu.Lock()
	return mu.Unlock
}

func siloPlanStripe(id string) uint32 {
	var hash uint32 = 2166136261
	for j := range len(id) {
		hash = (hash ^ uint32(id[j])) * 16777619
	}
	return hash % 64
}

func (i *instance) rememberPlan(id string, plan playbackPlan) {
	i.plansMu.Lock()
	defer i.plansMu.Unlock()
	if i.plans == nil {
		i.plans = map[string]playbackPlan{}
	}
	now := time.Now()
	if _, exists := i.plans[id]; !exists {
		// Bound cleanup per admission, independently of catalogue size or
		// how many sessions have been abandoned since the last request.
		remaining := 16
		for key, candidate := range i.plans {
			if now.Sub(candidate.lastUsed) > playbackPlanIdle {
				gate := &i.planOperations[siloPlanStripe(key)]
				if gate.TryLock() {
					delete(i.plans, key)
					gate.Unlock()
				}
			}
			remaining--
			if remaining == 0 {
				break
			}
		}
	}
	plan.lastUsed = now
	i.plans[id] = plan
}

func (i *instance) rememberedPlan(id string) (playbackPlan, bool) {
	i.plansMu.Lock()
	defer i.plansMu.Unlock()
	plan, ok := i.plans[id]
	return plan, ok
}

func (i *instance) touchPlaybackPlan(id string, access frontend.SessionAccess) {
	i.plansMu.Lock()
	defer i.plansMu.Unlock()
	plan, ok := i.plans[id]
	if ok && plan.viewerID == access.Viewer.ID && plan.deviceID == access.Device.ID {
		plan.lastUsed = time.Now()
		i.plans[id] = plan
	}
}

func (i *instance) forgetPlaybackPlan(id string, access frontend.SessionAccess) {
	i.plansMu.Lock()
	defer i.plansMu.Unlock()
	if plan, ok := i.plans[id]; ok && plan.viewerID == access.Viewer.ID && plan.deviceID == access.Device.ID {
		delete(i.plans, id)
	}
}

// siloQualityMenu lists Ether's default quality profiles (config.DefaultQuality)
// strictly below the source. The source itself is not a menu entry.
func siloQualityMenu(sourceHeight int) []any {
	type rung struct {
		label  string
		height int
	}
	out := []any{}
	for _, profile := range []rung{{"4K", 2160}, {"1080p", 1080}, {"720p", 720}} {
		if sourceHeight > profile.height {
			out = append(out, map[string]any{
				"label":            profile.label,
				"display_name":     profile.label,
				"height":           profile.height,
				"bitrate_kbps":     quality.ProfileVideoKbps(profile.height),
				"preserves_source": false,
			})
		}
	}
	return out
}

// siloTransformations lists operations this encode actually runs. A direct
// copy has none. Names are Ether's, not another server's rung labels.
func siloTransformations(plan frontend.PlayPlan) []any {
	out := []any{}
	add := func(name string, claims ...string) {
		if len(claims) == 0 {
			claims = []string{name}
		}
		out = append(out, map[string]any{"name": name, "executor": "ffmpeg", "recipe_version": "1", "validated_claims": claims})
	}
	var video *frontend.StreamInfo
	for i := range plan.Media.Streams {
		stream := &plan.Media.Streams[i]
		if stream.Type == "video" && video == nil {
			video = stream
		}
	}
	if !plan.Decision.VideoCopy {
		claims := []string{}
		if video != nil && video.Codec != "" {
			claims = append(claims, video.Codec+"_decode")
		}
		if plan.Decision.ToneMap {
			claims = append(claims, "tone_mapped_to_sdr")
		}
		add("video_transcode", claims...)
	}
	if plan.Decision.BurnSubtitles {
		add("subtitle_burn_in", "subtitles_burned_in")
	}
	if !plan.Decision.AudioCopy && (plan.Media.Estimated || ordinalOf(plan.Media, "audio", plan.Decision.AudioStream) >= 0) {
		claims := []string{"audio_decode"}
		if plan.Decision.AudioChannels > 0 {
			for _, stream := range plan.Media.Streams {
				if stream.Type == "audio" && stream.Index == plan.Decision.AudioStream && stream.Channels > plan.Decision.AudioChannels {
					claims = append(claims, "fewer_channels")
				}
			}
		}
		add("audio_transcode", claims...)
	}
	return out
}

// siloActiveQuality names the menu entry this encode delivers. Auto and an
// unchanged source copy name no entry. Ether has no "720p-medium" profile.
func siloActiveQuality(preference string, menu []any, videoCopy bool, encodeHeight int) string {
	if videoCopy || preference == "" || preference == "auto" {
		return ""
	}
	for _, entry := range menu {
		row, _ := entry.(map[string]any)
		label, _ := row["label"].(string)
		height, _ := row["height"].(int)
		if label == preference && height == encodeHeight {
			return label
		}
	}
	return ""
}

func (i *instance) stopFailedAdmission(ctx context.Context, access frontend.SessionAccess, sessionID string) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if err := i.host.Sessions.Stop(cleanup, access, sessionID); err != nil && i.host.Log != nil {
		i.host.Log.Error("failed playback admission cleanup", "session", sessionID, "err", err)
	}
}

func (i *instance) versionUnavailable(w http.ResponseWriter, err error, reason string) {
	if i.host.Log != nil {
		i.host.Log.Error("silo version unavailable", "reason", reason, "err", err)
	}
	versionUnavailableDetail(w, err)
}

// versionUnavailableDetail surfaces a typed picked-version reason (which
// displayed release could not be served) instead of swallowing every
// Plan/Open failure into the same generic sentence.
func versionUnavailableDetail(w http.ResponseWriter, err error) {
	detail := "The selected version cannot be served for this playback request."
	if code, _, message := frontend.PlaybackSourceProblem(err); code == "version_unavailable" && message != "" {
		detail = message
	}
	versionUnavailableWithDetail(w, detail)
}

func versionUnavailable(w http.ResponseWriter) {
	versionUnavailableWithDetail(w, "The selected version cannot be served for this playback request.")
}

func versionUnavailableWithDetail(w http.ResponseWriter, detail string) {
	requestID, err := controlCommandID()
	if err != nil {
		http.Error(w, "Playback unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("X-Request-ID", requestID)
	problemReply(w, http.StatusServiceUnavailable, map[string]any{"type": "urn:ether:problem:version-unavailable", "title": "Selected version unavailable", "status": http.StatusServiceUnavailable, "detail": detail, "instance": "urn:silo:request:" + requestID})
}

type progressRequest struct {
	InstallationID string   `json:"installation_id"`
	Position       *float64 `json:"position"`
	Sequence       uint64   `json:"sequence"`
	Paused         *bool    `json:"is_paused"`
	StopID         string   `json:"stop_id"`
}

func (i *instance) progress(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.deviceViewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Sessions == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	var b progressRequest
	if decode(r, &b) != nil || b.InstallationID == "" {
		http.Error(w, "Bad Request", 400)
		return
	}
	if b.InstallationID != i.installationID() {
		installationChanged(w)
		return
	}
	stop := r.Method == "DELETE"
	if stop && b.StopID == "" {
		http.Error(w, "Bad Request", 400)
		return
	}
	hasSample := b.Sequence != 0 || b.Position != nil || b.Paused != nil
	var sample frontend.ProgressSample
	if hasSample || !stop {
		if b.Sequence == 0 || b.Position == nil || b.Paused == nil || !frontend.ValidProgressPosition(*b.Position) {
			http.Error(w, "Bad Request", 400)
			return
		}
		sample = frontend.ProgressSample{InstallationID: b.InstallationID, Sequence: b.Sequence, PositionSeconds: *b.Position, Paused: *b.Paused, Stop: stop}
	}
	access := frontend.SessionAccess{Viewer: v, Device: device(r), Protocol: "silo"}
	sessionID := r.PathValue("session")
	var outcome frontend.ReportOutcome
	if commands, info, release, found := i.lockCatchUpCommands(access, sessionID); found {
		defer release()
		outcome, err = i.reportCatchUp(r.Context(), access, sessionID, commands, info, sample, stop, b.StopID)
	} else if !hasSample {
		unlockPlan := i.lockPlaybackPlan(sessionID)
		defer unlockPlan()
		if err = i.host.Sessions.Stop(r.Context(), access, sessionID); err != nil {
			http.Error(w, "Unavailable", 503)
			return
		}
		i.forgetPlaybackPlan(sessionID, access)
		outcome = frontend.ReportApplied
	} else if reporter, ok := i.host.Sessions.(frontend.SampleReporter); ok {
		if stop {
			unlockPlan := i.lockPlaybackPlan(sessionID)
			defer unlockPlan()
		}
		outcome, err = reporter.ReportSample(r.Context(), access, sessionID, sample)
		if err == nil && stop && (outcome == frontend.ReportApplied || outcome == frontend.ReportReplayed) {
			i.forgetPlaybackPlan(sessionID, access)
		} else if err == nil && !stop {
			i.touchPlaybackPlan(sessionID, access)
		}
	} else {
		err = frontend.ErrNotAvailable
	}
	if errors.Is(err, frontend.ErrInvalidCatchUpRange) {
		http.Error(w, "Bad Request", 400)
		return
	}
	if err != nil {
		i.playbackError(w, v, err, r.Header.Get("Accept-Language"))
		return
	}
	if outcome == frontend.ReportConflict {
		reply(w, 409, map[string]any{"outcome": outcome})
		return
	}
	response := map[string]any{"outcome": outcome}
	if hasSample && (outcome == frontend.ReportApplied || outcome == frontend.ReportReplayed) {
		response["accepted"] = map[string]any{"position": *b.Position, "sequence": b.Sequence, "is_paused": *b.Paused}
	}
	if stop && (outcome == frontend.ReportApplied || outcome == frontend.ReportReplayed) {
		i.forgetPlaybackPlan(sessionID, access)
		response["outcome"] = "stopped"
	} else if !stop {
		i.touchPlaybackPlan(sessionID, access)
	}
	if b.StopID != "" {
		response["stop_id"] = b.StopID
	}
	reply(w, 200, response)
}

func playbackError(w http.ResponseWriter, err error) {
	playbackErrorFor(w, nil, nil, err)
}

func (i *instance) playbackError(w http.ResponseWriter, v *frontend.Viewer, err error, languages ...string) {
	var policy any
	if i != nil {
		policy = i.host.ViewerPolicy
	}
	playbackErrorFor(w, policy, v, err, languages...)
}

func writePlaybackSourceProblem(w http.ResponseWriter, err error, languages ...string) bool {
	code, status, msg := frontend.PlaybackSourceProblem(err, languages...)
	if msg == "" {
		return false
	}
	w.Header().Set("X-Ether-Media-Error", code)
	w.Header().Set("Cache-Control", "no-store")
	body := map[string]any{"type": "about:blank", "title": msg, "status": status}
	if code == "title_unreleased" {
		body["detail"] = msg
	}
	problemReply(w, status, body)
	return true
}

// detailedPlaybackError reports whether playbackErrorFor has a specific
// mapping for err (typed pending/source failures included); anything else
// keeps the generic version-unavailable problem.
func detailedPlaybackError(err error, languages ...string) bool {
	if _, _, seconds := frontend.PlaybackPending(err, languages...); seconds > 0 {
		return true
	}
	if errors.Is(err, frontend.ErrSessionBusy) || errors.Is(err, frontend.ErrTranscodeCapacity) ||
		errors.Is(err, frontend.ErrTrackNotFound) || errors.Is(err, frontend.ErrTrackSourceUnavailable) ||
		errors.Is(err, frontend.ErrVideoTranscodingDisabled) || errors.Is(err, frontend.ErrArchiveUnstreamable) ||
		errors.Is(err, frontend.ErrReleaseRejected) || errors.Is(err, frontend.ErrArticleMissing) ||
		errors.Is(err, frontend.ErrArticleCorrupt) {
		return true
	}
	var lang *frontend.RequiredAudioLanguageError
	var direct *frontend.DirectDeliveryUnavailableError
	return errors.As(err, &lang) || errors.As(err, &direct)
}

func playbackErrorFor(w http.ResponseWriter, policy any, viewer *frontend.Viewer, err error, languages ...string) {
	if writePlaybackSourceProblem(w, err, languages...) {
		return
	}
	if errors.Is(err, frontend.ErrVideoTranscodingDisabled) {
		http.Error(w, frontend.VideoTranscodingOffMessage(policy, viewer), http.StatusUnprocessableEntity)
		return
	}
	// A time limit (bedtime, allowed hours, daily watch time, episodes in
	// a row) is a refusal the viewer must read, not a server fault.
	var bedtime *frontend.ErrBedtime
	if errors.As(err, &bedtime) {
		w.Header().Set("Cache-Control", "no-store")
		problemReply(w, http.StatusForbidden, map[string]any{"type": "about:blank", "title": bedtime.Error(), "status": http.StatusForbidden, "detail": bedtime.Error(), "code": bedtime.Code(), "next_allowed_at": bedtime.NextAllowedAt.UTC().Format(time.RFC3339)})
		return
	}
	var reqLang *frontend.RequiredAudioLanguageError
	if errors.As(err, &reqLang) {
		http.Error(w, reqLang.Error(), http.StatusUnprocessableEntity)
		return
	}
	var directOnly *frontend.DirectDeliveryUnavailableError
	if errors.As(err, &directOnly) {
		directDeliveryProblem(w, http.StatusConflict, directOnly.Reason)
		return
	}
	if errors.Is(err, frontend.ErrArchiveUnstreamable) {
		http.Error(w, "This archive format or compression method cannot be streamed.", http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, frontend.ErrReleaseRejected) || errors.Is(err, frontend.ErrArticleMissing) || errors.Is(err, frontend.ErrArticleCorrupt) {
		http.Error(w, "The source is incomplete or cannot be played.", http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, frontend.ErrTrackNotFound) {
		http.Error(w, "Selected track unavailable", http.StatusUnprocessableEntity)
		return
	}
	if errors.Is(err, frontend.ErrTrackSourceUnavailable) {
		http.Error(w, "Track source unavailable", http.StatusServiceUnavailable)
		return
	}
	if code, msg, seconds := frontend.PlaybackPending(err, languages...); seconds > 0 {
		frontend.SetPlaybackRetry(w, code, seconds)
		requestID, idErr := controlCommandID()
		if idErr != nil {
			http.Error(w, msg, http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("X-Request-ID", requestID)
		problemReply(w, http.StatusServiceUnavailable, map[string]any{"type": "about:blank", "title": msg, "status": http.StatusServiceUnavailable, "detail": msg, "instance": "urn:silo:request:" + requestID})
		return
	}
	if errors.Is(err, frontend.ErrSessionBusy) {
		var busy *frontend.SessionBusyError
		if errors.As(err, &busy) && busy.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(busy.RetryAfter.Seconds()))))
		}
		requestID, idErr := controlCommandID()
		if idErr != nil {
			http.Error(w, "Playback unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("X-Request-ID", requestID)
		problemReply(w, http.StatusServiceUnavailable, map[string]any{"type": "about:blank", "title": "Playback temporarily unavailable", "status": 503, "detail": "Playback admission is busy; retry later.", "instance": "urn:silo:request:" + requestID})
		return
	}
	if errors.Is(err, frontend.ErrTranscodeCapacity) {
		var cap *frontend.TranscodeCapacityError
		if errors.As(err, &cap) && cap.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(cap.RetryAfter.Seconds()))))
		}
		requestID, idErr := controlCommandID()
		if idErr != nil {
			http.Error(w, "Playback unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("X-Request-ID", requestID)
		detail := frontend.VideoEncoderCapacityMessage(err, languages...)
		if detail == "" {
			detail = "The server is busy; retry later."
		}
		problemReply(w, http.StatusServiceUnavailable, map[string]any{"type": "https://siloserver.org/docs/api/v2/problems/transcode_capacity", "title": "Transcode capacity unavailable", "status": 503, "detail": detail, "instance": "urn:silo:request:" + requestID})
		return
	}
	http.Error(w, "Playback unavailable", 503)
}

func (i *instance) playbackCapabilities(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	state := "available"
	_, hasDeviceIdentity := i.host.Identity.(frontend.DeviceIdentity)
	_, hasScopedMedia := i.host.Sessions.(frontend.ScopedMedia)
	allowed := i.host.Sessions != nil && i.host.Capabilities != nil && hasDeviceIdentity && hasScopedMedia
	if !allowed {
		state = "not_configured"
	}
	features := slices.Clone(siloServerFeatures)
	if allowed && i.directDeliveryConfigured() {
		features = append(features, etherDirectDeliveryOnlyFeature)
	}
	if allowed && i.directPlayGrantsConfigured(v) {
		features = append(features, etherDirectPlayGrantsFeature)
	}
	if i.host.WatchParty != nil {
		features = append(features, "watch_party_coordinator_v1", "fixed_media_file_v1")
	}
	body := map[string]any{"revision": "ether-playback-v3", "state": state, "allowed": allowed, "installation_id": i.installationID(), "protocol_versions": []int{3}, "features": features, "deliveries": []string{"original_http", "server_transcode_hls", "server_remux_hls"}}
	if allowed && i.directPlayGrantsConfigured(v) {
		body["direct_play_grants"] = map[string]any{"revision": frontend.DirectPlayGrantRevision}
	}
	_, connectionKey := i.probePath(r)
	if allowed && i.host.Preferences != nil && connectionKey != "" {
		if origin, ok := i.host.Origin(r); ok {
			body["features"] = append(features, "connection_speed_v1")
			mount := ""
			if r.Context().Value(sharedPrefix{}) != nil {
				mount = "/silo"
			}
			body["bandwidth_probe_url"] = origin.BaseURL(mount) + playbackProbePath + "?media_path=true"
			body["bandwidth_probe_automatic"] = true
			body["bandwidth_probe_max_age_seconds"] = int(probeMaxAge / time.Second)
		}
	}
	reply(w, http.StatusOK, body)
}

func (i *instance) playbackControlCapabilities(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	_, hasDeviceIdentity := i.host.Identity.(frontend.DeviceIdentity)
	available := i.host.Sessions != nil && i.host.Events != nil && i.host.Tickets != nil && hasDeviceIdentity
	state, protocol := "not_configured", ""
	if available {
		state, protocol = "available", controlProtocol
	}
	reply(w, http.StatusOK, map[string]any{"available": available, "protocol": protocol, "revision": "ether-playback-control-v1", "state": state, "allowed": available})
}

type sharedPrefix struct{}

type replanRequest struct {
	InstallationID string   `json:"installation_id"`
	Protocol       int      `json:"protocol_version"`
	Operation      string   `json:"operation"`
	Attempt        string   `json:"playback_attempt_id"`
	ReplanID       string   `json:"replan_request_id"`
	FailedPlan     string   `json:"failed_plan_id"`
	PlanAttempt    string   `json:"plan_attempt_id"`
	PlanKey        string   `json:"plan_attempt_key"`
	AttemptCount   int      `json:"attempt_count"`
	Quality        string   `json:"quality_preference"`
	Position       float64  `json:"position_seconds"`
	Attempted      []string `json:"attempted_plan_keys"`
	Selected       struct {
		Audio    *replanTrack `json:"audio"`
		Subtitle *replanTrack `json:"subtitle"`
	} `json:"selected_tracks"`
}

type replanTrack struct {
	ID    string `json:"id"`
	Index *int   `json:"index"`
}

// intentReplan reports a user's choice (a track or quality pick), not a route
// failure. It carries no attempt history: the playing route stays valid.
func intentReplan(operation string) bool {
	return operation == "track_change" || operation == "quality_change"
}

// nonFailureReplan reports an operation that is not a playback route failure
// and therefore may legitimately carry an empty attempted_plan_keys list.
func nonFailureReplan(operation string) bool {
	return intentReplan(operation) || operation == "seek_reanchor" || operation == "output_change"
}

func (i *instance) playbackReplan(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.deviceViewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if i.host.Sessions == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err != nil {
		problem(w, http.StatusBadRequest, "urn:ether:problem:validation-failed", "Validation failed", "The replan request is not readable.")
		return
	}
	var b replanRequest
	if err := json.Unmarshal(raw, &b); err != nil {
		problem(w, http.StatusBadRequest, "urn:ether:problem:validation-failed", "Validation failed", "The replan request is missing a required field.")
		return
	}
	if b.Quality == "" {
		b.Quality = "auto"
	}
	if b.Protocol != 3 || b.InstallationID == "" || b.Attempt == "" || b.ReplanID == "" || b.FailedPlan == "" || b.PlanAttempt == "" || b.PlanKey == "" || b.AttemptCount < 1 || (len(b.Attempted) == 0 && !nonFailureReplan(b.Operation)) || !siloValidPosition(b.Position) {
		problem(w, http.StatusBadRequest, "urn:ether:problem:validation-failed", "Validation failed", "The replan request is missing a required field.")
		return
	}
	if b.InstallationID != i.installationID() {
		installationChanged(w)
		return
	}
	id := r.PathValue("session")
	if commands, info, release, found := i.lockCatchUpCommands(frontend.SessionAccess{Viewer: v, Device: device(r), Protocol: "silo"}, id); found {
		defer release()
		i.replanCatchUp(w, r, v, commands, info, b, raw)
		return
	}
	unlockPlan := i.lockPlaybackPlan(id)
	defer unlockPlan()
	access := frontend.SessionAccess{Viewer: v, Device: device(r), Protocol: "silo"}
	session, owned := i.ownedSession(r.Context(), access, id)
	snap, cached := i.rememberedPlan(id)
	if !owned || !cached || snap.viewerID != v.ID || snap.deviceID != access.Device.ID {
		problem(w, http.StatusNotFound, "urn:ether:problem:playback-session-not-found", "Playback session not found", "No playback session matches this device.")
		return
	}
	access.Owner = snap.strict
	if snap.format == frontend.StreamDirect && !snap.live && i.replanRecoveredOriginal(w, r, access, id, b, snap) {
		return
	}
	if document := snap.receipts[b.ReplanID]; !nonFailureReplan(b.Operation) && document != nil {
		reply(w, http.StatusOK, document)
		return
	}
	if snap.live {
		i.replanLivePlayback(w, r, access, session, b, snap)
		return
	}
	if intentReplan(b.Operation) {
		i.replanSelection(w, r, b, snap, v, id)
		return
	}

	current := snap.body["playback_plan"].(map[string]any)
	planID := current["plan_id"].(string)
	key := current["plan_attempt_key"].(string)
	nextFormat, nextKey, nextID := snap.format, key, planID
	decision := snap.decision
	subtitle := snap.subtitle
	if ordinalOf(snap.media, "subtitle", subtitle) < 0 {
		subtitle = -1
	}
	req := frontend.StreamRequest{Format: snap.format, Position: time.Duration(b.Position * float64(time.Second))}
	// Legacy clients omit operation and may send placeholder IDs when
	// re-anchoring. A failure report can only advance the route it names.
	failedCurrent := b.PlanKey == key && (b.FailedPlan == planID || b.FailedPlan == key)
	if b.Operation == "failure_recovery" && !failedCurrent {
		siloAdaptationUnavailable(w, id)
		return
	}
	recovering := !nonFailureReplan(b.Operation) && failedCurrent
	if recovering {
		remux := snap.baseID + ":remux_hls"
		encode := snap.baseID + ":transcode_hls"
		nextFormat = frontend.StreamHLS
		switch {
		case snap.delivery == "original_http" && !slices.Contains(b.Attempted, remux):
			nextID = remux
			decision.VideoCopy = true
			decision.Reason = "replan_remux_hls"
		case (snap.delivery == "original_http" || snap.delivery == "server_remux_hls") && !slices.Contains(b.Attempted, encode):
			nextID = encode
			decision.VideoCopy = false
			decision.VideoCodec = "h264"
			decision.Reason = "replan_transcode_hls"
			req.ReencodeVideo = true
		default:
			siloAdaptationUnavailable(w, id)
			return
		}
		for _, stream := range snap.media.Streams {
			if stream.Type == "subtitle" && stream.Index == subtitle && frontend.IsImageSubtitle(stream.Codec) {
				req.BurnImageSubtitles = true
				decision.BurnSubtitles = true
				decision.VideoCopy = false
			}
		}
		req.Format = nextFormat
		if snap.format == frontend.StreamDirect {
			if ordinalOf(snap.media, "audio", decision.AudioStream) >= 0 {
				req.AudioStream = &decision.AudioStream
			}
			req.SubtitleStream = &subtitle
		}
	}
	var start startRequest
	if json.Unmarshal(snap.start, &start) != nil {
		siloAdaptationUnavailable(w, id)
		return
	}
	start.Quality, _ = current["active_quality"].(string)
	if _, err := i.host.Sessions.StartStream(r.Context(), access, id, req); err != nil {
		if recovering && errors.Is(err, frontend.ErrNotAvailable) && !errors.Is(err, frontend.ErrPreparing) {
			siloAdaptationUnavailable(w, id)
			return
		}
		i.playbackError(w, access.Viewer, err, r.Header.Get("Accept-Language"))
		return
	}
	decision = i.streamDecision(r, access, id, decision)
	if recovering {
		if decision.VideoCopy {
			nextID = snap.baseID + ":remux_hls"
		} else {
			nextID = snap.baseID + ":transcode_hls"
		}
		nextKey = nextID
	}
	output, authored := i.projectPlayback(r, access, id, start, frontend.PlayPlan{ID: nextID, Media: snap.media, Decision: decision, SelectedSubtitle: &subtitle}, nextFormat, false, snap.hlsRenditions, snap.replacement, b.Position)
	setEffectiveMediaFileID(output, snap.effectiveFileID, start.FileID)
	output["plan_attempt_key"] = nextKey
	if origin, ok := current["source"].(map[string]any)["source_origin"]; ok {
		output["source"].(map[string]any)["source_origin"] = origin
	}
	document := siloPlanDocument(id, output)
	snap.body, snap.format, snap.delivery, snap.decision, snap.requireAuthored, snap.subtitle = document, nextFormat, siloDelivery(nextFormat, decision), decision, authored, subtitle
	snap.forcedEncode = snap.forcedEncode || req.ReencodeVideo
	if recovering {
		snap.receipts = maps.Clone(snap.receipts)
		if snap.receipts == nil {
			snap.receipts = make(map[string]map[string]any, 2)
		}
		snap.receipts[b.ReplanID] = document
	}
	i.rememberPlan(id, snap)
	reply(w, http.StatusOK, document)
}

func (i *instance) replanLivePlayback(w http.ResponseWriter, r *http.Request, access frontend.SessionAccess, session frontend.Session, b replanRequest, snap playbackPlan) {
	id := session.ID
	if !nonFailureReplan(b.Operation) {
		i.recoverLivePlayback(w, r, access, id, b, snap)
		return
	}
	if b.Operation == "track_change" {
		siloAdaptationUnavailable(w, id)
		return
	}
	if b.Operation != "quality_change" {
		reply(w, http.StatusOK, snap.body)
		return
	}
	current := snap.body["playback_plan"].(map[string]any)
	label := b.Quality
	if label == "auto" {
		label = ""
	}
	height, supported := siloQualityHeight(current, label)
	if !supported || snap.liveQualityUnavailable || (snap.media.Estimated && label != "") {
		siloAdaptationUnavailable(w, id)
		return
	}
	active, _ := current["active_quality"].(string)
	if label == active {
		reply(w, http.StatusOK, snap.body)
		return
	}
	var start startRequest
	if json.Unmarshal(snap.start, &start) != nil {
		siloAdaptationUnavailable(w, id)
		return
	}
	if snap.liveRecoveryPending {
		snap.liveRecoveryHeight = &height
	} else {
		path, err := i.host.Sessions.StartStream(r.Context(), access, id, frontend.StreamRequest{Format: frontend.StreamHLS, MaxHeight: &height})
		if errors.Is(err, frontend.ErrNotAvailable) || (err == nil && path == session.MediaPath) {
			siloAdaptationUnavailable(w, id)
			return
		}
		if err != nil {
			i.playbackError(w, access.Viewer, err, r.Header.Get("Accept-Language"))
			return
		}
	}
	start.Quality = label
	decision := snap.decision
	decision.MaxHeight = height
	if !snap.liveRecoveryPending {
		route := i.streamDecision(r, access, id, decision)
		decision.Kind, decision.VideoCopy, decision.Reason = route.Kind, route.VideoCopy, route.Reason
	}
	planID := current["plan_id"].(string)
	output, authored := i.projectPlayback(r, access, id, start, frontend.PlayPlan{ID: planID, Media: snap.media, Decision: decision, SelectedSubtitle: &snap.subtitle}, frontend.StreamHLS, true, snap.hlsRenditions, "", 0)
	setEffectiveMediaFileID(output, snap.effectiveFileID, start.FileID)
	// Source facts and choices describe the original tune. The recipe
	// describes the replacement output, when the tuner measured it.
	output["effective_recipe"] = map[string]any{"video_codec": decision.VideoCodec, "audio_codec": decision.AudioCodec}
	if updated, ok := i.ownedSession(context.WithoutCancel(r.Context()), access, id); !snap.liveRecoveryPending && ok && updated.Media != nil && !updated.Media.Estimated {
		measured := frontend.PlayPlan{ID: planID, Decision: decision}
		hydrateLivePlan(&measured, updated.Media)
		tuned, _ := i.projectPlayback(r, access, id, start, measured, frontend.StreamHLS, true, snap.hlsRenditions, "", 0)
		output["effective_recipe"] = tuned["effective_recipe"]
		output["claims"] = tuned["claims"]
	}
	output["livePolicy"] = current["livePolicy"]
	output["plan_attempt_key"] = fmt.Sprintf("%s:live:q%d", planID, height)
	if snap.forcedEncode {
		output["stream"].(map[string]any)["url"] = siloLiveRecoveryURL(id)
	}
	document := siloPlanDocument(id, output)
	snap.body, snap.decision, snap.requireAuthored = document, decision, authored
	snap.delivery = siloDelivery(frontend.StreamHLS, decision)
	i.rememberPlan(id, snap)
	reply(w, http.StatusOK, document)
}

func siloLiveRecoveryURL(id string) string {
	return strings.TrimSuffix(siloMediaURL(id, frontend.StreamHLS), "master.m3u8") + frontend.SiloLiveRecoveryPlaylist
}

func (i *instance) recoverLivePlayback(w http.ResponseWriter, r *http.Request, access frontend.SessionAccess, id string, b replanRequest, snap playbackPlan) {
	current := snap.body["playback_plan"].(map[string]any)
	key, planID := current["plan_attempt_key"].(string), current["plan_id"].(string)
	nextID := snap.baseID + ":live:transcode"
	video, audio := snap.liveCaps.LiveRecoveryCodecs()
	route := i.streamDecision(r, access, id, snap.decision)
	if b.PlanKey != key || (b.FailedPlan != planID && b.FailedPlan != key) ||
		snap.forcedEncode || snap.liveQualityUnavailable || snap.delivery != "server_remux_hls" || !route.VideoCopy ||
		slices.Contains(b.Attempted, nextID) || video == "" || audio == "" {
		siloAdaptationUnavailable(w, id)
		return
	}
	var start startRequest
	if json.Unmarshal(snap.start, &start) != nil {
		siloAdaptationUnavailable(w, id)
		return
	}
	start.Quality, _ = current["active_quality"].(string)
	decision := snap.decision
	decision.Kind, decision.VideoCopy, decision.AudioCopy = "transcode", false, false
	decision.VideoCodec, decision.AudioCodec = video, audio
	decision.Reason = "live_transcode_hls"
	output, authored := i.projectPlayback(r, access, id, start, frontend.PlayPlan{ID: nextID, Media: snap.media, Decision: decision, SelectedSubtitle: &snap.subtitle}, frontend.StreamHLS, true, snap.hlsRenditions, "", 0)
	setEffectiveMediaFileID(output, snap.effectiveFileID, start.FileID)
	output["livePolicy"] = current["livePolicy"]
	output["stream"].(map[string]any)["url"] = siloLiveRecoveryURL(id)
	document := siloPlanDocument(id, output)
	snap.body, snap.decision, snap.requireAuthored = document, decision, authored
	snap.delivery = siloDelivery(frontend.StreamHLS, decision)
	snap.forcedEncode, snap.liveRecoveryPending = true, true
	snap.receipts = maps.Clone(snap.receipts)
	if snap.receipts == nil {
		snap.receipts = make(map[string]map[string]any, 1)
	}
	snap.receipts[b.ReplanID] = document
	i.rememberPlan(id, snap)
	reply(w, http.StatusOK, document)
}

func (i *instance) openLiveRecovery(w http.ResponseWriter, r *http.Request, access frontend.SessionAccess, id string) bool {
	unlock := i.lockPlaybackPlan(id)
	defer unlock()
	snap, ok := i.rememberedPlan(id)
	if !ok || !snap.live || !snap.forcedEncode || snap.viewerID != access.Viewer.ID || snap.deviceID != access.Device.ID {
		http.NotFound(w, r)
		return false
	}
	if !snap.liveRecoveryPending {
		return true
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.WriteHeader(http.StatusOK)
		return false
	}
	_, err := i.host.Sessions.StartStream(r.Context(), access, id, frontend.StreamRequest{Format: frontend.StreamHLS, MaxHeight: snap.liveRecoveryHeight, ReencodeVideo: true})
	if err != nil {
		i.playbackError(w, access.Viewer, err, r.Header.Get("Accept-Language"))
		return false
	}
	snap.liveRecoveryPending = false
	snap.liveRecoveryHeight = nil
	i.rememberPlan(id, snap)
	return true
}

func siloAdaptationUnavailable(w http.ResponseWriter, sessionID string) {
	reply(w, http.StatusOK, map[string]any{
		"protocol_version": 3,
		"server_features":  siloServerFeatures,
		"outcome":          "adaptation_unavailable",
		"session_id":       sessionID,
		"terminal": map[string]any{
			"reason":    "no_compatible_route",
			"message":   "No compatible playback route remains for this stream.",
			"retryable": true,
		},
	})
}

func (i *instance) ownedSession(ctx context.Context, access frontend.SessionAccess, id string) (frontend.Session, bool) {
	if i.host.Sessions == nil || id == "" || access.Viewer == nil || access.Device.ID == "" {
		return frontend.Session{}, false
	}
	list, err := i.host.Sessions.Sessions(ctx, access)
	if err != nil {
		return frontend.Session{}, false
	}
	for _, session := range list {
		if session.ID == id && session.ViewerID == access.Viewer.ID && session.Protocol == "silo" && session.Device.ID == access.Device.ID {
			return session, true
		}
	}
	return frontend.Session{}, false
}

type routeEventRequest struct {
	InstallationID string            `json:"installation_id"`
	EventID        string            `json:"event_id"`
	Protocol       int               `json:"protocol_version"`
	Attempt        string            `json:"playback_attempt_id"`
	Event          string            `json:"event"`
	Diagnostics    map[string]string `json:"diagnostics"`
}

func (i *instance) routeEvent(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.deviceViewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	var b routeEventRequest
	if decode(r, &b) != nil || b.InstallationID == "" || b.EventID == "" || b.Protocol != 3 || b.Attempt == "" || b.Event == "" || b.Diagnostics == nil {
		problem(w, http.StatusBadRequest, "urn:ether:problem:validation-failed", "Validation failed", "The route event is missing a required field.")
		return
	}
	if b.InstallationID != i.installationID() {
		installationChanged(w)
		return
	}
	reply(w, http.StatusAccepted, map[string]any{"event_id": b.EventID, "outcome": "accepted"})
}

func problem(w http.ResponseWriter, status int, typ, title, detail string) {
	requestID, err := controlCommandID()
	if err != nil {
		http.Error(w, title, status)
		return
	}
	w.Header().Set("X-Request-ID", requestID)
	problemReply(w, status, map[string]any{"type": typ, "title": title, "status": status, "detail": detail, "instance": "urn:silo:request:" + requestID})
}

type sessionMedia interface {
	ServeSessionMedia(w http.ResponseWriter, r *http.Request, a frontend.SessionAccess, sessionID, resource string)
}

func (i *instance) serveSessionMedia(w http.ResponseWriter, r *http.Request, sessionID, resource string) {
	mediasafety.SetHeaders(w)
	w.Header().Set("Referrer-Policy", "no-referrer")
	if i.host.Sessions == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	access, err := i.mediaAccess(r)
	if err != nil || access.Viewer == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if _, ok := i.catchUpSession(access, sessionID); ok {
		i.catchUpMedia(w, r, access.Viewer, sessionID, resource)
		return
	}
	media, ok := i.host.Sessions.(sessionMedia)
	if !ok {
		http.Error(w, "Unavailable", 503)
		return
	}
	if resource == frontend.SiloLiveRecoveryPlaylist && !i.openLiveRecovery(w, r, access, sessionID) {
		return
	}
	if i.tryServeSessionSubtitleResource(w, r, media, access, sessionID, resource) {
		return
	}
	i.touchPlaybackPlan(sessionID, access)
	media.ServeSessionMedia(w, r, access, sessionID, resource)
}

func (i *instance) playbackRoutes() error {
	if err := i.router.Handle("POST", "/api/v2/playback/route-events", http.HandlerFunc(i.routeEvent)); err != nil {
		return err
	}
	if err := i.router.Handle("POST", "/api/v2/playback/{session}/replan", http.HandlerFunc(i.playbackReplan)); err != nil {
		return err
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		if err := i.router.Handle(method, "/api/v2/playback/transcode/{session}/{path...}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			session := r.PathValue("session")
			serveSiloHLS(w, r, r.PathValue("path"), func(w http.ResponseWriter, r *http.Request, resource string) {
				i.serveSessionMedia(w, r, session, resource)
			})
		})); err != nil {
			return err
		}
	}
	if err := i.router.Handle("GET", "/api/v2/playback/sessions/control/capabilities", http.HandlerFunc(i.playbackControlCapabilities)); err != nil {
		return err
	}
	if err := i.router.Handle("POST", "/api/v2/playback/sessions/{session}/control/ws-ticket", http.HandlerFunc(i.controlTicket)); err != nil {
		return err
	}
	if err := i.router.Handle("GET", "/api/v2/playback/sessions/{session}/control/ws", http.HandlerFunc(i.controlSocket)); err != nil {
		return err
	}
	if err := i.router.Handle("GET", "/api/v2/playback/capabilities", http.HandlerFunc(i.playbackCapabilities)); err != nil {
		return err
	}
	for _, e := range []struct{ method, path string }{{"POST", "/api/v2/playback/{session}/progress"}, {"DELETE", "/api/v2/playback/{session}"}} {
		if err := i.router.Handle(e.method, e.path, http.HandlerFunc(i.progress)); err != nil {
			return err
		}
	}
	if err := i.router.Handle("POST", "/api/v2/playback/start", http.HandlerFunc(i.playbackStart)); err != nil {
		return err
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		if err := i.router.Handle(method, "/api/v2/stream/{path...}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sessionID, resource, ok := strings.Cut(r.PathValue("path"), "/")
			if !ok {
				sessionID, resource = r.PathValue("path"), "file"
			}
			i.serveSessionMedia(w, r, sessionID, resource)
		})); err != nil {
			return err
		}
	}
	return nil
}

// nativeEmbedded reports whether the client declared that it renders codec
// from container itself during original-file playback.
func (b startRequest) nativeEmbedded(container, codec string) bool {
	d, ok := b.Context.Deliveries["original_http"]
	if !ok {
		return false
	}
	container = siloContainerName(container)
	codec = siloSubtitleCodecName(codec)
	for _, n := range d.Subtitles.NativeEmbedded {
		if (n.Identity != "" && n.Identity != "ffmpeg_stream_index") || siloContainerName(n.Container) != container {
			continue
		}
		for _, c := range n.Codecs {
			if siloSubtitleCodecName(c) == codec {
				return true
			}
		}
	}
	return false
}

func siloContainerName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "matroska" || strings.HasPrefix(name, "matroska,") {
		return "mkv"
	}
	return name
}

// siloSubtitleCodecName is the FFmpeg codec name the client compares with.
func siloSubtitleCodecName(codec string) string {
	switch codec = strings.ToLower(strings.TrimSpace(codec)); codec {
	case "srt":
		return "subrip"
	case "vtt":
		return "webvtt"
	case "tx3g":
		return "mov_text"
	case "pgs", "pgssub":
		return "hdmv_pgs_subtitle"
	case "dvdsub", "vobsub":
		return "dvd_subtitle"
	case "dvbsub":
		return "dvb_subtitle"
	}
	return codec
}

// siloServerFeatures are the playback features every plan document declares.
// Each name corresponds to a contract Ether implements: native embedded tracks,
// seek re-anchoring on offset HLS streams, direct-stream resume, route event
// diagnostics, active quality reporting, and HLS text subtitle renditions.
var siloServerFeatures = []string{
	"playback_plan_v3",
	"neutral_playback_v3_contract_v1",
	"embedded_subtitles_v1",
	"playback_route_diagnostics",
	"seek_reanchor_v1",
	"direct_stream_resume_v1",
	"header_authenticated_media_v1",
	"sequenced_progress_v1",
	"plan_source_duration_v1",
	"plan_active_quality_v1",
	"hls_subtitle_renditions_v1",
	"hls_remux_subtitle_renditions_v1",
}

// replanSelection answers a track or quality pick within the playing
// session: the plan names the new audio and subtitle selection, and a server
// stream restarts at the viewer's position only when its audio or a burned
// subtitle changes. Silo Android sends every audio and subtitle pick this
// way, subtitles off included, and refuses to replace a session whose
// progress is still pending, so the session is kept.
func (i *instance) replanSelection(w http.ResponseWriter, r *http.Request, b replanRequest, snap playbackPlan, viewer *frontend.Viewer, id string) {
	var start startRequest
	if json.Unmarshal(snap.start, &start) != nil || len(snap.media.Streams) == 0 {
		siloAdaptationUnavailable(w, id)
		return
	}
	current := snap.body["playback_plan"].(map[string]any)
	qualityName, _ := current["active_quality"].(string)
	height, _ := siloQualityHeight(current, qualityName)
	qualityChanged := false
	if b.Operation == "quality_change" {
		want := b.Quality
		if want == "auto" {
			want = ""
		}
		var ok bool
		height, ok = siloQualityHeight(current, want)
		if !ok {
			siloAdaptationUnavailable(w, id)
			return
		}
		qualityChanged = want != qualityName
		qualityName = want
	}

	format := snap.format
	if height > 0 {
		format = frontend.StreamHLS
	}
	audio, subtitle := snap.decision.AudioStream, snap.subtitle
	if b.Operation == "track_change" {
		subtitle = -1
	}
	if ordinalOf(snap.media, "audio", audio) < 0 {
		audio = -1
	}
	if ordinalOf(snap.media, "subtitle", subtitle) < 0 {
		subtitle = -1
	}
	for _, pick := range []struct {
		kind  string
		track *replanTrack
		index *int
	}{{"audio", b.Selected.Audio, &audio}, {"subtitle", b.Selected.Subtitle, &subtitle}} {
		if pick.track == nil || pick.track.Index == nil {
			continue
		}
		if pick.kind == "subtitle" && *pick.track.Index < 0 {
			subtitle = -1
			continue
		}
		index := -1
		ordinal := 0
		for _, stream := range snap.media.Streams {
			if stream.Type == pick.kind {
				if ordinal == *pick.track.Index {
					index = stream.Index
					break
				}
				ordinal++
			}
		}
		if index < 0 {
			problem(w, http.StatusUnprocessableEntity, "urn:ether:problem:track-not-found", "Track not found", "The selected "+pick.kind+" track is not in this media.")
			return
		}
		*pick.index = index
	}
	burn := false
	for _, stream := range snap.media.Streams {
		if stream.Type == "subtitle" && stream.Index == subtitle {
			burn = format == frontend.StreamHLS && frontend.IsImageSubtitle(stream.Codec)
		}
	}
	access := frontend.SessionAccess{Viewer: viewer, Device: device(r), Protocol: "silo", Owner: snap.strict}
	restart := format == frontend.StreamHLS && (audio != snap.decision.AudioStream || burn != snap.decision.BurnSubtitles || (burn && subtitle != snap.subtitle) || qualityChanged || format != snap.format)
	decision := snap.decision
	decision.AudioStream, decision.SubtitleStream, decision.BurnSubtitles = audio, subtitle, burn
	if qualityChanged {
		decision.MaxHeight = height
	}
	if restart {
		if (height > 0 && snap.media.Video() != nil) || burn {
			decision.VideoCopy = false
			decision.VideoCodec = "h264"
		} else if !snap.forcedEncode {
			decision.VideoCopy, decision.VideoCodec = snap.baseDecision.VideoCopy, snap.baseDecision.VideoCodec
		}
	}
	if decision.AudioCopy {
		for _, stream := range snap.media.Streams {
			if stream.Type == "audio" && stream.Index == audio {
				decision.AudioCodec = stream.Codec
			}
		}
	}
	start.Quality = qualityName
	planID := current["plan_id"].(string)
	plan := frontend.PlayPlan{ID: planID, Media: snap.media, Decision: decision, SelectedSubtitle: &subtitle}
	projection, authored := i.projectPlayback(r, access, id, start, plan, format, false, snap.hlsRenditions, snap.replacement, b.Position)
	setEffectiveMediaFileID(projection, snap.effectiveFileID, start.FileID)
	if subtitle >= 0 && projection["selected_tracks"].(map[string]any)["subtitle"] == nil {
		problem(w, http.StatusServiceUnavailable, "urn:ether:problem:track-source-unavailable", "Subtitle unavailable", "The selected subtitle cannot be delivered for this stream.")
		return
	}
	if restart {
		req := frontend.StreamRequest{Format: format, Position: time.Duration(b.Position * float64(time.Second)), SubtitleStream: &subtitle, BurnImageSubtitles: burn}
		if audio >= 0 {
			req.AudioStream = &audio
		}
		if qualityChanged {
			req.MaxHeight = &height
		}
		if _, err := i.host.Sessions.StartStream(r.Context(), access, id, req); err != nil {
			i.playbackError(w, access.Viewer, err, r.Header.Get("Accept-Language"))
			return
		}
		plan.Decision = i.streamDecision(r, access, id, decision)
		next, nextAuthored := i.projectPlayback(r, access, id, start, plan, format, false, snap.hlsRenditions, snap.replacement, b.Position)
		setEffectiveMediaFileID(next, snap.effectiveFileID, start.FileID)
		if subtitle >= 0 && next["selected_tracks"].(map[string]any)["subtitle"] == nil && plan.Decision.BurnSubtitles == decision.BurnSubtitles {
			// Scoped Silo sidecar URLs survive a broker grant change.
			next["selected_tracks"] = projection["selected_tracks"]
			next["subtitle"] = projection["subtitle"]
			next["subtitle_fidelity_policy"] = projection["subtitle_fidelity_policy"]
			nextAuthored = authored
		}
		if next["selected_tracks"].(map[string]any)["subtitle"] == nil {
			subtitle = -1
		}
		projection, authored = next, nextAuthored
	} else {
		projection["timeline"] = current["timeline"]
	}
	projection["plan_attempt_key"] = fmt.Sprintf("%s:tracks:a%d:s%d:q%d", planID, plan.Decision.AudioStream, subtitle, height)
	if origin, ok := current["source"].(map[string]any)["source_origin"]; ok {
		projection["source"].(map[string]any)["source_origin"] = origin
	}
	document := siloPlanDocument(id, projection)
	snap.format, snap.delivery = format, siloDelivery(format, plan.Decision)
	snap.body, snap.requireAuthored, snap.decision, snap.subtitle = document, authored, plan.Decision, subtitle
	i.rememberPlan(id, snap)
	reply(w, http.StatusOK, document)
}

func siloQualityHeight(plan map[string]any, label string) (int, bool) {
	if label == "" {
		return 0, true
	}
	rows, _ := plan["available_qualities"].([]any)
	for _, raw := range rows {
		row := raw.(map[string]any)
		if row["label"] == label {
			height, ok := row["height"].(int)
			return height, ok
		}
	}
	return 0, false
}

func siloPlanDocument(id string, plan map[string]any) map[string]any {
	return map[string]any{"outcome": "playable", "protocol_version": 3, "server_features": siloServerFeatures, "session_id": id, "playback_plan": plan}
}

// ordinalOf is the position of a stream among the media's streams of a kind.
func ordinalOf(media frontend.MediaInfo, kind string, index int) int {
	n := 0
	for _, s := range media.Streams {
		if s.Type != kind {
			continue
		}
		if s.Index == index {
			return n
		}
		n++
	}
	return -1
}

// siloTrackInputs are what a plan's track selection and subtitle delivery
// depend on: the start request's declared abilities, the session's media and
// delivery, and the selected stream indices.
type siloTrackInputs struct {
	r              *http.Request
	viewer         *frontend.Viewer
	access         frontend.SessionAccess
	sessionID      string
	start          startRequest
	media          frontend.MediaInfo
	format         frontend.StreamFormat
	delivery       string
	live           bool
	hlsRenditions  bool
	audioStream    int
	subtitleStream int
	burn           bool
}

// siloTracks builds a plan's selected tracks and subtitle decision, with the
// subtitle inventory, for one selection.
func (i *instance) siloTracks(in siloTrackInputs) (selected, subtitle map[string]any, fidelityPolicy string, requireAuthoredFidelity, assStylingPreserved bool) {
	deliveryClass := "original_http"
	if in.format == frontend.StreamHLS {
		deliveryClass = "hls"
	}
	var clientASSStyling bool
	if in.start.Context.Deliveries != nil {
		if delivCap, ok := in.start.Context.Deliveries[deliveryClass]; ok {
			clientASSStyling = delivCap.Subtitles.ASSStyling
		}
	}
	requireAuthoredFidelity = strings.EqualFold(in.start.SubtitleFidelity, "preserve")
	fidelityPolicy = "allow_simplified_rendering"
	if requireAuthoredFidelity {
		fidelityPolicy = "require_authored_fidelity"
	}
	_, hasSubtitleArtifacts := i.host.Sessions.(frontend.SessionSubtitleArtifacts)
	assStylingPreserved = false
	selected = map[string]any{}
	inventory := []any{}
	subtitle = map[string]any{"mode": "off"}
	ordinal := 0
	audioOrdinal := 0
	// Original-file playback demuxes every embedded track in the player
	// (embedded_subtitles_v1). A track it renders natively needs no server
	// artifact: the plan names its stream and the subtitle is on screen as
	// soon as the video is, with no whole-file extraction.
	native := func(track frontend.StreamInfo) bool {
		// The app switches by the file's own track id; without it the plan
		// fails its validation, so the track goes as a sidecar instead.
		if in.format != frontend.StreamDirect || track.External || track.ExternalURL != "" || track.ContainerTrackID <= 0 || !slices.Contains(in.start.Features, "embedded_subtitles_v1") {
			return false
		}
		return in.start.nativeEmbedded(in.media.Container, track.Codec)
	}
	vttURLs := map[int]string{}
	hlsOK := map[int]bool{}
	var subReqs []frontend.SubtitleURLRequest
	wantHLS := in.format == frontend.StreamHLS && !in.live && in.hlsRenditions && (in.delivery != "server_remux_hls" || slices.Contains(in.start.Features, "hls_remux_subtitle_renditions_v1"))
	for _, track := range in.media.Streams {
		if track.Type != "subtitle" {
			continue
		}
		subReqs = append(subReqs, frontend.SubtitleURLRequest{Index: track.Index, Format: "vtt"})
		if wantHLS && !track.External && track.Index == in.subtitleStream {
			subReqs = append(subReqs, frontend.SubtitleURLRequest{Index: track.Index, Format: "hls"})
		}
	}
	if len(subReqs) > 0 {
		var urls []string
		if batch, ok := i.host.Sessions.(frontend.SubtitleURLBatch); ok {
			if got, err := batch.SubtitleURLs(in.r.Context(), in.access, in.sessionID, subReqs); err == nil && len(got) == len(subReqs) {
				urls = got
			}
		}
		if urls == nil {
			urls = make([]string, len(subReqs))
			for idx, req := range subReqs {
				if u, err := i.host.Sessions.SubtitleURL(in.r.Context(), in.access, in.sessionID, req.Index, req.Format); err == nil {
					urls[idx] = u
				}
			}
		}
		for idx, req := range subReqs {
			if urls[idx] == "" {
				continue
			}
			if req.Format == "hls" {
				hlsOK[req.Index] = true
			} else {
				vttURLs[req.Index] = urls[idx]
			}
		}
	}
	// hls_subtitle_renditions_v1 covers a transcode; a copy remux needs
	// hls_remux_subtitle_renditions_v1 as well.
	hlsRendition := func(track frontend.StreamInfo) map[string]any {
		if !wantHLS || track.External || !hlsOK[track.Index] {
			return nil
		}
		return map[string]any{"group_id": frontend.HLSTextRenditionGroup, "name": frontend.HLSTextRenditionName(track.Title, track.Language, track.Index), "format": "vtt", "mime_type": "text/vtt"}
	}
	for _, track := range in.media.Streams {
		if track.Type == "audio" {
			if track.Index == in.audioStream {
				selected["audio"] = map[string]any{"id": "file:" + in.start.FileID + ":audio:" + strconv.Itoa(audioOrdinal), "index": audioOrdinal}
			}
			audioOrdinal++
		}
		if track.Type != "subtitle" {
			continue
		}
		trackID := "file:" + in.start.FileID + ":subtitle:" + strconv.Itoa(ordinal)
		hearingImpaired := track.HearingImpaired != nil && *track.HearingImpaired
		entry := map[string]any{"track_id": trackID, "combined_index": ordinal, "source": "embedded", "codec": track.Codec, "language": track.Language, "label": track.Title, "forced": track.Forced, "default": track.Default, "hearing_impaired": hearingImpaired, "delivery": "burn_in_only"}
		if track.External {
			entry["source"] = "external"
		} else {
			// Deterministic client join key (schema inventory row fields):
			// the absolute stream index names the /subtitles/{n}.vtt artifact,
			// and the container track id is the Matroska TrackNumber the TV's
			// own extractor keys on — pool position alone can shift when the
			// container holds a track the extractor cannot read.
			entry["stream_index"] = track.Index
			if track.ContainerTrackID > 0 {
				entry["container_track_id"] = strconv.Itoa(track.ContainerTrackID)
			}
		}
		isEmbeddedASS := !track.External && frontend.IsASSSubtitleCodec(track.Codec)
		// Availability is resolved when the client requests the artifact. Do
		// not scan every subtitle track or extract media during startup.
		authoredASS := isEmbeddedASS && hasSubtitleArtifacts
		preserveTrackASS := authoredASS && clientASSStyling
		url := vttURLs[track.Index]
		if strings.HasPrefix(url, "/sessions/media/") {
			entry["delivery"] = "sidecar"
			ext := ".vtt"
			if preserveTrackASS {
				ext = ".ass"
			}
			entry["url"] = "/api/v2/stream/" + in.sessionID + "/subtitles/" + strconv.Itoa(track.Index) + ext
			if sync := i.subtitleSyncMS(in.r, in.viewer); sync != 0 {
				entry["url"] = entry["url"].(string) + "?sync_ms=" + strconv.Itoa(sync)
			}
			if authoredASS {
				entry["font_bundle_url"] = "/api/v2/stream/" + in.sessionID + "/subtitles/" + strconv.Itoa(track.Index) + "/fonts"
			}
		}
		nativeTrack := native(track)
		if url, ok := entry["url"].(string); ok && nativeTrack {
			// The player switches to this stream in its own demux; the row
			// names it on the URL, where the inventory schema allows it.
			sep := "?"
			if strings.Contains(url, "?") {
				sep = "&"
			}
			entry["url"] = url + sep + "embedded_stream_index=" + strconv.Itoa(track.Index)
		}
		inventory = append(inventory, entry)
		if track.Index == in.subtitleStream {
			selected["subtitle"] = map[string]any{"id": trackID, "index": ordinal}
			if in.burn {
				subtitle["mode"] = "burn_in"
				subtitle["track_id"] = trackID
			} else if nativeTrack {
				subtitle["mode"] = "render"
				subtitle["track_id"] = trackID
				subtitle["embedded"] = map[string]any{"stream_index": track.Index, "container_track_id": strconv.Itoa(track.ContainerTrackID)}
			} else if rendition := hlsRendition(track); rendition != nil {
				subtitle["mode"] = "convert"
				subtitle["track_id"] = trackID
				subtitle["hls_rendition"] = rendition
			} else if url, e := entry["url"].(string); e {
				if preserveTrackASS {
					subtitle["mode"] = "render"
					subtitle["track_id"] = trackID
					subtitle["artifact"] = map[string]any{"url": url, "format": "ass", "mime_type": "text/x-ssa", "timing_origin_seconds": 0}
					// The artifact endpoint must still validate completeness; startup
					// cannot claim that authored bytes have already been delivered.
				} else {
					// "preserve" is the app's default preference, sent on every
					// start. Plain text (SubRip, WebVTT, mov_text) converts to
					// WebVTT without losing anything. Only authored ASS styling
					// can be simplified, and then the plan says so instead of
					// refusing to play.
					if isEmbeddedASS {
						fidelityPolicy = "allow_simplified_rendering"
					}
					subtitle["mode"] = "convert"
					subtitle["track_id"] = trackID
					subtitle["artifact"] = map[string]any{"url": url, "format": "vtt", "mime_type": "text/vtt", "timing_origin_seconds": 0}
				}
			} else {
				// No deliverable artifact for the chosen track: start without
				// subtitles rather than fail the start.
				delete(selected, "subtitle")
			}
		}
		ordinal++
	}
	subtitle["inventory"] = inventory
	return selected, subtitle, fidelityPolicy, requireAuthoredFidelity, assStylingPreserved
}
