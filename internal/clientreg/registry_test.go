package clientreg

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestRegistryVersionAndFallback(t *testing.T) {
	if Version() != 1 {
		t.Fatal(Version())
	}
	unknown := Policy(Identity{Product: "Totally Unknown"}, nil)
	if unknown.Family != "generic" || len(unknown.Subtitles) == 0 {
		t.Fatalf("%+v", unknown)
	}
	play := Playback(Identity{Product: "Totally Unknown"}, nil)
	if play.ID != "generic" || play.MaxHeight != 1080 || play.HDR10 || play.DolbyVision || !slices.Equal(play.Video, []string{"h264"}) {
		t.Fatalf("%+v", play)
	}
}

func TestSiloWebOSProfileAndPolicy(t *testing.T) {
	id := Identity{Product: "silo-webos-native", Platform: "webOS", DeviceName: "LG webOS"}
	pol := Policy(id, nil)
	if pol.ID != "silo-webos" || pol.Class != "tv" || pol.Family != "LG webOS" || !slices.Equal(pol.DolbyVisionProfiles, []int{5, 7, 8}) {
		t.Fatalf("policy = %+v", pol)
	}
	play := Playback(id, nil)
	if play.ID != "silo-webos" || play.Class != "tv" || !play.HDR10 || !play.DolbyVision || play.MaxHeight != 2160 {
		t.Fatalf("playback = %+v", play)
	}
	if !HasQuirk(id, "native-player-dynamic-range") {
		t.Fatalf("silo-webos-native missing native-player-dynamic-range quirk")
	}
	for _, codec := range []string{"aac", "ac3", "eac3", "truehd", "dts", "dtshd"} {
		if !slices.Contains(play.Audio, codec) {
			t.Fatalf("playback audio %v missing %q", play.Audio, codec)
		}
	}
}

func TestAppOverridesAreScoped(t *testing.T) {
	phone := Identity{Product: "  plex for android (mobile) ", Platform: "Android", Device: "Pixel"}
	tv := Identity{Product: "Plex for Android (TV)", Platform: "Android", Device: "Android TV"}
	edit := core.ClientCapabilityOverride{Product: "Plex for Android (Mobile)", MaxHeight: 2160}
	if !Playback(phone, []core.ClientCapabilityOverride{edit}).HeightLocked || Playback(tv, []core.ClientCapabilityOverride{edit}).HeightLocked {
		t.Fatal("phone edit crossed app boundary")
	}
	kodi := Identity{Product: "PM4K", Device: "Kodi"}
	htpc := Identity{Product: "Plex HTPC", Platform: "Windows", Device: "HTPC"}
	for _, o := range []core.ClientCapabilityOverride{{Product: "Plex HTPC", MaxHeight: 720}, {ID: "htpc", MaxHeight: 720}} {
		if !Playback(htpc, []core.ClientCapabilityOverride{o}).HeightLocked || Playback(kodi, []core.ClientCapabilityOverride{o}).HeightLocked {
			t.Fatal("HTPC edit crossed into PM4K")
		}
	}
	if !Playback(kodi, []core.ClientCapabilityOverride{{Product: "PM4K", MaxHeight: 720}}).HeightLocked || Playback(htpc, []core.ClientCapabilityOverride{{Product: "PM4K", MaxHeight: 720}}).HeightLocked {
		t.Fatal("PM4K edit crossed into HTPC")
	}
	vidhub := Identity{Product: "VidHub", Platform: "iPadOS"}
	legacy := []core.ClientCapabilityOverride{{ID: "vidhub", MaxHeight: 720}}
	if Playback(vidhub, nil).ID == "vidhub" || !Playback(vidhub, legacy).HeightLocked || Playback(phone, legacy).HeightLocked {
		t.Fatal("VidHub selector did not remain available independently of playback defaults")
	}
}

func TestPolicyMatchesHistoricalFamilies(t *testing.T) {
	text := []string{"srt", "subrip", "webvtt", "vtt", "ass", "ssa"}
	image := append(append([]string{}, text...), "pgs", "hdmv_pgs_subtitle", "vobsub", "dvd_subtitle")
	genericNote := "Text is served separately; image subtitles require explicit client support."
	appleNote := "Dolby Vision profile 7 uses a compatible HDR base layer; TrueHD requires an audio transcode unless declared supported."
	browserNote := "Browser codec declarations govern playback; text subtitles remain sidecars."
	cases := []struct {
		name          string
		id            Identity
		family, notes string
		dv            []int
		subs          []string
	}{
		{"apple tv", Identity{Product: "Apple TV"}, "Apple TV", appleNote, []int{5, 8}, text},
		{"tvos infuse", Identity{Product: "Infuse", Platform: "tvOS"}, "Apple TV", appleNote, []int{5, 8}, text},
		{"appletv infuse-direct", Identity{Product: "Infuse-Direct", Device: "AppleTV"}, "Apple TV", appleNote, []int{5, 8}, text},
		{"ios", Identity{Product: "iOS"}, "iOS", genericNote, []int{5, 8}, text},
		{"ipados", Identity{Platform: "iPadOS"}, "iOS", genericNote, []int{5, 8}, text},
		{"plex web", Identity{Product: "Plex Web Chrome"}, "Plex Web", browserNote, nil, text},
		{"safari", Identity{Product: "Safari"}, "Plex Web", browserNote, nil, text},
		{"shield", Identity{Product: "NVIDIA Shield"}, "Android TV (Shield)", genericNote, []int{5, 8}, image},
		{"android tv", Identity{Product: "Android TV"}, "Android / Google TV", genericNote, nil, text},
		{"google tv", Identity{Product: "Google TV"}, "Android / Google TV", genericNote, nil, text},
		{"fire tv", Identity{Product: "Fire TV"}, "Fire TV", genericNote, nil, text},
		{"roku", Identity{Product: "Roku"}, "Roku", genericNote, nil, text},
		{"webos", Identity{Product: "LG webOS"}, "LG webOS", genericNote, nil, text},
		{"tizen", Identity{Product: "Samsung Tizen"}, "Samsung Tizen", genericNote, nil, text},
		{"xbox", Identity{Product: "Xbox"}, "Console", genericNote, nil, text},
		{"playstation", Identity{Product: "PlayStation"}, "Console", genericNote, nil, text},
		{"htpc", Identity{Product: "HTPC"}, "HTPC", genericNote, []int{5, 7, 8}, image},
		{"kodi", Identity{Product: "Kodi"}, "HTPC", genericNote, []int{5, 7, 8}, image},
		{"infuse", Identity{Product: "Infuse"}, "HTPC", genericNote, []int{5, 7, 8}, image},
		{"plezy", Identity{Product: "Plezy"}, "HTPC", genericNote, []int{5, 7, 8}, image},
		{"vlc", Identity{Product: "VLC"}, "HTPC", genericNote, []int{5, 7, 8}, image},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Policy(tc.id, nil)
			if got.Family != tc.family || got.Notes != tc.notes || !slices.Equal(got.DolbyVisionProfiles, tc.dv) || !slices.Equal(got.Subtitles, tc.subs) {
				t.Fatalf("%+v", got)
			}
		})
	}
}

func TestPlaybackMatchesHistoricalProducts(t *testing.T) {
	cases := []struct {
		product, platform, device, model string
		hevc, hdr, dv                    bool
		height                           int
		mkv                              bool
	}{
		{"Plex for Apple TV", "tvOS", "Apple TV", "", true, true, true, 2160, true},
		{"Plex for iOS", "iOS", "iPhone", "", true, true, true, 2160, true},
		{"Plex Web", "Chrome", "OSX", "", true, false, false, 2160, true},
		{"Plex Web", "Edge", "Windows", "", true, false, false, 2160, true},
		{"Plex Web", "Safari", "OSX", "", true, true, false, 2160, false},
		{"Plex Web", "Firefox", "Windows", "", false, false, false, 2160, true},
		{"Plex Web", "Linux", "standalone", "", false, false, false, 2160, true},
		{"Plex Web", "Opera", "Windows", "", true, false, false, 2160, true},
		{"Plex for Linux", "Linux", "standalone", "", true, true, false, 2160, true},
		{"PLEX FOR LINUX", "linux", "standalone", "", true, true, false, 2160, true},
		{"Plex for Windows", "Windows", "standalone", "", true, true, false, 2160, true},
		{"Plex for Mac", "macOS", "standalone", "", true, true, false, 2160, true},
		{"Plex Desktop", "Linux", "standalone", "", true, true, false, 2160, true},
		{"Plezy", "Linux", "Linux", "", true, true, false, 2160, true},
		{"Plezy", "Generic", "Linux", "", true, true, false, 2160, true},
		{"Plezy", "tvOS", "Apple TV", "", true, true, true, 2160, true},
		{"Plezy", "iOS", "iPhone", "", true, true, true, 2160, true},
		{"Plezy", "Android", "Pixel 8", "", true, false, false, 1080, true},
		{"Plezy", "Android", "Android", "", true, false, false, 1080, true},
		{"Plezy", "Android", "SHIELD Android TV", "", true, true, false, 2160, true},
		{"VLC", "Linux", "standalone", "", true, true, false, 2160, true},
		{"Plex for Android (TV)", "Android", "SHIELD Android TV", "", true, true, false, 2160, true},
		{"Plex for Android (Mobile)", "Android", "Pixel 8", "", true, false, false, 1080, true},
		{"Plex for Android", "Android", "AFTKA", "AFTKA", true, true, false, 2160, true},
		{"Plex for Android", "Android", "Living Room", "AFTKRT", true, true, false, 2160, true},
		{"Plex for Android", "Android", "AFTSS", "AFTSS", true, false, false, 1080, true},
		{"Plezy", "Android", "AFTR", "", true, true, false, 2160, true},
		{"Plezy", "Android", "AFTGAZL", "", true, true, false, 2160, true},
		{"Plezy", "Android", "AFTKM", "", true, true, false, 2160, true},
		{"Plezy", "Android", "AFTMA08C15", "", true, true, false, 2160, true},
		{"Plex for Android (TV)", "Android", "AFTR", "AFTR", true, true, false, 2160, true},
		{"Plex for Roku", "Roku", "Roku Ultra", "", true, true, false, 2160, true},
		{"Infuse", "tvOS", "Apple TV", "", true, true, true, 2160, true},
		{"Infuse-Direct", "", "AppleTV", "", true, true, true, 2160, true},
		{"Infuse", "", "", "", true, true, false, 2160, true},
		{"Swiftfin tvOS", "", "", "", true, true, true, 2160, true},
		{"Swiftfin", "tvOS", "Apple TV", "", true, true, true, 2160, true},
		{"Fire TV", "", "", "", true, true, false, 2160, true},
		{"Something", "Opera", "", "", false, false, false, 1080, false},
		{"Something", "Chrome", "", "", true, false, false, 2160, true},
		{"Unknown Thing", "", "", "", false, false, false, 1080, false},
		{"Unknown Thing", "Linux", "standalone", "", false, false, false, 1080, false},
	}
	for _, tc := range cases {
		t.Run(tc.product+"/"+tc.platform+"/"+tc.device, func(t *testing.T) {
			got := Playback(Identity{Product: tc.product, Platform: tc.platform, Device: tc.device, Model: tc.model}, nil)
			hevc := slices.Contains(got.Video, "hevc")
			mkv := slices.Contains(got.Containers, "mkv")
			if hevc != tc.hevc || got.HDR10 != tc.hdr || got.DolbyVision != tc.dv || got.MaxHeight != tc.height || mkv != tc.mkv || !slices.Contains(got.Video, "h264") || !slices.Contains(got.Audio, "aac") {
				t.Fatalf("%+v", got)
			}
		})
	}
}

// Fire TVs are told apart by model code. Plezy sends Platform Android and the
// bare code (AFTR), so a Cube must not fall back to the phone preset, and a
// Fire TV without an AV1 decoder must not be offered AV1 by any app.
func TestFireTVModelsDecideAV1(t *testing.T) {
	cases := []struct {
		product, platform, device string
		av1                       bool
	}{
		{"Plezy", "Android", "AFTR", false},
		{"Plex for Android (TV)", "Android", "AFTR", false},
		{"Plex for Android (TV)", "Android", "AFTA", false},
		{"Plex for Android (TV)", "Android", "AFTN", false},
		{"Plex for Android (TV)", "Android", "AFTSS", false},
		{"Plex for Android (TV)", "Android", "AFTSSS", false},
		{"Plex for Android (TV)", "Android", "AFTS", false},
		{"Plezy", "Android", "AFTMM", false},
		{"Plezy", "Android", "AFTGAZL", true},
		{"Plezy", "Android", "AFTKM", true},
		{"Plezy", "Android", "AFTMA08C15", true},
		{"Plex for Android", "Android", "AFTKA", true},
		{"Plex for Android", "Android", "AFTKRT", true},
		{"Plex for Android", "Android", "AFTKM", true},
		{"Plex for Android", "Android", "AFTMA08C15", true},
		{"Plex for Fire TV", "Generic", "AFTKRT", true},
		{"Plex Web", "Android", "AFTGAZL", false},
		{"Plex Web", "Safari", "AFTKRT", false},
		{"Plex Web", "", "AFTKM", false},
		{"Plex for Android (TV)", "Android", "SHIELD Android TV", false},
		{"Plex for Android (TV)", "Android", "Chromecast with Google TV (4K)", false},
		{"Plex for Android (TV)", "Android", "Google TV", true},
	}
	for _, tc := range cases {
		got := Playback(Identity{Product: tc.product, Platform: tc.platform, Device: tc.device}, nil)
		if slices.Contains(got.Video, "av1") != tc.av1 {
			t.Errorf("%s (%s) on %s: video %v, want av1=%v", tc.product, tc.platform, tc.device, got.Video, tc.av1)
		}
	}
}

func TestInfuseAndAppleTVExcludeAV1ByDefault(t *testing.T) {
	for _, id := range []Identity{
		{Product: "Infuse-Direct", Device: "AppleTV"},
		{Product: "Infuse", Platform: "tvOS", Device: "Apple TV"},
		{Product: "Infuse"},
		{Product: "Swiftfin", Platform: "tvOS"},
		{Product: "Swiftfin tvOS"},
	} {
		got := Playback(id, nil)
		if slices.Contains(got.Video, "av1") {
			t.Fatalf("%+v unexpectedly includes av1: %v", id, got.Video)
		}
		if !slices.Contains(got.Video, "h264") || !slices.Contains(got.Video, "hevc") {
			t.Fatalf("%+v missing h264/hevc: %v", id, got.Video)
		}
	}
}

func TestOverrideChangesPlaybackAndLeavesDeclaredProfiles(t *testing.T) {
	id := Identity{Product: "Plex for Apple TV", Platform: "tvOS", Device: "Apple TV"}
	base := Playback(id, nil)
	if !slices.Contains(base.Video, "hevc") || !slices.Contains(Policy(id, nil).DolbyVisionProfiles, 8) {
		t.Fatal(base)
	}
	off := false
	next := Playback(id, []core.ClientCapabilityOverride{{
		ID:                  "apple-tv",
		VideoCodecs:         []string{"h264"},
		DolbyVisionProfiles: []int{5, 7, 8},
		DolbyVision:         &off,
		MaxHeight:           720,
	}})
	if slices.Contains(next.Video, "hevc") || next.DolbyVision || next.MaxHeight != 720 || !next.HeightLocked || !slices.Equal(next.DolbyVisionProfiles, []int{5, 7, 8}) {
		t.Fatalf("%+v", next)
	}
	policy := Policy(id, []core.ClientCapabilityOverride{{ID: "apple-tv", DolbyVisionProfiles: []int{7}}})
	if !slices.Equal(policy.DolbyVisionProfiles, []int{7}) {
		t.Fatal(policy.DolbyVisionProfiles)
	}
	other := Playback(Identity{Product: "Plex for iOS", Platform: "iOS"}, []core.ClientCapabilityOverride{{ID: "apple-tv", VideoCodecs: []string{"h264"}}})
	if !slices.Contains(other.Video, "hevc") {
		t.Fatal("apple tv override applied to iOS")
	}
}

func TestVersionMatchAndQuirks(t *testing.T) {
	rule := Match{Field: "version", Op: "semverAtLeast", Value: "1.4.0"}
	if !Matches(rule, Identity{Version: "1.4.1"}) || Matches(rule, Identity{Version: "1.3.9"}) || Matches(rule, Identity{}) {
		t.Fatal("semver")
	}
	if !Matches(Match{Field: "version", Op: "semverBelow", Value: "2"}, Identity{Version: "1.9.0"}) {
		t.Fatal("below")
	}
	apple := Identity{Product: "Plex for Apple TV", Platform: "tvOS"}
	if !HasQuirk(apple, "plex-appletv-hdr10-base") || HasQuirk(Identity{Product: "Infuse", Platform: "tvOS"}, "plex-appletv-hdr10-base") {
		t.Fatal("hdr10 base quirk")
	}
	phone := Identity{Product: "Plex for Android (Mobile)", Platform: "Android", Device: "Pixel 8"}
	tv := Identity{Product: "Plex for Android (TV)", Platform: "Android", Device: "SHIELD Android TV"}
	web := Identity{Product: "Plex Web", Platform: "Android"}
	if !HasQuirk(phone, "android-mobile-ceiling") || HasQuirk(tv, "android-mobile-ceiling") || HasQuirk(web, "android-mobile-ceiling") {
		t.Fatal("android ceiling")
	}
	if !HasQuirk(phone, "plex-list-all-tracks") || !HasQuirk(tv, "plex-list-all-tracks") || HasQuirk(web, "plex-list-all-tracks") {
		t.Fatal("track list quirk")
	}
	for _, id := range []Identity{
		{Product: "Plex for LG", Platform: "webOS"},
		{Product: "Plex for Samsung", Platform: "Tizen"},
		{Product: "Plex for VIDAA", Platform: "VIDAA"},
		{Product: "Plex for Vizio", Platform: "Generic"},
		{Product: "Plex for Xbox", Platform: "Xbox"},
		{Product: "Plex for PlayStation", Platform: "PlayStation"},
		{Product: "Plex for Fire TV", Platform: "Generic"},
	} {
		if !HasQuirk(id, "plex-list-all-tracks") {
			t.Fatalf("%+v missing plex-list-all-tracks quirk", id)
		}
	}
	for _, id := range []Identity{
		{Product: "Plex Web", Platform: "webOS"},
		{Product: "Plex Web", Platform: "Chrome"},
		{Product: "Plex for iOS", Platform: "iOS"},
		{Product: "Plex for Apple TV", Platform: "tvOS"},
	} {
		if HasQuirk(id, "plex-list-all-tracks") {
			t.Fatalf("%+v must remain selected-only", id)
		}
	}
	if !HasQuirk(Identity{Platform: "iOS", Product: "Plex"}, "plex-native-live-tune") || HasQuirk(Identity{Product: "Plex Web", Platform: "Chrome"}, "plex-native-live-tune") {
		t.Fatal("live tune quirk")
	}
}

func TestSwiftfinPlaybackIncludesMP3AndAC3(t *testing.T) {
	got := Playback(Identity{Product: "Swiftfin tvOS"}, nil)
	if got.ID != "apple-tv" || !slices.Contains(got.Audio, "mp3") || !slices.Contains(got.Audio, "ac3") || got.MaxHeight != 2160 {
		t.Fatalf("%+v", got)
	}
}

func TestShieldVideoDefaultsAndOverrides(t *testing.T) {
	for _, product := range []string{"Plex for Android (TV)", "Plezy"} {
		id := Identity{Product: product, Platform: "Android", Device: "SHIELD Android TV"}
		base := Playback(id, nil)
		if base.MaxHeight != 2160 || !base.HDR10 || !slices.Equal(base.Video, []string{"h264", "hevc", "vp9"}) {
			t.Fatalf("%s: %+v", product, base)
		}
		// P5/P8 policy permissions do not assert that the attached display
		// and app advertised DV; runtime declarations still supply that flag.
		if base.DolbyVision || !slices.Equal(Policy(id, nil).DolbyVisionProfiles, []int{5, 8}) {
			t.Fatalf("%s: changed DV admission", product)
		}
		on := true
		edited := Playback(id, []core.ClientCapabilityOverride{{ID: "shield", VideoCodecs: []string{"h264", "av1"}, DolbyVision: &on}})
		if !edited.DolbyVision || !slices.Contains(edited.Video, "av1") {
			t.Fatalf("%s: owner override lost: %+v", product, edited)
		}
	}
	if got := Playback(Identity{Product: "Plex Web", Device: "SHIELD Android TV"}, nil).Video; !slices.Equal(got, []string{"h264"}) {
		t.Fatalf("hardware patch granted browser codecs: %v", got)
	}
	if !slices.Contains(Playback(Identity{Product: "Plex for Android (TV)", Device: "Google TV"}, nil).Video, "av1") {
		t.Fatal("Shield patch leaked into Google TV")
	}
}

func TestSegmentedAudioRefused(t *testing.T) {
	phone := Identity{Product: "Plex for Android (Mobile)", Platform: "Android", Device: "Pixel 9 Pro"}
	shield := Identity{Product: "Plex for Android (TV)", Platform: "Android", Device: "SHIELD Android TV"}
	chromecast := Identity{Product: "Plex for Android (TV)", Platform: "Android", Device: "Chromecast"}
	onn := Identity{Product: "Plex for Android (TV)", Platform: "Android", Device: "onn. 4K Streaming Box"}
	for _, tc := range []struct {
		id    Identity
		codec string
		want  bool
	}{
		{phone, "eac3", true}, {phone, "dts", true}, {phone, "aac", false},
		{shield, "eac3", false}, {shield, "dts", false}, {shield, "truehd", false},
		{chromecast, "eac3", false}, {chromecast, "dts", true}, {onn, "truehd", true},
		{Identity{Product: "Jellyfin Android", Platform: "Android"}, "eac3", false},
	} {
		if got := SegmentedAudioRefused(tc.id, tc.codec); got != tc.want {
			t.Errorf("%s %s: refused=%v want %v", tc.id.Device+tc.id.Product, tc.codec, got, tc.want)
		}
	}
}

func TestStremioNativePlayers(t *testing.T) {
	for _, c := range []struct {
		id                Identity
		record            string
		hdr10, dv, truehd bool
		dvProfiles        []int
	}{
		{Identity{Product: "Stremio", Platform: "Desktop"}, "stremio-native-desktop", true, true, true, []int{5, 8}},
		{Identity{Product: "Stremio", Platform: "Android"}, "stremio-native-android", true, false, false, []int{8}},
		{Identity{Product: "Nuvio", Platform: "Android"}, "stremio-native-android", true, false, false, []int{8}},
		{Identity{Product: "Nuvio", Platform: "iOS"}, "nuvio-ios", true, false, false, []int{8}},
	} {
		got := Playback(c.id, nil)
		if got.ID != c.record || got.HDR10 != c.hdr10 || got.DolbyVision != c.dv || slices.Contains(got.Audio, "truehd") != c.truehd || !slices.Contains(got.Video, "hevc") || got.MaxHeight != 2160 {
			t.Errorf("%+v playback: %+v", c.id, got)
		}
		if p := Policy(c.id, nil); p.ID != c.record || !slices.Equal(p.DolbyVisionProfiles, c.dvProfiles) {
			t.Errorf("%+v policy: %+v", c.id, p)
		}
		if !HasQuirk(c.id, "native-player-dynamic-range") {
			t.Errorf("%+v: native player quirk missing", c.id)
		}
	}
	web := Identity{Product: "Stremio"}
	if got := Playback(web, nil); got.ID != "generic" || HasQuirk(web, "native-player-dynamic-range") {
		t.Errorf("Stremio Web must stay generic: %+v", got)
	}
}

func TestEveryRegistryProductMatchHasAppsRow(t *testing.T) {
	apps := Apps()
	rules := ProductRules()
	if len(rules) == 0 {
		t.Fatal("expected product rules in registry")
	}
	for _, rule := range rules {
		matched := false
		for _, app := range apps {
			for _, product := range app.AllProducts() {
				if rule.MatchesProduct(product) {
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if !matched {
			t.Errorf("registry product match %+v has no row in Apps()", rule)
		}
	}
}

func TestOverrideMatchesDeviceOrDeviceName(t *testing.T) {
	on := true
	id := Identity{
		Product:    "PlxNative",
		Platform:   "webOS",
		Device:     "LG webOS TV",
		DeviceName: "PlxNative (LG TV)",
	}
	overrides := []core.ClientCapabilityOverride{
		{Product: "PlxNative", Device: "plxnative (lg tv)", MaxHeight: 2160, HDR10: &on, DolbyVision: &on, DolbyVisionProfiles: []int{5, 7, 8}},
		{Product: "PlxNative", Device: "LG webOS", MaxHeight: 1080},
		{Product: "PlxNative", Device: "Samsung", MaxHeight: 720},
	}
	if got := MatchingOverrides(id, overrides); !slices.Equal(got, []int{0, 1}) {
		t.Fatalf("MatchingOverrides = %v, want [0 1]", got)
	}
	play := Playback(id, overrides[:1])
	if play.MaxHeight != 2160 || !play.HDR10 || !play.DolbyVision || !slices.Equal(play.DolbyVisionProfiles, []int{5, 7, 8}) {
		t.Fatalf("Playback missed DeviceName override: %+v", play)
	}
	pol := Policy(id, overrides[:1])
	if !slices.Equal(pol.DolbyVisionProfiles, []int{5, 7, 8}) {
		t.Fatalf("Policy missed DeviceName override: %+v", pol)
	}

	// Built-in rules must still classify using Device (not arbitrary friendly
	// DeviceName) so a phone named "Living Room TV" does not trigger android-tv.
	phoneNamedTV := Identity{
		Product:    "Plex for Android (Mobile)",
		Platform:   "Android",
		Device:     "Pixel 8",
		DeviceName: "Living Room TV",
	}
	if got := Policy(phoneNamedTV, nil); got.ID == "android-tv" {
		t.Fatalf("friendly DeviceName triggered built-in android-tv rule: %+v", got)
	}
	if got := MatchingOverrides(phoneNamedTV, []core.ClientCapabilityOverride{{ID: "android-tv", MaxHeight: 1080}, {Device: "Living Room TV", MaxHeight: 720}}); !slices.Equal(got, []int{1}) {
		t.Fatalf("MatchingOverrides for phone named TV = %v, want [1]", got)
	}
}

func TestVelaIsAnEditableApp(t *testing.T) {
	for _, a := range Apps() {
		if a.Protocol == "vela" && a.Name == "Vela" {
			if got := a.AllProducts(); len(got) == 0 || got[0] != "Vela" {
				t.Fatalf("Vela products = %v", got)
			}
			if a.DirectPlay != "reported" || len(a.VideoCodecs) != 0 || len(a.Subtitles) != 0 {
				t.Fatalf("Vela should use client-reported capabilities: %+v", a)
			}
			return
		}
	}
	t.Fatal("the app catalogue has no Vela row, so the console cannot edit its codecs")
}
