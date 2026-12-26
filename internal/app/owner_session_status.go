package app

import (
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
)

// ownerSessionStatus adds console-only fields without changing protocol wire responses.
type ownerSessionStatus struct {
	*core.PlaySession
	IP               string         `json:"ip"`
	NetworkReason    string         `json:"networkReason,omitempty"`
	BitrateKbps      int64          `json:"bitrateKbps"`
	BitrateCapKbps   int            `json:"bitrateCapKbps,omitempty"`
	BitrateCapSource string         `json:"bitrateCapSource,omitempty"`
	SourceVideo      string         `json:"sourceVideo"`
	OutputVideo      string         `json:"outputVideo"`
	SourceAudio      string         `json:"sourceAudio"`
	OutputAudio      string         `json:"outputAudio"`
	Container        string         `json:"container"`
	RatingKey        core.RatingKey `json:"ratingKey"`
	Subtitle         string         `json:"subtitle"`
}

func (a *App) ownerSessionStatusesWithBudget(sessions []*core.PlaySession) []ownerSessionStatus {
	out := ownerSessionStatuses(sessions)
	if a == nil {
		return out
	}
	for i := range out {
		out[i].NetworkReason = a.playbackLocalityReason(out[i].IP, out[i].Client.Remote)
		if capKbps, src := a.sessionBudgetCapInfo(out[i].PlaySession); src != "" && capKbps > 0 {
			out[i].BitrateCapKbps = capKbps
			out[i].BitrateCapSource = src
			if out[i].PlaySession.Encoder != nil &&
				out[i].PlaySession.Encoder.Decision.Reason == core.UploadBudgetReason(capKbps) {
				view := *out[i].PlaySession
				view.DecisionReason = view.Encoder.Decision.Reason
				out[i].PlaySession = &view
			}
			if out[i].PlaySession != nil && out[i].PlaySession.Decision == core.DecisionTranscode && (out[i].BitrateKbps == 0 || out[i].BitrateKbps > int64(capKbps)) {
				out[i].BitrateKbps = int64(capKbps)
			}
		}
	}
	return out
}

func ownerSessionStatuses(sessions []*core.PlaySession) []ownerSessionStatus {
	// A frontend may prepare a new source while delivery continues on the
	// current one. Show the playing, paused, or away session until the handoff.
	// Keep standalone starts and independent file, disc and live TV sessions.
	playing := make(map[ownerPlaybackKey]struct{})
	for _, s := range sessions {
		if key, ok := ownerStatusPlaybackKey(s); ok && !s.PreparedOnly &&
			(core.SessionActiveStream(s) || core.SessionPaused(s) || core.SessionAway(s)) {
			playing[key] = struct{}{}
		}
	}
	out := make([]ownerSessionStatus, 0, len(sessions))
	for _, p := range sessions {
		if p == nil {
			continue
		}
		if key, ok := ownerStatusPlaybackKey(p); ok && p.PreparedOnly {
			if _, exists := playing[key]; exists {
				continue
			}
		}
		out = append(out, ownerSessionDetails(p))
	}
	return out
}

type ownerPlaybackKey struct {
	viewer   int64
	client   string
	protocol core.Protocol
	item     core.RatingKey
}

func ownerStatusPlaybackKey(s *core.PlaySession) (ownerPlaybackKey, bool) {
	if s == nil || s.UserID == 0 || s.ClientID == "" || s.Key == 0 ||
		s.IndependentRead || s.Client.StaticRead || s.Client.Protocol == "webdav" || s.PlaybackGroup != "" || s.LiveChannel != nil {
		return ownerPlaybackKey{}, false
	}
	return ownerPlaybackKey{viewer: s.UserID, client: s.ClientID, protocol: s.Client.Protocol, item: s.Key}, true
}

func ownerSessionDetails(p *core.PlaySession) ownerSessionStatus {
	out := ownerSessionStatus{
		PlaySession:   p,
		IP:            p.Client.ClientIP,
		NetworkReason: clientnet.LocalityReason(p.Client.ClientIP, p.Client.Remote),
		RatingKey:     p.Key,
	}
	if display := frontend.PlayingSourceDisplay(p); display != nil {
		view := *p
		view.PlaybackSource = display
		out.PlaySession = &view
	}
	// Direct play and copies carry the source's own bitrate. Delivery speed
	// (SpeedBps) is bursty — zero while the player's buffer is full, hundreds
	// of Mbps while it refills — so it is never shown as the stream bitrate.
	out.BitrateKbps = sourceBitrateKbps(p.Info)
	d := p.DeliveryDecision
	if p.Encoder != nil {
		d = &p.Encoder.Decision
	}
	if p.Decision == core.DecisionTranscode || (p.Decision == core.DecisionRemux && d != nil && !d.AudioCopy) {
		out.BitrateKbps = 0
		if d != nil && d.BitrateKbps > 0 {
			out.BitrateKbps = int64(d.BitrateKbps)
		}
	}
	if p.Decision == core.DecisionDirectPlay && !p.Info.Estimated {
		out.Container = p.Info.Container
	} else if d != nil {
		out.Container = d.Container
	}
	var video *core.StreamInfo
	if !p.Info.Estimated {
		video = p.Info.Video()
	}
	if video != nil {
		out.SourceVideo = videoLabel(video.Codec, video.Height, videoRange(video))
	}
	var audio, subtitle *core.StreamInfo
	if d != nil && !p.Info.Estimated {
		for i := range p.Info.Streams {
			st := &p.Info.Streams[i]
			if st.Type == "audio" && st.Index == d.AudioStream {
				audio = st
			}
			if st.Type == "subtitle" && st.Index == d.SubtitleStream {
				subtitle = st
			}
		}
	}
	if audio == nil && !p.Info.Estimated {
		for i := range p.Info.Streams {
			st := &p.Info.Streams[i]
			if st.Type == "audio" {
				if audio == nil || st.Default {
					audio = st
					if st.Default {
						break
					}
				}
			}
		}
	}
	if audio != nil {
		out.SourceAudio = audioLabel(audio.Codec, audio.ChannelLayout, audio.Channels)
	}
	if video != nil {
		if p.Decision == core.DecisionDirectPlay || (d != nil && d.VideoCopy) {
			out.OutputVideo = out.SourceVideo
		} else if d != nil {
			h := 0
			if video.Height > 0 {
				h = video.Height
				if d.MaxHeight > 0 && d.MaxHeight < h {
					h = d.MaxHeight
				}
				h -= h % 2
			}
			rng := ""
			if d.ToneMap {
				rng = "SDR"
			}
			out.OutputVideo = videoLabel(d.VideoCodec, h, rng)
		}
	}
	if p.Decision == core.DecisionDirectPlay || (d != nil && d.AudioCopy) {
		out.OutputAudio = out.SourceAudio
	} else if d != nil {
		channels := d.AudioChannels
		if channels == 0 && audio != nil && audio.Channels > 0 {
			channels = audio.Channels
			limit := 2
			if d.AudioCodec == "ac3" || d.AudioCodec == "eac3" {
				limit = 6
			}
			if channels > limit {
				channels = limit
			}
		}
		layout := ""
		if channels == 2 {
			layout = "stereo"
		} else if audio != nil && channels == audio.Channels {
			layout = audio.ChannelLayout
		}
		out.OutputAudio = audioLabel(d.AudioCodec, layout, channels)
	}
	if subtitle != nil {
		parts := []string{}
		if subtitle.Language != "" {
			parts = append(parts, subtitle.Language)
		}
		if subtitle.Codec != "" {
			parts = append(parts, strings.ToUpper(subtitle.Codec))
		}
		if len(parts) > 0 && d.BurnSubtitles {
			parts = append(parts, "burned")
		}
		out.Subtitle = strings.Join(parts, " ")
	}
	return out
}
func codecLabel(codec string) string {
	switch strings.ToLower(codec) {
	case "h264":
		return "H.264"
	case "hevc", "h265":
		return "HEVC"
	case "av1":
		return "AV1"
	case "vp9":
		return "VP9"
	}
	return strings.ToUpper(codec)
}
func videoRange(v *core.StreamInfo) string {
	if v.DolbyVision {
		return "Dolby Vision"
	}
	switch strings.ToLower(v.ColorTransfer) {
	case "smpte2084":
		return "HDR10"
	case "arib-std-b67":
		return "HLG"
	case "bt709", "iec61966-2-1", "smpte170m":
		return "SDR"
	}
	return ""
}
func videoLabel(codec string, height int, dynamicRange string) string {
	parts := []string{}
	if codec != "" {
		parts = append(parts, codecLabel(codec))
	}
	if height > 0 {
		parts = append(parts, fmt.Sprintf("%dp", height))
	}
	if dynamicRange != "" {
		parts = append(parts, dynamicRange)
	}
	return strings.Join(parts, " ")
}
func audioLabel(codec, layout string, channels int) string {
	parts := []string{}
	if codec != "" {
		parts = append(parts, codecLabel(codec))
	}
	switch strings.ToLower(layout) {
	case "mono":
		layout = "1.0"
	case "stereo":
		layout = "2.0"
	}
	if layout != "" {
		parts = append(parts, layout)
	} else if channels > 0 {
		parts = append(parts, fmt.Sprintf("%dch", channels))
	}
	return strings.Join(parts, " ")
}

// sourceBitrateKbps is the media's overall bitrate: the probed value when
// known, otherwise file size over duration.
func sourceBitrateKbps(info core.MediaInfo) int64 {
	if info.BitrateKbps > 0 {
		return int64(info.BitrateKbps)
	}
	if ms := info.Duration.Milliseconds(); info.Size > 0 && ms > 0 {
		return info.Size * 8 / ms // bits per millisecond == kbit/s
	}
	return 0
}
