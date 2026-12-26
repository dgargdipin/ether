package sessions

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// A successful HLS start is not evidence that an estimated or unprobed stream
// is compatible. Advertise HLS only when at least one video or audio codec is
// actually known.
func knownHLSStream(info core.MediaInfo) bool {
	if info.Estimated {
		return false
	}
	for _, stream := range info.Streams {
		if (stream.Type == "video" || stream.Type == "audio") && stream.Codec != "" {
			return true
		}
	}
	return false
}

// planAlternatives evaluates the already-open source: it never resolves a
// second release, starts an encoder, or consumes another stream slot.
func (b *Broker) planAlternatives(source *core.PlaySession, req frontend.PlanRequest) (direct, remux, encode bool) {
	if req.Intent.Options.DirectPlay {
		candidate := req
		candidate.Intent.Options.DirectPlay = true
		candidate.Intent.Options.DirectStream = false
		d, err := b.decideProfile(source, candidate)
		direct = err == nil && d.Kind == core.DecisionDirectPlay
	}
	if req.Intent.Options.DirectStream && b.deps.Transcoder != nil {
		candidate := req
		candidate.Intent.OriginalPlayback = nil
		candidate.Intent.Options.DirectPlay = false
		candidate.Intent.Options.DirectStream = true
		d, err := b.decideProfile(source, candidate)
		remux = err == nil && d.Kind == core.DecisionRemux && !decisionEncodes(d, source.Info)
	}
	if b.deps.Transcoder != nil && (req.Intent.AllowTranscoding == nil || *req.Intent.AllowTranscoding) {
		candidate := req
		candidate.Intent.OriginalPlayback = nil
		candidate.Intent.Options.DirectPlay = false
		candidate.Intent.Options.DirectStream = req.Channel == "" && b.videoOff(req.Caps)
		d, err := b.decideProfile(source, candidate)
		encode = err == nil && decisionEncodes(d, source.Info)
	}
	return
}

// hlsPlanOutput uses the very same output decision as StartStream. Only
// containers preserved by the transcoder are authoritative here; an unknown
// value may be normalized later and must not become a guessed DTO claim.
func (b *Broker) hlsPlanOutput(source *core.PlaySession, req frontend.PlanRequest, decision core.Decision) (bool, string) {
	eligible, container, _ := b.hlsPlanDelivery(source, req, decision)
	return eligible, container
}

func (b *Broker) hlsPlanDelivery(source *core.PlaySession, req frontend.PlanRequest, decision core.Decision) (bool, string, bool) {
	if decision.Reason == "original_runtime" {
		req.Intent.OriginalPlayback = nil
		req.Intent.Options.ServerHLS = req.Intent.Options.DirectPlay
		req.Intent.Options.DirectPlay = false
		var err error
		decision, err = b.decideProfile(source, req)
		if err != nil {
			return false, "", false
		}
	}
	output, eligible := b.hlsOutputDecision(source, req.Caps, req.Intent.Options, req.Intent.AllowTranscoding, decision)
	if !eligible && decision.Kind == core.DecisionDirectPlay {
		req.Intent.OriginalPlayback = nil
		req.Intent.Options.ServerHLS = req.Intent.Options.DirectPlay
		req.Intent.Options.DirectPlay = false
		if d, err := b.decideProfile(source, req); err == nil {
			output, eligible = b.hlsOutputDecision(source, req.Caps, req.Intent.Options, req.Intent.AllowTranscoding, d)
		}
	}
	if !eligible || source == nil || !knownHLSStream(source.Info) {
		return false, "", false
	}
	encodesVideo := output.EncodesVideo(source.Info)
	switch output.Container {
	case "mpegts", "fmp4", "mkv":
		return true, output.Container, encodesVideo
	default:
		return true, "", encodesVideo
	}
}

// httpPlanOutput uses the same output decision as StartStream(StreamHTTP) to
// report whether progressive HTTP transcode delivery is available.
func (b *Broker) httpPlanOutput(source *core.PlaySession, req frontend.PlanRequest, decision core.Decision) (bool, string) {
	if source == nil || source.Info.Estimated || !source.Info.HasPlayableMedia() {
		return false, ""
	}
	output, eligible := b.httpOutputDecision(source, req.Caps, req.Intent.Options, req.Intent.AllowTranscoding, decision)
	if !eligible {
		return false, ""
	}
	return true, output.Container
}
