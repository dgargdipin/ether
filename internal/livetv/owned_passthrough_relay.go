package livetv

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type passthroughOversize struct{ segment playlistSegment }

const passthroughCutGrace = 750 * time.Millisecond

func (*passthroughOversize) Error() string { return "live source segment exceeds the playlist target" }

func (in *hlsIngest) skipOversize(s playlistSegment) {
	in.lastMSN, in.lastURI, in.gapNext = s.msn, s.uri, true
	in.renewing = false
	in.skipped++
	in.skippedTotal++
}

// handoffOverlong keeps the existing timeline, sequence numbers and fixed
// target. The replacement muxer starts after the last accepted source
// segment and re-encodes the long GOP to cuts that fit the target.
func (p *passthroughProducer) handoffOverlong(ctx context.Context) bool {
	p.tl.producerChanging()
	if p.viewer == nil || p.s.transcoder() == nil || !p.s.o.OperatorPolicy.Allows(operatorpolicy.VideoEncode) {
		return false
	}
	viewer := p.viewer()
	if viewer == nil {
		return false
	}
	viewer.mu.Lock()
	input := &session{ctx: ctx, info: viewer.info, user: viewer.user, caps: viewer.caps, direct: p.direct, ephemeral: p.ephemeral,
		inputURL: p.raw, inputSource: p.src, inputHeaders: p.headers.Clone(), sniffedManifest: p.manifestFor(p.raw)}
	viewer.mu.Unlock()
	input.info.Channel = p.c
	input.info.Channel.Transcode = true
	relay, err := p.openOverlongRelay(ctx, input)
	if err != nil {
		p.log.Warn("owned passthrough could not relay an overlong segment", Diagnose("relay_start", err).LogAttrs()...)
		return false
	}
	p.reportHistory()
	p.releaseInput()
	defer p.s.revokeInput(input)
	defer relay.close()
	p.relay.Store(relay)
	defer p.relay.Store(nil)
	p.log.Warn("owned passthrough handed off overlong segments to the relay", "target", p.tl.targetDuration())
	relay.run(ctx)
	return true
}

func (p *passthroughProducer) openOverlongRelay(ctx context.Context, input *session) (*relayProducer, error) {
	s := p.s
	start, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	src := p.src
	src.URL = p.raw
	if err := s.grantInputForContext(start, input, src, p.headers, true, 0); err != nil {
		return nil, err
	}
	accepted := false
	defer func() {
		if !accepted {
			s.revokeInput(input)
		}
	}()
	if _, _, err := s.sniffInput(start, input, 7); err != nil {
		return nil, err
	}
	info := input.info.MediaInfo
	if info == nil {
		var err error
		info, err = s.probeSessionInput(start, input)
		if err != nil {
			return nil, err
		}
	}
	if info == nil || info.Video() == nil {
		return nil, core.ErrNotAvailable
	}
	dec, cut, _ := s.relayPlan(input, *info)
	if dec.VideoCopy || !dec.EncodesVideo(*info) {
		return nil, core.ErrNotAvailable
	}
	if p.tl.tsOnly() {
		dec.Container = transcode.ContainerMPEGTS
	} else {
		dec.Container = transcode.ContainerFMP4
	}
	cut = min(cut, p.tl.targetDuration())
	if err := s.prepareRenewal(start, s.sessionGrant(input), input.sniffedManifestFor(p.raw), relaySourcePositions{video: p.ingest.position}); err != nil {
		return nil, err
	}
	relay := s.newRelayProducer(input, *info, relayCaps(input.caps), dec, cut)
	relay.tl, relay.ingest.tl = p.tl, p.tl
	relay.ingest.rebaseMedia = true
	if err := relay.start(start, *info, dec, cut, false, false); err != nil {
		return nil, err
	}
	relay.ingest.gapNext = true // the new encoder has its own timestamp origin
	p.tl.mu.Lock()
	p.tl.guardOutputDeadline = true
	p.tl.inputHealth = func() (UpstreamHealth, bool) { return s.inputHealth(input) }
	p.tl.producing = relay.producing.Load
	p.tl.mu.Unlock()
	accepted = true
	return relay, nil
}
