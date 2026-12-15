package sessions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type qualityTranscoder struct{ fakeMediaTranscoder }

func (*qualityTranscoder) ProactiveFallbackAvailable() bool { return true }

func TestAdaptiveVideoKeepsNegotiatedHEVCToneMap(t *testing.T) {
	b := &Broker{deps: BrokerDeps{Transcoder: profileTranscoder{}}}
	ps := &core.PlaySession{Info: core.MediaInfo{
		Container: "mp4",
		Streams: []core.StreamInfo{
			{Type: "video", Codec: "hevc", Width: 3840, Height: 2160, DolbyVision: true, DolbyVisionProfile: 8},
		},
	}}
	s := &brokerSession{
		public: frontend.Session{Protocol: "vela"},
		caps:   core.ClientCaps{VideoCodecs: []string{"h264", "hevc"}},
		opts:   core.DecideOptions{AudioStream: -1, SubtitleStream: -1},
	}
	d := core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", ToneMap: true, MaxHeight: 1080}
	if got := b.adaptiveVideoDecision(ps, s, d); got.VideoCodec != d.VideoCodec || !got.ToneMap || got.MaxHeight != d.MaxHeight {
		t.Fatalf("adaptive playback replaced the negotiated HEVC tone map: %+v", got)
	}
}

type toneMapQualityTranscoder struct {
	qualityTranscoder
	hevc             bool
	admit            func(core.MediaInfo, core.Decision) error
	admitReplacement func(core.MediaInfo, core.Decision, string) error
}

func (t *toneMapQualityTranscoder) QualitySupport() transcode.QualitySupport {
	return transcode.QualitySupport{ToneMap: true, HEVC: t.hevc}
}

func (t *toneMapQualityTranscoder) AdaptiveQualitySupport(core.MediaInfo, core.Decision) transcode.QualitySupport {
	return transcode.QualitySupport{ToneMap: true, HEVC: t.hevc}
}

func (t *toneMapQualityTranscoder) AdmitDecision(info core.MediaInfo, d core.Decision) error {
	if t.admit != nil {
		return t.admit(info, d)
	}
	return nil
}

func (t *toneMapQualityTranscoder) AdmitReplacementDecision(info core.MediaInfo, d core.Decision, replacing string) error {
	if t.admitReplacement != nil {
		return t.admitReplacement(info, d, replacing)
	}
	return t.AdmitDecision(info, d)
}

func TestQualityPolicyInvariants(t *testing.T) {
	info := core.MediaInfo{Container: "mp4", Duration: time.Hour, BitrateKbps: 15000, Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080}, {Index: 1, Type: "audio", Codec: "aac", BitrateKbps: 192}}}
	playback := &fakePlayback{sessions: map[string]*core.PlaySession{"source": {ID: "source", Info: info}}}
	b := &Broker{deps: BrokerDeps{Playback: playback, Transcoder: &qualityTranscoder{}, Now: time.Now, Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: k}, nil
	}}}
	s := &brokerSession{public: frontend.Session{Protocol: "vela", ViewerID: 1, Item: core.MovieKey(1)}, playID: "source", caps: core.ClientCaps{VideoCodecs: []string{"h264"}, MaxHeight: 720, MaxBitrateKbps: 2000}, opts: core.DecideOptions{DirectPlay: true, DirectStream: true}, decision: core.Decision{Kind: core.DecisionRemux, Container: "fmp4", VideoCopy: true, AudioCopy: true, AudioStream: 1}}
	viewer := &core.Viewer{ID: 1}
	rungs, err := b.qualityRungs(context.Background(), s, viewer)
	if err != nil || len(rungs) == 0 {
		t.Fatal(rungs, err)
	}
	for _, r := range rungs {
		if r.Height > 720 || r.Bandwidth > 2000000 {
			t.Fatal("session caps escaped", r)
		}
	}
	denied := false
	s.allowTranscoding = &denied
	if r, err := b.qualityRungs(context.Background(), s, viewer); err != nil || len(r) != 0 {
		t.Fatal("allowTranscode=false", r, err)
	}
	s.allowTranscoding = nil
	for _, protocol := range []frontend.Protocol{"plex", "jellyfin"} {
		s.public.Protocol = protocol
		if r, err := b.qualityRungs(context.Background(), s, viewer); err != nil || len(r) != 0 {
			t.Fatal("changed another surface", r, err)
		}
	}
	s.public.Protocol = "vela"
	s.live = true
	if r, err := b.qualityRungs(context.Background(), s, viewer); err != nil || len(r) != 0 {
		t.Fatal("file ladder on live", r, err)
	}
	if playback.prepares != 0 {
		t.Fatal("quality planning resolved a source")
	}
}

type qualityProfileTranscoder struct{ profileTranscoder }

func (qualityProfileTranscoder) ProactiveFallbackAvailable() bool { return true }

// TestQualityPlanDirectPlayReDecidesForHLSLadder locks the fix for a plain
// direct-play decision (reason "") re-deciding for the HLS ladder with real
// client capability profiles, for both catalogue titles and plugin items.
// Without re-deciding, empty VideoCodec/AudioCodec fail profileDeliveryAllowed
// and would drop the ladder or emit a broken Height-0 limitation.
func TestQualityPlanDirectPlayReDecidesForHLSLadder(t *testing.T) {
	info := core.MediaInfo{
		Container:   "mp4",
		Duration:    time.Hour,
		BitrateKbps: 15000,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, Profile: "high", Level: 41},
			{Index: 1, Type: "audio", Codec: "aac", Channels: 2, BitrateKbps: 192},
		},
	}
	caps := core.ClientCaps{
		Product:       "Vela",
		Platform:      "Web",
		Containers:    []string{"mp4"},
		HLSContainers: []string{"fmp4"},
		VideoCodecs:   []string{"h264"},
		AudioCodecs:   []string{"aac"},
		Profiles: &core.ClientCapabilityProfiles{
			DirectPlay: []core.ClientDirectPlayProfile{
				{MediaType: "video", Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}},
			},
			Transcoding: []core.ClientTranscodeProfile{
				{MediaType: "video", Delivery: "hls", Containers: []string{"fmp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}},
			},
		},
	}
	opts := core.DecideOptions{DirectPlay: true, DirectStream: true}
	viewer := &core.Viewer{ID: 1}

	for _, tc := range []struct {
		name string
		key  core.RatingKey
	}{
		{name: "catalogue", key: core.MovieKey(1)},
		{name: "plugin", key: core.PluginKey(42)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			playback := &fakePlayback{sessions: map[string]*core.PlaySession{"source": {ID: "source", Info: info}}}
			tx := qualityProfileTranscoder{}
			b := &Broker{deps: BrokerDeps{
				Playback:   playback,
				Transcoder: tx,
				Now:        time.Now,
				Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
					return &core.Title{Key: k, Type: core.TypeMovie}, nil
				},
			}}
			// Exercise BOTH a plain DirectPlay decision (reason "", empty output
			// codecs — as produced when direct-play profiles short-circuit) and
			// the real transcode.Decide DirectPlay output.
			plainDec := core.Decision{Kind: core.DecisionDirectPlay, VideoCopy: true, AudioCopy: true, Container: "mp4", AudioStream: 1}
			decidedDec := tx.Decide(info, caps, opts)
			if decidedDec.Kind != core.DecisionDirectPlay {
				t.Fatalf("unexpected initial decision: %+v", decidedDec)
			}

			for _, d := range []core.Decision{plainDec, decidedDec} {
				s := &brokerSession{
					public:   frontend.Session{Protocol: "vela", ViewerID: viewer.ID, Item: tc.key},
					playID:   "source",
					caps:     caps,
					opts:     opts,
					decision: d,
				}

				variants, limits, err := b.qualityPlan(context.Background(), s, viewer)
				if err != nil {
					t.Fatal(err)
				}
				if len(variants) == 0 {
					t.Fatalf("direct-play qualityPlan (reason=%q) yielded no variants; limits=%+v", d.Reason, limits)
				}
				for _, v := range variants {
					if v.Rung.Height <= 0 {
						t.Fatalf("direct-play qualityPlan returned a Height-0 rung: %+v", v)
					}
				}
				for _, l := range limits {
					if l.Height <= 0 {
						t.Fatalf("direct-play qualityPlan emitted a Height-0 limitation: %+v", l)
					}
				}
				if ok, container := b.hlsPlanOutput(playback.sessions["source"], frontend.PlanRequest{
					Viewer: viewer, Protocol: "vela", Item: tc.key, Caps: caps, Intent: frontend.PlayIntent{Options: opts},
				}, d); !ok || container != "fmp4" {
					t.Fatalf("hlsPlanOutput (reason=%q) = (%v, %q), want (true, fmp4)", d.Reason, ok, container)
				}
			}
			if playback.prepares != 0 {
				t.Fatal("quality planning resolved a source")
			}

			s := &brokerSession{
				public:   frontend.Session{Protocol: "vela", ViewerID: viewer.ID, Item: tc.key},
				playID:   "source",
				caps:     caps,
				opts:     opts,
				decision: plainDec,
			}

			// Denied cases must never emit a Height-0 limitation.
			denied := false
			s.allowTranscoding = &denied
			if v, l, err := b.qualityPlan(context.Background(), s, viewer); err != nil || len(v) != 0 || len(l) != 0 {
				t.Fatalf("allowTranscoding=false: got (%v, %v, %v), want empty with no height-0 limitation", v, l, err)
			}
			s.allowTranscoding = nil
			noHLS := caps
			noHLS.Profiles = &core.ClientCapabilityProfiles{
				DirectPlay: caps.Profiles.DirectPlay,
			}
			s.caps = noHLS
			if v, l, err := b.qualityPlan(context.Background(), s, viewer); err != nil || len(v) != 0 || len(l) != 0 {
				t.Fatalf("incompatible HLS profile: got (%v, %v, %v), want empty with no height-0 limitation", v, l, err)
			}
		})
	}
}

func TestAdaptiveQualityVariantsRespectsToneMapCeiling(t *testing.T) {
	info := core.MediaInfo{
		Container:   "mpegts",
		Duration:    time.Hour,
		BitrateKbps: 60000,
		Streams: []core.StreamInfo{
			{
				Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160,
				ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc",
			},
			{Index: 1, Type: "audio", Codec: "aac", Channels: 2, BitrateKbps: 192},
		},
	}
	b := &Broker{deps: BrokerDeps{Transcoder: &toneMapQualityTranscoder{}}}
	caps := core.ClientCaps{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, MaxHeight: 2160}
	dec := core.Decision{
		Kind:       core.DecisionTranscode,
		Container:  "fmp4",
		VideoCodec: "h264",
		MaxHeight:  1080,
		ToneMap:    true,
		AudioCodec: "aac",
	}
	s := &brokerSession{
		public:   frontend.Session{Protocol: "vela", ViewerID: 1, Item: core.MovieKey(1)},
		caps:     caps,
		opts:     core.DecideOptions{MaxHeight: 2160, DirectPlay: true, DirectStream: true},
		decision: dec,
	}
	variants, _ := b.qualityVariants(info, dec, s, caps, 0, adaptiveQuality)
	if len(variants) == 0 {
		t.Fatal("expected adaptive tone-map variants up to 1080p")
	}
	for _, v := range variants {
		if v.Rung.Height > 1080 {
			t.Fatalf("adaptive tone-map variant exceeded base decision ceiling: %+v", v.Rung)
		}
	}

	t.Run("video-copy HDR base drops 2160p SDR rung above ToneMapMaxHeight and prunes unadmitted tone-map rungs", func(t *testing.T) {
		hdrCaps := core.ClientCaps{
			VideoCodecs: []string{"h264", "hevc"},
			AudioCodecs: []string{"aac"},
			HDR10:       true,
			HDRFormats:  []string{"hdr10"},
		}
		copyDec := core.Decision{
			Kind:       core.DecisionRemux,
			Container:  "fmp4",
			VideoCopy:  true,
			VideoCodec: "hevc",
			MaxHeight:  2160,
			AudioCodec: "aac",
		}
		bHEVC := &Broker{deps: BrokerDeps{Transcoder: &toneMapQualityTranscoder{hevc: true}}}
		uncappedSess := &brokerSession{
			public:   frontend.Session{Protocol: "vela", ViewerID: 1, Item: core.MovieKey(1)},
			caps:     hdrCaps,
			opts:     core.DecideOptions{DirectPlay: true, DirectStream: true},
			decision: copyDec,
		}
		uncapped, _ := bHEVC.qualityVariants(info, copyDec, uncappedSess, hdrCaps, 0, fixedQuality)
		var had2160SDR bool
		for _, v := range uncapped {
			if v.Decision.ToneMap && v.Rung.Height == 2160 {
				had2160SDR = true
			}
		}
		if !had2160SDR {
			t.Fatal("precondition failed: uncapped HDR ladder should include 2160p SDR tone-map rung")
		}

		// With ToneMapMaxHeight=720, the 2160p tone-mapped SDR rung must be filtered out.
		sess := &brokerSession{
			public:   frontend.Session{Protocol: "vela", ViewerID: 1, Item: core.MovieKey(1)},
			caps:     hdrCaps,
			opts:     core.DecideOptions{ToneMapMaxHeight: 720, DirectPlay: true, DirectStream: true},
			decision: copyDec,
		}
		variants, _ := bHEVC.qualityVariants(info, copyDec, sess, hdrCaps, 0, fixedQuality)
		if len(variants) == 0 {
			t.Fatal("expected non-empty HDR quality variants")
		}
		for _, v := range variants {
			if v.Decision.ToneMap && v.Rung.Height > 720 {
				t.Fatalf("tone-mapped SDR variant escaped ToneMapMaxHeight=720: %+v", v.Rung)
			}
		}

		// When AdmitDecision rejects tone-mapped encodes, all tone-map variants are pruned.
		bReject := &Broker{deps: BrokerDeps{Transcoder: &toneMapQualityTranscoder{
			hevc: true,
			admit: func(_ core.MediaInfo, d core.Decision) error {
				if d.ToneMap {
					return &transcode.GraphError{Message: "tone-map unavailable"}
				}
				return nil
			},
		}}}
		pruned, _ := bReject.qualityVariants(info, dec, s, caps, 0, adaptiveQuality)
		for _, v := range pruned {
			if v.Decision.ToneMap {
				t.Fatalf("unadmitted tone-map variant was not pruned: %+v", v.Rung)
			}
		}
	})

	t.Run("fixed Vela qualities above tone-map capacity are withheld with encoder_tonemap_capacity and credit active session", func(t *testing.T) {
		scopeDV := core.MediaInfo{
			Container:   "mkv",
			Duration:    time.Hour,
			BitrateKbps: 60000,
			Streams: []core.StreamInfo{
				{
					Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 1600,
					DolbyVision: true, DolbyVisionProfile: 8,
					ColorTransfer: "smpte2084", ColorPrimaries: "bt2020", ColorSpace: "bt2020nc",
				},
				{Index: 1, Type: "audio", Codec: "aac", Channels: 2, BitrateKbps: 192},
			},
		}
		sdrCaps := core.ClientCaps{
			VideoCodecs:   []string{"hevc", "h264"},
			AudioCodecs:   []string{"aac"},
			HLSContainers: []string{"fmp4"},
			ExplicitNoHDR: true,
		}
		autoDec := core.Decision{
			Kind:       core.DecisionTranscode,
			Container:  "fmp4",
			VideoCodec: "hevc",
			MaxHeight:  532,
			ToneMap:    true,
			AudioCodec: "aac",
			ReasonCode: transcode.ReasonEncoderToneMapCapacity,
		}
		tx := &toneMapQualityTranscoder{
			hevc: true,
			admitReplacement: func(_ core.MediaInfo, d core.Decision, replacing string) error {
				if !d.ToneMap {
					return nil
				}
				if d.MaxHeight > 720 {
					return &transcode.GraphError{Message: "above tone-map capacity", Code: transcode.ReasonEncoderToneMapCapacity}
				}
				if replacing != "active-sess" {
					return transcode.ErrVAAPIToneCapacity
				}
				return nil
			},
		}
		playback := &fakePlayback{sessions: map[string]*core.PlaySession{"source": {ID: "source", Info: scopeDV}}}
		viewer := &core.Viewer{ID: 1}
		dev := core.Device{ID: "gtv-1"}
		bCap := &Broker{
			deps: BrokerDeps{
				Playback:     playback,
				Transcoder:   tx,
				Now:          time.Now,
				ActiveViewer: func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil },
				Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
					return &core.Title{Key: k, Type: core.TypeMovie}, nil
				},
			},
			sessions: map[string]*brokerSession{},
		}
		active := &brokerSession{
			public:   frontend.Session{ID: "active-sess", Protocol: "vela", ViewerID: viewer.ID, Device: dev, Item: core.MovieKey(1)},
			playID:   "source",
			caps:     sdrCaps,
			opts:     core.DecideOptions{DirectPlay: true, DirectStream: true},
			decision: autoDec,
		}
		bCap.sessions[active.public.ID] = active

		variants, limits, err := bCap.qualityPlan(context.Background(), active, viewer)
		if err != nil {
			t.Fatal(err)
		}
		if len(variants) == 0 {
			t.Fatalf("expected 720p and below variants to remain available, limits=%+v", limits)
		}
		for _, v := range variants {
			if v.StepHeight > 720 || v.Rung.ID == "2160p24000k-hevc-sdr" {
				t.Fatalf("variant above tone-map capacity remained offered: %+v", v.Rung)
			}
		}
		var saw2160, saw1080 bool
		for _, l := range limits {
			if l.Reason == transcode.ReasonEncoderToneMapCapacity {
				saw2160 = saw2160 || l.Height == 2160
				saw1080 = saw1080 || l.Height == 1080
			}
		}
		if !saw2160 || !saw1080 {
			t.Fatalf("expected 2160p and 1080p encoder_tonemap_capacity limitations, got %+v", limits)
		}
		access := frontend.SessionAccess{Viewer: viewer, Device: dev, Protocol: "vela"}
		if _, _, err := bCap.PrepareQuality(context.Background(), access, active.public.ID, "2160p24000k-hevc-sdr", 0); !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("PrepareQuality(2160p24000k-hevc-sdr) = %v, want ErrNotAvailable", err)
		}

		// Another session contended by active-sess's slot gets encoder_tonemap_capacity on 720p too.
		other := &brokerSession{
			public:   frontend.Session{ID: "other-sess", Protocol: "vela", ViewerID: viewer.ID, Device: dev, Item: core.MovieKey(1)},
			playID:   "source",
			caps:     sdrCaps,
			opts:     core.DecideOptions{DirectPlay: true, DirectStream: true},
			decision: autoDec,
		}
		_, otherLimits, err := bCap.qualityPlan(context.Background(), other, viewer)
		if err != nil {
			t.Fatal(err)
		}
		var saw720Contended bool
		for _, l := range otherLimits {
			if l.Height == 720 && l.Reason == transcode.ReasonEncoderToneMapCapacity {
				saw720Contended = true
			}
		}
		if !saw720Contended {
			t.Fatalf("expected contended 720p limitation with encoder_tonemap_capacity, got %+v", otherLimits)
		}
	})
}

func TestVelaKeepsLocalAndroidTVCopy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protocol frontend.Protocol
		platform string
		remote   bool
		maxKbps  int
		copy     bool
		want     bool
	}{
		{"local Android TV", "vela", "androidtv", false, 0, true, true},
		{"remote Android TV", "vela", "androidtv", true, 0, true, false},
		{"capped Android TV", "vela", "androidtv", false, 7000, true, false},
		{"re-encoded Android TV", "vela", "androidtv", false, 0, false, false},
		{"Android phone", "vela", "android", false, 0, true, false},
		{"Apple TV", "vela", "tvos", false, 0, true, false},
		{"Jellyfin Android TV", "jellyfin", "androidtv", false, 0, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &brokerSession{
				public: frontend.Session{Protocol: tc.protocol, Device: core.Device{Platform: tc.platform}},
				caps:   core.ClientCaps{HDR10: true, Remote: tc.remote},
			}
			d := core.Decision{VideoCopy: tc.copy}
			if got := prefersVelaLocalCopy(s, d, tc.maxKbps); got != tc.want {
				t.Fatalf("prefer copy = %v, want %v", got, tc.want)
			}
		})
	}
}
