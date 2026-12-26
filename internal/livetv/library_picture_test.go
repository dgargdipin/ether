package livetv

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Every limit gets the best shared picture under it. Limits that shared the
// ordinary full picture share a better one too, lowered to them.
func TestLibraryLadderSharesPicturesUnderEveryLimit(t *testing.T) {
	software := libraryPicture{height: 720, kbps: 3000}
	hardware := libraryPicture{hardware: true, height: 1080, kbps: 6000}
	better := libraryPicture{height: 1080, kbps: 8000, upgraded: true}
	small := libraryPicture{height: 720, kbps: 5000, upgraded: true}
	for _, tc := range []struct {
		name               string
		p                  libraryPicture
		maxHeight, maxKbps int
		height, kbps       int
	}{
		{"software", software, 0, 0, 720, 3000}, {"software", software, 0, 3000, 720, 3000}, {"software", software, 0, 2500, 720, 2000},
		{"software", software, 0, 2000, 720, 2000}, {"software", software, 480, 0, 480, 1000},
		{"hardware", hardware, 0, 0, 1080, 6000}, {"hardware", hardware, 0, 5000, 720, 5000}, {"hardware", hardware, 720, 0, 720, 5000},
		{"hardware", hardware, 0, 3500, 720, 3000}, {"hardware", hardware, 0, 1500, 480, 1000}, {"hardware", hardware, 0, 700, 480, 500}, {"hardware", hardware, 0, 300, 480, 300},
		{"better", better, 0, 0, 1080, 8000}, {"better", better, 0, 6000, 1080, 8000}, {"better", better, 0, 5000, 1080, 8000}, {"better", better, 0, 3000, 720, 3000}, {"better", better, 0, 2500, 720, 2000}, {"better", better, 720, 0, 720, 5000},
		{"better 720p", small, 0, 0, 720, 5000}, {"better 720p", small, 0, 4000, 720, 5000}, {"better 720p", small, 720, 3000, 720, 5000}, {"better 720p", small, 0, 2500, 720, 2000},
	} {
		got := tc.p.ladder().step(core.ClientCaps{MaxHeight: tc.maxHeight, MaxBitrateKbps: tc.maxKbps})
		if got.height != tc.height || got.kbps != tc.kbps {
			t.Errorf("%s limited to %d/%d: %dp %d kbps, want %dp %d", tc.name, tc.maxHeight, tc.maxKbps, got.height, got.kbps, tc.height, tc.kbps)
		}
	}
}

type pictureTranscoder struct {
	fakeContinuousTranscoder
	hw       core.HWAccel
	cores    float64 // CPU allowance
	measured *transcode.ChannelCapability
	full     bool // on-demand playback holds the processor
	reserved atomic.Int32
}

func (p *pictureTranscoder) HWAccel() core.HWAccel { return p.hw }
func (p *pictureTranscoder) ContinuousBudget() (float64, bool) {
	return p.cores * .6, p.hw.Name != "none"
}
func (p *pictureTranscoder) ChannelCapability() (transcode.ChannelCapability, bool) {
	if p.measured == nil {
		return transcode.ChannelCapability{}, false
	}
	return *p.measured, true
}
func (p *pictureTranscoder) ReserveChannelWork(transcode.ChannelWork) (*transcode.ChannelGrant, error) {
	if p.full {
		return nil, transcode.ErrNoChannelCapacity
	}
	p.reserved.Add(1)
	return &transcode.ChannelGrant{}, nil
}

func measuredAt(small, full float64) *transcode.ChannelCapability {
	return &transcode.ChannelCapability{UHD: 1, Cores: 4, Tiers: []transcode.ChannelTier{{Codec: "h264", Height: 720, Speed: small, Cores: 1}, {Codec: "h264", Height: 1080, Speed: full, Cores: 2}}}
}

func TestNewLibraryPicture(t *testing.T) {
	software := core.HWAccel{Name: "none"}
	nvenc := core.HWAccel{Name: transcode.AccelNVENC, Encoders: []string{"h264_nvenc"}}
	decodeOnly := core.HWAccel{Name: transcode.AccelVAAPI, Encoders: []string{"hevc_vaapi"}}
	untested := pictureReason(core.ChannelPictureUntested, 0)
	for _, tc := range []struct {
		name         string
		hw           core.HWAccel
		cores        float64
		measured     *transcode.ChannelCapability
		full         bool // nothing can be reserved
		height, kbps int
		reason       string
	}{
		{"six cores, not measured", software, 6, nil, false, 720, 3000, pictureOnProcessor},
		{"two cores, not measured", software, 2, nil, false, 720, 3000, pictureOnProcessor},
		{"fast six cores", software, 6, measuredAt(20, 9.1), false, 1080, 8000, pictureReason(core.ChannelPictureProcessor, 0)},
		{"six cores, 40 times too low", software, 6, measuredAt(.5, 9.1/40), false, 720, 3000, pictureOnProcessor},
		{"two cores, 40 times too low", software, 2, measuredAt(.05, .6/40), false, 720, 3000, pictureOnProcessor},
		{"old four cores", software, 4, measuredAt(2, 1.1), false, 720, 5000, "This server can make 1080p at 1.1x speed."},
		{"very old four cores", software, 4, measuredAt(1.2, .9), false, 720, 3000, "This server can make 1080p at 0.9x speed."},
		{"processor taken by other work", software, 16, measuredAt(20, 9), true, 720, 3000, pictureOtherChannels},
		{"hardware, not measured", nvenc, 4, nil, false, 1080, 6000, untested},
		{"hardware", nvenc, 4, measuredAt(12, 9), false, 1080, 8000, pictureReason(core.ChannelPictureGraphics, 0)},
		{"hardware, 40 times too low", nvenc, 4, measuredAt(.3, 9.0/40), false, 1080, 6000, untested},
		{"hardware taken", nvenc, 4, measuredAt(12, 9), true, 1080, 6000, untested},
		{"hardware without an H.264 encoder", decodeOnly, 64, nil, false, 1080, 6000, pictureNoVideoEncoder},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.measured != nil {
				tc.measured.Cores = tc.cores
				for i := range tc.measured.Tiers {
					tc.measured.Tiers[i].Backend = tc.hw.Name
				}
			}
			s := testService(t, Options{Transcoder: &pictureTranscoder{hw: tc.hw, cores: tc.cores, measured: tc.measured, full: tc.full}})
			p := s.newLibraryPicture(true, false)
			if floor, kbps := baselineFull(p.hardware); p.height < floor || p.kbps < kbps {
				t.Fatalf("below the baseline: %dp %d kbps", p.height, p.kbps)
			}
			if p.height != tc.height || p.kbps != tc.kbps || p.reason != tc.reason {
				t.Fatalf("picture = %dp %d kbps %q, want %dp %d kbps %q", p.height, p.kbps, p.reason, tc.height, tc.kbps, tc.reason)
			}
			if p.upgraded != (p.grant != nil) {
				t.Fatalf("upgraded=%v without a matching reservation", p.upgraded)
			}
			if off := s.newLibraryPicture(false, false); off.upgraded || off.grant != nil {
				t.Fatalf("upgrades off gave %+v", off)
			}
		})
	}
}

type limitedTranscoder struct {
	*pictureTranscoder
	limit int
}

func (t limitedTranscoder) VideoEncoderLimit() int { return t.limit }

// A fast processor makes 1080p only where an encoder more leaves room for movies.
func TestProcessorPictureFollowsTheEncoderLimit(t *testing.T) {
	for limit, height := range map[int]int{0: 1080, 1: 720, 2: 720, 3: 720, 4: 1080} {
		s := testService(t, Options{Transcoder: limitedTranscoder{&pictureTranscoder{hw: core.HWAccel{Name: "none"}, cores: 16, measured: measuredAt(20, 9)}, limit}})
		if p := s.newLibraryPicture(true, false); p.height != height || !p.upgraded {
			t.Errorf("limit %d: %+v, want %dp", limit, p, height)
		}
	}
}

// The source limit is the baseline's even when the working picture is larger.
func TestUpgradedPictureKeepsTheBaselineSourceLimit(t *testing.T) {
	p := &scheduleBroadcastPlanner{sourceKbps: 3000, format: transcode.RawFormat{Width: 1920, Height: 1080}}
	if caps := p.programmeCaps(); caps.BroadcastBitrateKbps != 3000 || caps.MaxBitrateKbps != 3000 {
		t.Fatalf("source limit = %d/%d kbps, want 3000", caps.BroadcastBitrateKbps, caps.MaxBitrateKbps)
	}
}

func TestChannelPictureReportsWhatIsSent(t *testing.T) {
	s := testService(t, Options{})
	b := &broadcast{ctx: context.Background(), format: transcode.RawFormat{Width: 1920, Height: 1080},
		picture: libraryPicture{height: 1080, kbps: 6000, limit: core.ChannelPictureUntested, reason: "full"},
		renditions: map[string]*broadcastRendition{
			"full": {height: 1080, encoder: publishedEncoder{height: 1080, kbps: 5800}}, "small": {height: 480, viewers: 1, encoder: publishedEncoder{height: 480, kbps: 1400}}}}
	s.broadcasts.outputs = map[broadcastKey]*broadcast{{channelID: "c"}: b}
	defer func() { s.broadcasts.outputs = nil }()
	if got, ok := s.ChannelPicture("c"); !ok || got.Height != 480 || got.BitrateKbps != 1400 || got.Limit != core.ChannelPictureViewer {
		t.Fatalf("limited viewer: %+v %v", got, ok)
	}
	b.renditions["full"].viewers = 1
	if got, ok := s.ChannelPicture("c"); !ok || got.Height != 1080 || got.BitrateKbps != 5800 || got.Reason != "full" {
		t.Fatalf("full viewer: %+v %v", got, ok)
	}
	if _, ok := s.ChannelPicture("other"); ok {
		t.Fatal("reported a channel that is not running")
	}
}

type publishedEncoder struct {
	transcode.ContinuousEncoder
	height, kbps int
}

func (e publishedEncoder) Segments() transcode.SegmentIndex {
	return publishedIndex{height: e.height, kbps: e.kbps}
}

type publishedIndex struct {
	transcode.SegmentIndex
	height, kbps int
}

func (i publishedIndex) PublishedKbps() int              { return i.kbps }
func (i publishedIndex) Format() (string, int, int, int) { return "", 0, i.height, 0 }

func TestEveryPictureLimitHasAReason(t *testing.T) {
	for _, limit := range []core.ChannelPictureLimit{
		core.ChannelPictureUnlimited, core.ChannelPictureProcessor, core.ChannelPictureGraphics,
		core.ChannelPictureUntested, core.ChannelPictureMemory, core.ChannelPictureSource,
		core.ChannelPictureViewer, core.ChannelPictureBusy, core.ChannelPictureNextStart,
	} {
		if pictureReason(limit, 1080) == "" {
			t.Errorf("limit %q has no reason", limit)
		}
	}
}

// A re-detected graphics card between choosing the picture and starting the
// output must not widen the source limit.
func TestPictureKeepsTheHostItStartedOn(t *testing.T) {
	tc := &pictureTranscoder{hw: core.HWAccel{Name: "none"}, cores: 8}
	s := testService(t, Options{Transcoder: tc})
	p := s.newLibraryPicture(false, false)
	tc.hw = core.HWAccel{Name: transcode.AccelNVENC, Encoders: []string{"h264_nvenc"}}
	if _, kbps := baselineFull(p.hardware); kbps != 3000 {
		t.Fatalf("source limit after a new detection = %d, want 3000", kbps)
	}
	if got := p.ladder().step(core.ClientCaps{}); got.height != 720 || got.kbps != 3000 {
		t.Fatalf("picture after a new detection = %+v", got)
	}
}

func TestChannelPictureCoversEveryOutput(t *testing.T) {
	s := testService(t, Options{})
	output := func(published int) *broadcast {
		return &broadcast{ctx: context.Background(), format: transcode.RawFormat{Width: 1280, Height: 720},
			picture:    libraryPicture{height: 720, kbps: 3000, limit: core.ChannelPictureProcessor, reason: "processor"},
			renditions: map[string]*broadcastRendition{"r": {height: 720, viewers: 1, encoder: publishedEncoder{height: published, kbps: 2900}}}}
	}
	defer func() { s.broadcasts.outputs = nil }()
	s.broadcasts.outputs = map[broadcastKey]*broadcast{{channelID: "personal", viewerID: 7}: output(720), {channelID: "recovery", recoveryID: "x"}: output(720)}
	for _, id := range []string{"personal", "recovery"} {
		if got, ok := s.ChannelPicture(id); !ok || got.Height != 720 || got.BitrateKbps != 2900 {
			t.Fatalf("%s: %+v %v", id, got, ok)
		}
	}
	s.broadcasts.outputs = map[broadcastKey]*broadcast{{channelID: "enhanced"}: output(1440)}
	if got, _ := s.ChannelPicture("enhanced"); got.Height != 1440 || got.Reason != "processor" {
		t.Fatalf("enhanced output: %+v, want the published 1440p", got)
	}
}

func TestChannelPictureSkipsDepartedPersonalOutput(t *testing.T) {
	s := testService(t, Options{})
	departed := &broadcast{
		picture: libraryPicture{height: 1080, limit: core.ChannelPictureUntested, reason: "full"},
		renditions: map[string]*broadcastRendition{
			"full": {height: 1080, encoder: publishedEncoder{height: 1080, kbps: 5800}},
		},
	}
	small := &broadcastRendition{height: 480, viewers: 1, encoder: publishedEncoder{height: 480, kbps: 1400}}
	active := &broadcast{
		picture:    libraryPicture{height: 1080},
		renditions: map[string]*broadcastRendition{"small": small},
	}
	s.broadcasts.outputs = map[broadcastKey]*broadcast{
		{channelID: "personal", viewerID: 7}: departed,
		{channelID: "personal", viewerID: 8}: active,
	}
	defer func() { s.broadcasts.outputs = nil }()
	if got, ok := s.ChannelPicture("personal"); !ok || got.Height != 480 || got.BitrateKbps != 1400 || got.Limit != core.ChannelPictureViewer {
		t.Fatalf("active picture: %+v %v", got, ok)
	}
	active.mu.Lock()
	small.viewers = 0
	active.mu.Unlock()
	if got, ok := s.ChannelPicture("personal"); ok || got.Height != 0 {
		t.Fatalf("idle picture: %+v %v", got, ok)
	}
}

type noGraphicsTranscoder struct{ pictureTranscoder }

func (*noGraphicsTranscoder) NoGraphicsFound() bool { return true }

func TestProcessorReasonMentionsAMissingCardOnlyWhenKnown(t *testing.T) {
	if p := testService(t, Options{Transcoder: &pictureTranscoder{hw: core.HWAccel{Name: "none"}, cores: 4}}).newLibraryPicture(false, false); p.reason != pictureOnProcessor {
		t.Fatalf("reason = %q", p.reason)
	}
	if p := testService(t, Options{Transcoder: &noGraphicsTranscoder{pictureTranscoder{hw: core.HWAccel{Name: "none"}, cores: 4}}}).newLibraryPicture(false, false); p.reason != pictureNoGraphics {
		t.Fatalf("reason without a card = %q", p.reason)
	}
}

func TestSoftware1080pNeedsItsReservation(t *testing.T) {
	tc := &pictureTranscoder{hw: core.HWAccel{Name: "none"}, cores: 16, measured: measuredAt(5, 2.5), full: true}
	if p := testService(t, Options{Transcoder: tc}).newLibraryPicture(true, false); p.height != 720 || p.grant != nil {
		t.Fatalf("picture without a reservation = %+v", p)
	}
}
