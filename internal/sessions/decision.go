package sessions

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// DecisionRequest contains the source and client inputs for a playback
// decision. PreferRemux is the adapter's signal that source changes need
// refreshed container headers; the source and requested direct-stream mode
// still determine whether the override applies.
type DecisionRequest struct {
	Session              *core.PlaySession
	Caps                 core.ClientCaps
	Options              core.DecideOptions
	PreferRemux          bool
	Protocol             string
	RemoteMaxBitrateKbps int
	// PreserveSourceOnFailure lets a broker avoid stopping a reused source
	// when an attempted decision cannot be served without a transcoder.
	PreserveSourceOnFailure bool
	// NoVideoTranscode keeps a direct-playable source on DirectPlay rather than
	// letting optional PreferRemux promote it into a video encode.
	NoVideoTranscode bool
}

// Decide preserves the playback remux override for on-demand sources and
// stops the source when a required converter is unavailable.
func Decide(playback core.Playback, transcoder core.Transcoder, r DecisionRequest) (core.Decision, error) {
	ps := r.Session
	if ps == nil {
		return core.Decision{}, core.ErrNotFound
	}
	r.Options.ScreenMaxHeight = ps.Resolution.ScreenEncodeHeight(r.Caps.Screen)
	if r.NoVideoTranscode {
		r.Caps.NoVideoTranscode = true
	}
	requiresRemux := sourceRequiresRemux(playback, ps)
	if r.Options.Protocol == "" {
		switch r.Protocol {
		case core.ProtocolDASH, core.ProtocolHTTP:
			r.Options.Protocol = r.Protocol
		default:
			r.Options.Protocol = core.ProtocolHLS
		}
	}
	if requiresRemux {
		r.Options.DirectPlay = false
	}
	if requiresRemux && ps.ReplacementRestartHeight > 0 {
		r.Options.EncodeMaxHeight = stricterLimit(r.Options.EncodeMaxHeight, ps.ReplacementRestartHeight)
	}
	if requiresRemux && ps.RestartAudioStream != nil {
		r.Options.AudioStream = *ps.RestartAudioStream
	}
	var dec core.Decision
	// An estimated source means the server probe never reached the file
	// (CDN edge unreachable from this egress). For a direct-play-only client
	// the honest decision is a copy: the client probes the file itself
	// before admission and refuses it there if the facts are unusable. A
	// transcode decision here can only fail strict delivery negotiation.
	unverifiedCopy := ps.Info.Estimated && r.Options.DirectPlay && !r.Options.DirectStream
	if unverifiedCopy {
		// Keep the direct-play copy decision.
		dec = core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: !ps.Info.AudioOnly(), AudioCopy: true, Container: ps.Info.Container, AudioStream: r.Options.AudioStream, SubtitleStream: r.Options.SubtitleStream}
	} else if transcoder != nil {
		if requiresRemux && ps.RestartBitrateKbps > 0 && !r.Caps.NoVideoTranscode && !r.Options.DisableVideoTranscode {
			limited := r.Options
			limited.DirectStream = false
			limited.MaxBitrateKbps = stricterLimit(limited.MaxBitrateKbps, ps.RestartBitrateKbps)
			if d := transcoder.Decide(ps.Info, r.Caps, limited); d.Kind == core.DecisionTranscode && d.EncodesVideo(ps.Info) {
				return d, nil
			}
		}
		dec = transcoder.Decide(ps.Info, r.Caps, r.Options)
	} else {
		dec = transcode.Decide(ps.Info, r.Caps, r.Options, transcode.Policy{RemoteMaxBitrateKbps: r.RemoteMaxBitrateKbps})
		if dec.Kind != core.DecisionDirectPlay {
			if playback != nil && !r.PreserveSourceOnFailure {
				playback.Stop(ps.ID)
			}
			return core.Decision{}, &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "conversion", Reasons: []string{"media conversion requires FFmpeg"}}}}
		}
	}
	if requiresRemux {
		if dec.Kind != core.DecisionRemux && dec.Kind != core.DecisionTranscode {
			return core.Decision{}, &frontend.NoCompatiblePathError{RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "conversion", Reasons: []string{"the source changed and needs a new stream"}}}}
		}
		return dec, nil
	}
	onDemand := ps.Resolution != nil && !strings.HasPrefix(ps.Resolution.Release.ID, "local:")
	healthSafety := onDemand && !ps.Resolution.HealthVerified
	preferRemux := (r.PreferRemux || healthSafety) && onDemand && ps.Resolution.Release.Protocol != core.ProtocolTorrent &&
		ps.Resolution.Release.Protocol != core.ProtocolHTTP
	progressiveFile := r.Options.Protocol == core.ProtocolHTTP && (r.Caps.Protocol == "stremio" || r.Caps.Protocol == "xtream")
	if progressiveFile || ps.Info.AudioOnly() && r.Protocol == core.ProtocolHTTP {
		// Compatible progressive streams keep the original file and its byte
		// ranges. A required remux still gets a new output container.
		preferRemux = false
	}
	// Keep native Dolby Vision file playback on Android when the decision
	// accepted the container, tracks and DV profile. Optional source-change
	// remuxing must not send it through a different player/demuxer. A required
	// remux and an explicit client rejection of direct play still win.
	if v := ps.Info.Video(); v != nil && v.DolbyVision && r.Options.DirectPlay &&
		strings.EqualFold(r.Caps.Platform, "Android") && transcode.SupportsDVProfile(r.Caps, v.DolbyVisionProfile) {
		preferRemux = false
	}
	// Keep native file playback when the client Direct Plays the file's video
	// codec (for example 4K HEVC HDR10 on webOS/VIDAA TVs) while its segmented
	// streaming target only accepts another codec (such as H.264). Optional
	// source-change remuxing must not push Direct Play into an unplayable HEVC
	// HLS copy or an unnecessary 4K transcode (#408). A required remux or an
	// explicit client rejection of direct play still wins.
	if v := ps.Info.Video(); v != nil && v.Codec != "" && r.Options.DirectPlay &&
		len(r.Caps.TranscodeVideoCodecs) > 0 && !slices.Contains(r.Caps.TranscodeVideoCodecs, v.Codec) {
		preferRemux = false
	}
	// These apps handle original-file playback themselves. Once the
	// source passed negotiation, an optional remux only changes its delivery.
	if healthSafety && !r.PreferRemux && dec.Kind == core.DecisionDirectPlay &&
		(plexAppleTVClient(string(r.Caps.Protocol), r.Caps) ||
			(r.Caps.Protocol == "plex" && strings.EqualFold(r.Caps.Product, "Plex for iOS")) ||
			clientreg.InfuseJellyfin(r.Caps.Product) || (strings.EqualFold(r.Caps.Product, "VidHub") || strings.HasPrefix(strings.ToLower(r.Caps.Product), "vidhub/")) ||
			strings.Contains(strings.ToLower(r.Caps.Product), "swiftfin")) {
		preferRemux = false
	}
	if healthSafety && !r.PreferRemux && r.Caps.Profiles != nil && len(r.Caps.Profiles.DirectPlay) > 0 && len(r.Caps.Profiles.Transcoding) == 0 {
		preferRemux = false
	}
	// Preserve explicitly enabled file audio and supported TrueHD. An optional
	// source-change remux can change players and the segment muxer cannot carry
	// TrueHD. A required remux still takes the negotiated output path.
	if dec.Kind == core.DecisionDirectPlay &&
		(r.Caps.OwnerPlayback.SupportsAudio(dec.AudioCodec) || dec.AudioCodec == "truehd" || dec.AudioCodec == "mlp") {
		preferRemux = false
	}
	preferHLSCopy := r.Options.Protocol == core.ProtocolHLS && r.Options.PreferHLSCopyContainer != ""
	if (!preferRemux && !preferHLSCopy) || !r.Options.DirectStream || dec.Kind != core.DecisionDirectPlay || transcoder == nil {
		return dec, nil
	}
	opts := r.Options
	opts.DirectPlay = false
	output := transcoder.Decide(ps.Info, r.Caps, opts)
	if preferHLSCopy && output.Kind == core.DecisionRemux && output.Container == opts.PreferHLSCopyContainer &&
		output.VideoCopy && output.AudioCopy && !output.EncodesVideo(ps.Info) &&
		!output.StripDolbyVision && !output.ConvertDolbyVision {
		return output, nil
	}
	if !preferRemux || (output.Kind != core.DecisionRemux && output.Kind != core.DecisionTranscode) {
		return dec, nil
	}
	if r.Caps.NoVideoTranscode && output.EncodesVideo(ps.Info) {
		return dec, nil
	}
	if healthSafety && !r.PreferRemux {
		// Trade original playback for a copy only when it preserves the
		// selected tracks and matches the client's delivery profile.
		if output.Kind != core.DecisionRemux || output.EncodesVideo(ps.Info) || !output.AudioCopy ||
			(output.StripDolbyVision && !dec.StripDolbyVision) {
			return dec, nil
		}
		if r.Caps.Profiles != nil && len(r.Caps.Profiles.Transcoding) > 0 &&
			!profileDeliveryAllowed(r.Caps.Profiles, output, ps.Info, opts.Protocol) {
			return dec, nil
		}
		output.Reason = "remux for failover safety: health unverified"
	}
	return output, nil
}

func prefersMP4InterleaveRemux(ps *core.PlaySession, opts core.DecideOptions) bool {
	if ps == nil || !ps.Info.PoorlyInterleaved || !opts.DirectPlay || !opts.DirectStream || ps.Resolution == nil {
		return false
	}
	if _, local := ps.Source.(core.LocalFileSource); local {
		return false
	}
	release := ps.Resolution.Release
	// A local .strm entry points to a streamed file. A native file or a
	// plugin folder grant can serve its bytes from disk.
	if strings.HasSuffix(strings.ToLower(release.Name), ".strm") {
		return true
	}
	return !release.GrantedLocalFile() && !strings.HasPrefix(release.ID, "local:")
}

func sourceRequiresRemux(playback core.Playback, ps *core.PlaySession) bool {
	if ps.RequiresRemux {
		return true
	}
	rr, ok := playback.(core.RemuxRequirer)
	return ok && ps.ID != "" && rr.RequiresRemux(ps.ID)
}

// recordPlaybackDecision tells the playback manager which delivery was
// actually started for a source, so its session snapshots (Activity ›
// Now playing, /status/sessions) show the current decision instead of a
// stale direct read or none at all. A remux or transcode also satisfies
// a pending RequiresRemux on the playback session. Callers must not hold
// the broker lock: the playback manager notifies its own subscribers.
func (b *Broker) recordPlaybackDecision(ctx context.Context, playID string, dec core.Decision, opening ...core.VelaOpeningDecision) {
	if b == nil || playID == "" || dec.Kind == "" {
		return
	}
	var admitted core.VelaOpeningDecision
	if len(opening) > 0 && opening[0].Reason != "" {
		admitted = opening[0]
	}
	if rec, ok := b.deps.Playback.(interface {
		SetVelaOpeningDecisionContext(context.Context, string, core.Decision, core.VelaOpeningDecision)
	}); ok {
		rec.SetVelaOpeningDecisionContext(ctx, playID, dec, admitted)
		return
	}
	if admitted.Reason != "" {
		if rec, ok := b.deps.Playback.(interface {
			SetVelaOpeningDecision(string, core.Decision, core.VelaOpeningDecision)
		}); ok {
			rec.SetVelaOpeningDecision(playID, dec, admitted)
			return
		}
	}
	if rec, ok := b.deps.Playback.(core.PlaybackDecisionRecorder); ok {
		rec.SetDecision(playID, dec)
	}
}

// playMethod maps a broker decision to the MediaBrowser PlayMethod vocabulary.
func playMethod(kind core.DecisionKind) string {
	switch kind {
	case core.DecisionDirectPlay:
		return "DirectPlay"
	case core.DecisionRemux:
		return "DirectStream"
	case core.DecisionTranscode:
		return "Transcode"
	}
	return ""
}
