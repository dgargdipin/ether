package vela

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

func setPlaybackDecisionReason(path object, decision frontend.Decision, language string) {
	reason, code := decision.Reason, decision.ReasonCode
	if decision.RemuxesForMP4Interleave() {
		const message = frontend.MP4InterleaveRemuxReason
		reason = rowtext.Template(message).Render(rowtext.Locale(language), message)
	}
	const hlsReason = "Ether chose HLS delivery"
	if strings.Contains(reason, hlsReason) {
		const message = "Ether chose how to stream this video"
		label := rowtext.Template(message).Render(rowtext.Locale(language), message)
		reason = strings.Replace(reason, hlsReason, label, 1)
	}
	if code == "" {
		switch decision.Kind {
		case frontend.DecisionDirectPlay:
			code = "compatible_source"
			if reason == "" {
				reason = "The original source is compatible with this device."
			}
		case frontend.DecisionRemux:
			code = "compatible_remux"
			if reason == "" {
				reason = "The server repackages the source for this playback path."
			}
		case frontend.DecisionTranscode:
			code = "transcode_required"
			if reason == "" {
				reason = "The server converts the source for this playback path."
			}
		}
	}
	path["decisionReason"] = reason
	if code != "" {
		path["decisionReasonCode"] = code
	} else {
		delete(path, "decisionReasonCode")
	}
}

// refreshOutput reads only existing sessions. Codec claims come from real init
// bytes; planned and unused rungs never start work. The session must be
// unpublished or a private snapshot; never hold the live UI lock here.
func (i *instance) refreshOutput(ctx context.Context, id string, s *playSession) bool {
	if s.archive != nil {
		if s.archive.info.ChannelID != "" {
			return refreshStartOver(s, i.catchUpNow())
		}
		return i.refreshLiveWindow(ctx, s.archive.tuneID, s)
	}
	liveChanged := i.refreshLiveWindow(ctx, id, s)
	hs, ok := i.host.Sessions.TranscodeFor(ctx, id)
	paths, _ := s.plan["paths"].([]object)
	before, _ := json.Marshal(object{"paths": paths, "preparation": s.plan["preparation"], "ladder": s.plan["ladder"]})
	delete(s.plan, "ladder")
	for _, path := range paths {
		playURL, _ := path["url"].(string)
		hls := path["transport"] == "hls"
		masterURL, query, _ := strings.Cut(playURL, "?")
		params, _ := url.ParseQuery(query)
		master := hls && strings.HasSuffix(masterURL, "/master.m3u8") && s.rungFor(path) == ""
		if s.client.Features.AdaptiveHLS && hls && path["id"] == adaptivePathID && path["readiness"] == "on-demand" && playURL == "" {
			if s.adaptiveUnavailable != "" {
				delete(path, "adaptive")
				setAdaptiveUnavailable(path, s.adaptiveUnavailable, s.accessDevice.Language)
			} else {
				path["adaptive"] = true
				delete(path, "adaptiveUnavailable")
			}
			continue
		}
		handoff := master && path["id"] == adaptivePathID && s.plan["selectedPathId"] == adaptivePathID && s.plan["serverHandoff"] == "completed"
		// An explicit opening also carries the selected quality across a seek.
		if handoff && params.Get("start") != "opening" {
			params.Set("start", "low")
			path["url"] = masterURL + "?" + params.Encode()
		}
		if s.client.Features.AdaptiveHLS && (hls || path["id"] == s.plan["selectedPathId"]) &&
			(!master || !ok || hs == nil) && path["adaptiveUnavailable"] == nil {
			reason := "hls_unavailable"
			switch {
			case path["original"] == true:
				reason = "original_selected"
			case s.plan["media"] == "audio":
				reason = "audio_only"
			case master:
				reason = "adaptive_not_started"
			case hls && s.rungFor(path) != "":
				reason = "fixed_quality_selected"
			case playURL == "":
				reason = "adaptive_not_started"
			case s.channelID != "":
				reason = "live_timeline"
			}
			delete(path, "adaptive")
			setAdaptiveUnavailable(path, reason, s.accessDevice.Language)
			if playURL != "" {
				slog.Debug("adaptive HLS unavailable", "session", id, "reason", reason)
			}
		}
		if !ok || hs == nil || path["transport"] != "hls" || playURL == "" {
			continue
		}
		if master && path["id"] == s.plan["selectedPathId"] {
			if d, ok := hs.(interface{ Decision() frontend.Decision }); ok {
				setPlaybackDecisionReason(path, d.Decision(), s.accessDevice.Language)
			}
		}
		if clock, ok := hs.(interface{ TimelineOrigin() time.Duration }); ok {
			path["timelineOriginSeconds"] = clock.TimelineOrigin().Seconds()
		}
		wasAdaptive := path["adaptive"] == true
		delete(path, "adaptive")
		var adaptiveRungs []frontend.HLSRung
		if s.client.Features.AdaptiveHLS && master && !params.Has("rendition") {
			if adaptive, ok := hs.(frontend.AdaptiveHLSSession); ok {
				adaptiveRungs = adaptive.AdaptiveRungs()
			}
			if cap, err := strconv.Atoi(params.Get("maxBitrate")); err == nil && cap > 0 {
				if capped, ok := hs.(interface{ AdaptiveRungsWithin(int) []frontend.HLSRung }); ok {
					adaptiveRungs = capped.AdaptiveRungsWithin(cap)
				}
				adaptiveRungs = frontend.AdaptiveRungsAtOrBelow(adaptiveRungs, cap)
				if len(adaptiveRungs) == 1 {
					path["maxBitrate"] = max(pathBitrate(path), adaptiveRungs[0].Bandwidth)
				}
			} else if capped, ok := hs.(interface{ AdaptiveBitrateLimit() int }); ok {
				if limit := capped.AdaptiveBitrateLimit(); limit > 0 {
					path["maxBitrate"] = limit
				} else if handoff {
					delete(path, "maxBitrate")
				}
			}
			if d, ok := hs.(interface{ Decision() frontend.Decision }); ok && d.Decision().Kind == frontend.DecisionTranscode ||
				len(adaptiveRungs) > 0 && adaptiveRungs[0].ID != "base" {
				path["kind"] = "transcode"
			}
			if len(adaptiveRungs) > 1 {
				path["adaptive"] = true
				delete(path, "adaptiveUnavailable")
				if path["id"] == s.plan["selectedPathId"] {
					if source, ok := i.host.Sessions.(frontend.VelaMasterLadder); ok {
						rungs := source.VelaMasterRungs(id, hs, params)
						if len(rungs) > 1 {
							s.plan["ladder"] = velaLadder(rungs)
						}
					}
				}
			} else {
				reason := "adaptive_not_started"
				if diagnostics, ok := hs.(interface{ AdaptiveHLSUnavailable() string }); ok {
					if code := diagnostics.AdaptiveHLSUnavailable(); code != "" {
						reason = code
					}
				}
				if params.Has("maxBitrate") {
					reason = "bitrate_limit"
				} else if s.channelID != "" {
					reason = "live_timeline"
				} else if s.plan["media"] == "audio" {
					reason = "audio_only"
				}
				previous, _ := path["adaptiveUnavailable"].(object)
				if (wasAdaptive || adaptiveRungs == nil) && previous["reason"] != reason {
					slog.Debug("adaptive HLS unavailable", "session", id, "reason", reason)
				}
				setAdaptiveUnavailable(path, reason, s.accessDevice.Language)
			}
		}
		adaptive := path["adaptive"] == true
		delete(path, "initialRenditionId")
		if adaptive && params.Get("start") == "opening" {
			if opening, ok := hs.(interface{ PreferredOpeningRenditionID() string }); ok {
				id := opening.PreferredOpeningRenditionID()
				if id != "" && slices.ContainsFunc(adaptiveRungs, func(r frontend.HLSRung) bool { return r.ID == id }) {
					path["initialRenditionId"] = id
				}
			}
		}
		if ladder, ok := hs.(interface{ Rungs() []frontend.HLSRung }); ok {
			qualities := []object{}
			base := hlsDirectory(masterURL)
			rungs := adaptiveRungs
			initial := s.rungFor(path)
			if rungs == nil {
				rungs = ladder.Rungs()
				if initial == "" && len(rungs) > 0 && rungs[0].ID == "base" && rungs[0].VideoCopy {
					// The copy master opens the source rendition. Encoded
					// choices have their own explicit quality paths.
					rungs = rungs[:1]
				}
			}
			encodedPlaylist := "index.m3u8"
			if scoped, ok := hs.(interface{ HLSRenditionPlaylistName() string }); ok {
				encodedPlaylist = scoped.HLSRenditionPlaylistName()
			}
			if !adaptive && initial == "" {
				initial = "base"
				if len(adaptiveRungs) == 1 {
					initial = adaptiveRungs[0].ID
				}
			}
			for _, r := range rungs {
				if r.Width <= 0 || r.Height <= 0 || r.Bandwidth <= 0 || r.ID == "" || strings.ContainsAny(r.ID, "/\\?#%\r\n") {
					continue
				}
				playlist := "index.m3u8"
				if r.ID != "base" && !r.VideoCopy && (r.ID != initial || path["id"] != s.plan["selectedPathId"]) {
					playlist = encodedPlaylist
				}
				q := qualityTarget(r)
				q["id"], q["url"] = r.ID, base+r.ID+"/"+playlist
				if r.OutputCodecs != "" {
					codecs := strings.Split(r.OutputCodecs, ",")
					q["videoCodec"], q["codecStatus"] = codecs[0], "verified"
					if len(codecs) > 1 {
						q["audioCodec"] = codecs[1]
						if path["id"] == s.plan["selectedPathId"] {
							tracks, _ := s.plan["audioTracks"].([]object)
							for _, track := range tracks {
								if track["id"] == s.plan["selectedAudioTrackId"] && r.OutputAudioChannels > 0 {
									track["channels"] = r.OutputAudioChannels
								}
							}
						}
					}
				}
				if !adaptive && r.ID == initial {
					path["initialRenditionId"] = r.ID
					if path["quality"] != nil {
						target := qualityTarget(r)
						target["videoCodec"], target["codecStatus"] = q["videoCodec"], q["codecStatus"]
						path["quality"] = target
					}
				}
				qualities = append(qualities, q)
			}
			path["qualities"] = qualities
		}
	}
	if diagnostics, ok := hs.(frontend.HLSDiagnosticSession); ok {
		d := diagnostics.PlaybackDiagnostics()
		s.diagnostics = d.Records
		events := append([]frontend.HLSPreparationEvent{}, s.preparation...)
		events = append(events, d.Events...)
		s.plan["preparation"] = object{"sourceGeneration": s.source, "seekGeneration": s.seek, "events": events}
	}
	after, _ := json.Marshal(object{"paths": paths, "preparation": s.plan["preparation"], "ladder": s.plan["ladder"]})
	return liveChanged || string(before) != string(after)
}

// refreshLiveWindow never opens an output. The playlist response headers remain
// authoritative when publication advances between this read and the fetch.
func (i *instance) refreshLiveWindow(ctx context.Context, id string, s *playSession) bool {
	live, ok := s.plan["live"].(object)
	if !ok {
		return false
	}
	before, _ := json.Marshal(live)
	previousAnchor, previousEdge := live["anchor"], live["liveEdgeSeconds"]
	delete(live, "anchor")
	delete(live, "windowStartSeconds")
	delete(live, "liveEdgeSeconds")
	delete(live, "timeshift")
	var window frontend.LiveWindow
	err := frontend.ErrNotAvailable
	if s.archive != nil {
		window, err = i.host.LiveTV.(frontend.LiveCatchUp).CatchUpLiveWindow(ctx, id)
	} else if reader, ok := i.host.Sessions.(frontend.LiveWindowReader); ok {
		window, err = reader.LiveWindow(ctx, id)
	}
	if err == nil && window.Anchor.MediaSequence >= 0 && window.Anchor.MediaSequence <= 1<<53-1 {
		live["anchor"] = window.Anchor
		live["windowStartSeconds"] = window.Anchor.WindowStartSeconds
		live["liveEdgeSeconds"] = window.LiveEdgeSeconds
		if previousEdge != window.LiveEdgeSeconds || previousAnchor != window.Anchor || live["edgeAt"] == nil {
			live["edgeAt"] = i.catchUpNow()
		}
		if window.TimeshiftMinutes > 0 {
			live["timeshift"] = object{"maxMinutes": window.TimeshiftMinutes}
		}
	} else {
		delete(live, "edgeAt")
	}
	s.updateBehindLive()
	after, _ := json.Marshal(live)
	return string(before) != string(after)
}

func liveWindowBounds(v any) (start, edge float64, ok bool) {
	live, ok := v.(object)
	if !ok {
		return 0, 0, false
	}
	start, okStart := live["windowStartSeconds"].(float64)
	edge, okEdge := live["liveEdgeSeconds"].(float64)
	if !okStart || !okEdge || math.IsNaN(start) || math.IsInf(start, 0) || math.IsNaN(edge) || math.IsInf(edge, 0) || start < 0 || edge < start {
		return 0, 0, false
	}
	return start, edge, true
}

func durationFromSeconds(sec float64) time.Duration {
	if sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
		return 0
	}
	return time.Duration(math.Round(sec * float64(time.Second)))
}

// rebaseLivePosition maps a live session's playback position onto the new
// rendition's live window so positionSeconds, windowStartSeconds and
// liveEdgeSeconds stay on one timeline across a replan (whether the new lease
// starts fresh at 0 or joins an already-running rendition).
func rebaseLivePosition(live any, prevPos time.Duration, oldStart, oldEdge float64, carryBehind bool) time.Duration {
	newStart, newEdge, hasNew := liveWindowBounds(live)
	if !hasNew {
		return 0
	}
	posSec := newEdge
	if carryBehind {
		prevSec := prevPos.Seconds()
		if prevSec >= oldStart {
			behind := oldEdge - prevSec
			if behind < 0 {
				behind = 0
			}
			posSec = newEdge - behind
			if posSec < newStart {
				posSec = newStart
			}
		}
	}
	return durationFromSeconds(posSec)
}

func (s *playSession) updateBehindLive() {
	if live, ok := s.plan["live"].(object); ok {
		_, edge, _ := liveWindowBounds(live)
		live["behindLiveSeconds"] = max(0, edge-s.position.Seconds())
	}
}

// alignUnobservedLivePosition starts viewers at the live edge until they
// report a position or set one through a command.
func alignUnobservedLivePosition(s *playSession) {
	if s.observedSource == s.source || s.plan["state"] == "paused" {
		return
	}
	live, _ := s.plan["live"].(object)
	if live["mode"] == "startOver" {
		return
	}
	start, edge, ok := liveWindowBounds(live)
	if !ok {
		return
	}
	if sec := s.position.Seconds(); sec == 0 || sec < start || sec > edge {
		s.position = durationFromSeconds(edge)
		s.plan["positionSeconds"] = s.position.Seconds()
		s.updateBehindLive()
	}
}

type ladderVariant struct {
	id        string
	Height    int     `json:"height"`
	Bandwidth int     `json:"bandwidth"`
	Copy      bool    `json:"copy"`
	Speed     float64 `json:"speed,omitempty"`
}

func velaLadder(rungs []frontend.HLSRung) []ladderVariant {
	variants := make([]ladderVariant, 0, len(rungs))
	for _, rung := range rungs {
		v := ladderVariant{id: rung.ID, Height: rung.Height, Bandwidth: rung.Bandwidth, Copy: rung.VideoCopy}
		if !v.Copy && rung.EncodeSpeed > 0 {
			v.Speed = rung.EncodeSpeed
		}
		variants = append(variants, v)
	}
	return variants
}
