package trackprefs

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPolicyAndShowMemory(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db)
	r := Default()
	r.AudioLanguages = []string{"en"}
	r.SubtitleLanguages = []string{"en"}
	r.SubtitleMode = "foreign-only"
	if err = s.PutRules(ctx, 0, r); err != nil {
		t.Fatal(err)
	}
	info := core.MediaInfo{Streams: []core.StreamInfo{{Type: "audio", Language: "jpn", Index: 3}, {Type: "audio", Language: "eng", Index: 5}, {Type: "subtitle", Language: "eng", Index: 9}}}
	key := core.EpisodeKey(1396, 1, 1)
	sel, err := s.Select(ctx, 7, key, info, "ja")
	if err != nil || sel.Audio != 1 || sel.Subtitle != -1 {
		t.Fatalf("policy: %+v %v", sel, err)
	}
	if err = s.Remember(ctx, 7, key, "audio", &info.Streams[0]); err != nil {
		t.Fatal(err)
	}
	sel, err = s.Select(ctx, 7, core.EpisodeKey(1396, 1, 2), info, "ja")
	if err != nil || sel.Audio != 0 || sel.Subtitle != 2 {
		t.Fatalf("memory: %+v %v", sel, err)
	}
	sel, _ = s.Select(ctx, 8, key, info, "")
	if sel.Audio != 1 {
		t.Fatal("memory leaked between viewers")
	}
	if err = s.Remember(ctx, 7, key, "subtitle", nil); err != nil {
		t.Fatal(err)
	}
	sel, _ = s.Select(ctx, 7, key, info, "")
	if sel.Subtitle != -1 {
		t.Fatal("subtitle off not remembered")
	}
	if err = s.Forget(ctx, 7, 1396); err != nil {
		t.Fatal(err)
	}
	sel, _ = s.Select(ctx, 7, key, info, "")
	if sel.Audio != 1 {
		t.Fatal("forget failed")
	}
}
func TestFiltersAndValidation(t *testing.T) {
	r := Default()
	r.Loudness = true
	r.DialogueBoost = true
	r.NightMode = true
	if len(r.AudioFilters(2)) != 2 || len(r.AudioFilters(6)) != 3 {
		t.Fatal("filter conditions")
	}
	r.SubtitleMode = "invented"
	if r.Validate() == nil {
		t.Fatal("invalid mode accepted")
	}
}

func TestSubtitleModeSelectsATrackAndDoesNotFetch(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db)
	info := core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "audio", Language: "ja"},
		{Type: "audio", Language: "en"},
		{Type: "subtitle", Language: "en", Forced: true},
		{Type: "subtitle", Language: "en"},
	}}
	key := core.MovieKey(1)
	put := func(mode string, audio, subs []string) {
		t.Helper()
		r := Default()
		r.AudioLanguages = audio
		r.SubtitleLanguages = subs
		r.SubtitleMode = mode
		if err := s.PutRules(ctx, 4, r); err != nil {
			t.Fatal(err)
		}
	}
	put("off", []string{"ja"}, []string{"en"})
	sel, err := s.Select(ctx, 4, key, info, "ja")
	if err != nil || sel.Subtitle != -1 {
		t.Fatalf("off %+v %v", sel, err)
	}
	put("foreign-only", nil, nil)
	sel, err = s.Select(ctx, 4, key, info, "ja")
	if err != nil || sel.Subtitle != -1 {
		t.Fatalf("foreign without languages %+v %v", sel, err)
	}
	put("foreign-only", []string{"en"}, []string{"en"})
	sel, err = s.Select(ctx, 4, key, info, "ja")
	if err != nil || sel.Audio != 1 || sel.Subtitle != 2 {
		t.Fatalf("matching audio selects forced track %+v %v", sel, err)
	}
	put("foreign-only", []string{"ja"}, []string{"en"})
	sel, err = s.Select(ctx, 4, key, info, "ja")
	if err != nil || sel.Audio != 0 || sel.Subtitle != 3 {
		t.Fatalf("foreign audio %+v %v", sel, err)
	}
	put("forced-only", []string{"ja"}, []string{"en"})
	sel, err = s.Select(ctx, 4, key, info, "ja")
	if err != nil || sel.Subtitle != 2 {
		t.Fatalf("forced %+v %v", sel, err)
	}
	put("always", []string{"en"}, []string{"en"})
	sel, err = s.Select(ctx, 4, key, info, "ja")
	if err != nil || sel.Audio != 1 || sel.Subtitle != 3 {
		t.Fatalf("always %+v %v", sel, err)
	}
	put("off", []string{"ja"}, []string{"en"})
	if err = s.Remember(ctx, 4, key, "subtitle", &info.Streams[3]); err != nil {
		t.Fatal(err)
	}
	sel, err = s.Select(ctx, 4, key, info, "ja")
	if err != nil || sel.Subtitle != 3 {
		t.Fatalf("explicit movie choice lost to off mode: %+v %v", sel, err)
	}
}

func TestSubtitleModeMatrixAcrossAudioAndForcedTracks(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{ServerLanguage: func() string { return "en-US" }})
	key := core.EpisodeKey(4200, 1, 1)

	buildStreams := func(audioLang, forcedCodec string) core.MediaInfo {
		streams := []core.StreamInfo{
			{Type: "audio", Language: audioLang, Codec: "eac3"},
			{Type: "subtitle", Language: "en", Codec: "subrip"},
		}
		if forcedCodec != "" {
			streams = append(streams, core.StreamInfo{Type: "subtitle", Language: "en", Codec: forcedCodec, Forced: true})
		}
		return core.MediaInfo{Streams: streams}
	}

	const (
		noneSub   = -1
		fullSub   = 1
		forcedSub = 2
	)
	for _, tc := range []struct {
		mode        string
		audioLang   string
		forcedCodec string
		wantSub     int
	}{
		// off: understood audio stays off; foreign audio picks forced only.
		{"off", "en", "", noneSub},
		{"off", "en", "subrip", noneSub},
		{"off", "en", "hdmv_pgs_subtitle", noneSub},
		{"off", "no", "", noneSub},
		{"off", "no", "subrip", forcedSub},
		{"off", "no", "hdmv_pgs_subtitle", forcedSub},

		// forced-only: picks forced track for both understood and foreign audio.
		{"forced-only", "en", "", noneSub},
		{"forced-only", "en", "subrip", forcedSub},
		{"forced-only", "en", "hdmv_pgs_subtitle", forcedSub},
		{"forced-only", "no", "", noneSub},
		{"forced-only", "no", "subrip", forcedSub},
		{"forced-only", "no", "hdmv_pgs_subtitle", forcedSub},

		// foreign-only (#1156): understood audio picks forced track (text or image) and nothing else; foreign audio picks full subtitles.
		{"foreign-only", "en", "", noneSub},
		{"foreign-only", "en", "subrip", forcedSub},
		{"foreign-only", "en", "hdmv_pgs_subtitle", forcedSub},
		{"foreign-only", "no", "", fullSub},
		{"foreign-only", "no", "subrip", fullSub},
		{"foreign-only", "no", "hdmv_pgs_subtitle", fullSub},

		// always: picks full subtitles for both understood and foreign audio.
		{"always", "en", "", fullSub},
		{"always", "en", "subrip", fullSub},
		{"always", "en", "hdmv_pgs_subtitle", fullSub},
		{"always", "no", "", fullSub},
		{"always", "no", "subrip", fullSub},
		{"always", "no", "hdmv_pgs_subtitle", fullSub},
	} {
		label := tc.mode + "/audio=" + tc.audioLang + "/forced=" + tc.forcedCodec
		t.Run(label, func(t *testing.T) {
			r := Default()
			r.AudioLanguages = []string{"en"}
			r.SubtitleLanguages = []string{"en"}
			r.SubtitleMode = tc.mode
			if err := s.PutRules(ctx, 9, r); err != nil {
				t.Fatal(err)
			}
			info := buildStreams(tc.audioLang, tc.forcedCodec)
			sel, err := s.Select(ctx, 9, key, info, tc.audioLang)
			if err != nil || sel.Audio != 0 || sel.Subtitle != tc.wantSub {
				t.Fatalf("Select() = (%+v, %v), want Audio=0 Subtitle=%d", sel, err, tc.wantSub)
			}
		})
	}

	// Language order and remembered show choices in foreign-only mode with understood audio.
	r := Default()
	r.AudioLanguages = []string{"en"}
	r.SubtitleLanguages = []string{"fr", "en"}
	r.SubtitleMode = "foreign-only"
	if err := s.PutRules(ctx, 9, r); err != nil {
		t.Fatal(err)
	}
	ordered := core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "audio", Language: "en"},
		{Type: "subtitle", Language: "de", Codec: "subrip", Forced: true, Default: true},
		{Type: "subtitle", Language: "en", Codec: "subrip", Forced: true},
		{Type: "subtitle", Language: "fr", Codec: "hdmv_pgs_subtitle", Forced: true},
		{Type: "subtitle", Language: "fr", Codec: "subrip"},
	}}
	if sel, err := s.Select(ctx, 9, key, ordered, "en"); err != nil || sel.Subtitle != 3 {
		t.Fatalf("forced language order: got %+v (%v), want stream 3 (fr forced)", sel, err)
	}
	// Remembered Off wins over the forced track on later episodes of the show.
	if err := s.Remember(ctx, 9, key, "subtitle", nil); err != nil {
		t.Fatal(err)
	}
	if sel, err := s.Select(ctx, 9, core.EpisodeKey(4200, 1, 2), ordered, "en"); err != nil || sel.Subtitle != -1 {
		t.Fatalf("remembered Off lost: got %+v (%v), want -1", sel, err)
	}
	// Remembered show choice wins over forced-only fallback.
	if err := s.Remember(ctx, 9, key, "subtitle", &ordered.Streams[4]); err != nil {
		t.Fatal(err)
	}
	if sel, err := s.Select(ctx, 9, core.EpisodeKey(4200, 1, 2), ordered, "en"); err != nil || sel.Subtitle != 4 {
		t.Fatalf("remembered full track lost: got %+v (%v), want 4", sel, err)
	}
}

func TestAutomaticSubtitleRulesMatchesForeignOnlyUnderstoodLanguages(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{
		ServerLanguage:   func() string { return "de" },
		ProfileLanguages: func(context.Context, int64, core.RatingKey) []string { return []string{"es"} },
	})
	r := Default()
	r.AudioLanguages = []string{"ja"}
	r.SubtitleLanguages = []string{"en"}
	r.SubtitleMode = "foreign-only"
	if err := s.PutRules(ctx, 5, r); err != nil {
		t.Fatal(err)
	}
	_, understood, _, err := s.AutomaticSubtitleRules(ctx, 5, core.MovieKey(10), "ja", Scope{})
	if err != nil || !slices.Equal(understood, []string{"en"}) {
		t.Fatalf("understood = %v (%v), want [en]", understood, err)
	}
	// With empty viewer audio & subtitle lists, ProfileLanguages fills understood audio just as selectRules does.
	r = Default()
	r.SubtitleMode = "foreign-only"
	if err := s.PutRules(ctx, 6, r); err != nil {
		t.Fatal(err)
	}
	_, understood, _, err = s.AutomaticSubtitleRules(ctx, 6, core.MovieKey(10), "ja", Scope{})
	if err != nil || !slices.Equal(understood, []string{"es"}) {
		t.Fatalf("profile understood = %v (%v), want [es]", understood, err)
	}
}

func TestAppearanceRoundTrip(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db)
	raw := json.RawMessage(`{"fontSize":"small","fontFamily":"sans-serif","fontColor":"#ffffff","backgroundColor":"#000000","backgroundStyle":"box","backgroundOpacity":75,"textOutline":false,"textOutlineColor":"#000000","position":"top"}`)
	rules := Default()
	rules.SubtitleAppearance = raw
	if err = s.PutRules(ctx, 4, rules); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetRules(ctx, 4)
	if err != nil || string(got.SubtitleAppearance) != string(raw) || got.SubtitleMode != "off" {
		t.Fatalf("%s %s %v", got.SubtitleAppearance, got.SubtitleMode, err)
	}
	rules.SubtitleAppearance = json.RawMessage(`{"fontSize":"huge"}`)
	if err = s.PutRules(ctx, 4, rules); err == nil {
		t.Fatal("invalid appearance accepted")
	}
	scoped := raw
	if err = s.PutScoped(ctx, 4, "device", "tv", ScopedRules{SubtitleAppearance: &scoped}); err != nil {
		t.Fatal(err)
	}
	rules, sources, err := s.ScopedRulesWithSources(ctx, 4, Scope{Device: "tv"})
	if err != nil || sources["appearance"] != "device" || string(rules.SubtitleAppearance) != string(raw) {
		t.Fatalf("%s %v %v", rules.SubtitleAppearance, sources, err)
	}
}

func matrixAudio() core.MediaInfo {
	return core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "audio", Language: "tur", Codec: "eac3", Channels: 2, Default: true},
		{Type: "audio", Language: "eng", Codec: "eac3", Channels: 6},
	}}
}

func TestSharedViewerLanguageBeatsDefaultDub(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{ServerLanguage: func() string { return "en-US" }})
	shared := Default()
	shared.AudioLanguages = []string{"en"}
	shared.SubtitleLanguages = []string{"en"}
	if err = s.PutRules(ctx, 0, shared); err != nil {
		t.Fatal(err)
	}
	sel, err := s.Select(ctx, 7, core.MovieKey(603), matrixAudio(), "en")
	if err != nil || sel.Audio != 1 || sel.Subtitle != -1 {
		t.Fatalf("user 0 english: %+v %v", sel, err)
	}
	if err = s.PutRules(ctx, 7, Default()); err != nil {
		t.Fatal(err)
	}
	sel, err = s.Select(ctx, 7, core.MovieKey(603), matrixAudio(), "en")
	if err != nil || sel.Audio != 1 || sel.Subtitle != -1 {
		t.Fatalf("blank viewer row: %+v %v", sel, err)
	}
}

// The audio fallback order is viewer prefs, then the catalog language, then
// the file's default-flagged track, and only then the title's original
// language: a Brazilian dub flagged default wins over an untagged original.
func TestCatalogThenDefaultThenOriginal(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{ServerLanguage: func() string { return "en-US" }})
	info := core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "audio", Language: "tur", Default: true},
		{Type: "audio", Language: "jpn"},
		{Type: "audio", Language: "eng"},
	}}
	sel, err := s.Select(ctx, 7, core.MovieKey(1), info, "ja")
	if err != nil || sel.Audio != 2 {
		t.Fatalf("catalog: %+v %v", sel, err)
	}
	// No viewer preference and no catalog language: the default-flagged
	// track (tur) wins over the title's original (en).
	s.options.ServerLanguage = func() string { return "" }
	sel, err = s.Select(ctx, 7, core.MovieKey(1), matrixAudio(), "en")
	if err != nil || sel.Audio != 0 {
		t.Fatalf("default before original: %+v %v", sel, err)
	}
	// Without a default flag, the title's original language is the last
	// resort before the first stream.
	sel, err = s.Select(ctx, 7, core.MovieKey(1), core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "audio", Language: "tur"},
		{Type: "audio", Language: "eng"},
	}}, "en")
	if err != nil || sel.Audio != 1 {
		t.Fatalf("original fallback: %+v %v", sel, err)
	}
	s.options.ServerLanguage = func() string { return "de" }
	sel, err = s.Select(ctx, 7, core.MovieKey(1), core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "audio", Language: "tur", Default: true},
		{Type: "audio", Language: "fra"},
	}}, "de")
	if err != nil || sel.Audio != 0 {
		t.Fatalf("default: %+v %v", sel, err)
	}
}

// The default-audio order for a dual-audio file (English original plus a
// Brazilian Portuguese dub flagged default): the viewer's own preference
// wins, then the profile's preferred languages when the viewer set none,
// then the file's default flag, then the title's original language.
func TestDefaultAudioOrderViewerProfileDefaultOriginal(t *testing.T) {
	ctx := context.Background()
	probe := core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "audio", Language: "eng", Default: false},
		{Type: "audio", Language: "pt-BR", Default: true},
	}}
	newService := func(t *testing.T, profile []string) *Service {
		t.Helper()
		db, err := store.OpenMemory(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return New(db, Options{
			ServerLanguage:   func() string { return "" },
			ProfileLanguages: func(context.Context, int64, core.RatingKey) []string { return profile },
		})
	}

	// Viewer preference wins over the file default. "Português" is accepted
	// and canonicalized to the same language as the file's pt-BR track.
	s := newService(t, nil)
	if err := s.PutRules(ctx, 7, Rules{AudioLanguages: []string{"Português"}, SubtitleMode: "off", SubtitleStyle: "normal"}); err != nil {
		t.Fatal(err)
	}
	if sel, err := s.Select(ctx, 7, core.MovieKey(1), probe, "en"); err != nil || sel.Audio != 1 {
		t.Fatalf("viewer preference: %+v %v", sel, err)
	}

	// No viewer preference: the profile's preferred languages decide.
	s = newService(t, []string{"Portuguese"})
	if sel, err := s.Select(ctx, 7, core.MovieKey(1), probe, "en"); err != nil || sel.Audio != 1 {
		t.Fatalf("profile preferred: %+v %v", sel, err)
	}

	// Neither: the file's default flag beats the original language.
	s = newService(t, nil)
	if sel, err := s.Select(ctx, 7, core.MovieKey(1), probe, "en"); err != nil || sel.Audio != 1 {
		t.Fatalf("file default: %+v %v", sel, err)
	}

	// A viewer who prefers English keeps the original over the default dub.
	s = newService(t, nil)
	if err := s.PutRules(ctx, 7, Rules{AudioLanguages: []string{"en"}, SubtitleMode: "off", SubtitleStyle: "normal"}); err != nil {
		t.Fatal(err)
	}
	if sel, err := s.Select(ctx, 7, core.MovieKey(1), probe, "en"); err != nil || sel.Audio != 0 {
		t.Fatalf("english viewer: %+v %v", sel, err)
	}
}

// Multi-word and localized spellings of a language are accepted on input and
// stored as one canonical tag, so "Brazilian Portuguese", "Português" and
// "pt-BR" are the same preference.
func TestLanguageSpellingsCanonicalizeOnInput(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db)
	if err := s.PutRules(ctx, 7, Rules{
		AudioLanguages:    []string{"Brazilian Portuguese", "pt_br"},
		SubtitleLanguages: []string{"Português", "por"},
		SubtitleMode:      "off", SubtitleStyle: "normal",
	}); err != nil {
		t.Fatalf("multi-word language rejected: %v", err)
	}
	r, err := s.GetRules(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.AudioLanguages) != 1 || r.AudioLanguages[0] != "pt-BR" {
		t.Fatalf("audio languages = %v, want [pt-BR]", r.AudioLanguages)
	}
	if len(r.SubtitleLanguages) != 1 || r.SubtitleLanguages[0] != "pt" {
		t.Fatalf("subtitle languages = %v, want [pt]", r.SubtitleLanguages)
	}
}

func TestPreferOriginalRanksTheTitleFirst(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{ServerLanguage: func() string { return "en-US" }})
	shared := Default()
	shared.AudioLanguages = []string{"en"}
	shared.PreferOriginal = true
	if err = s.PutRules(ctx, 0, shared); err != nil {
		t.Fatal(err)
	}
	info := core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "audio", Language: "tur", Default: true},
		{Type: "audio", Language: "eng"},
		{Type: "audio", Language: "jpn"},
	}}
	sel, err := s.Select(ctx, 7, core.MovieKey(1), info, "ja")
	if err != nil || sel.Audio != 2 {
		t.Fatalf("original first: %+v %v", sel, err)
	}
}

func TestForeignAudioSelectsForcedViewerSubtitle(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{ServerLanguage: func() string { return "en-US" }})
	shared := Default()
	shared.AudioLanguages = []string{"en"}
	shared.SubtitleLanguages = []string{"en"}
	if err = s.PutRules(ctx, 0, shared); err != nil {
		t.Fatal(err)
	}
	info := core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "audio", Language: "jpn"},
		{Type: "subtitle", Language: "tur", Default: true},
		{Type: "subtitle", Language: "eng", Forced: true},
		{Type: "subtitle", Language: "eng"},
	}}
	sel, err := s.Select(ctx, 7, core.MovieKey(1), info, "ja")
	if err != nil || sel.Audio != 0 || sel.Subtitle != 2 {
		t.Fatalf("forced english: %+v %v", sel, err)
	}
	same := matrixAudio()
	same.Streams = append(same.Streams, core.StreamInfo{Type: "subtitle", Language: "eng", Forced: true})
	sel, err = s.Select(ctx, 7, core.MovieKey(1), same, "en")
	if err != nil || sel.Audio != 1 || sel.Subtitle != -1 {
		t.Fatalf("english audio stays off: %+v %v", sel, err)
	}
}

func TestPickPenalizesCommentaryAndVisualImpaired(t *testing.T) {
	tr := true
	streams := []core.StreamInfo{
		{Type: "audio", Language: "en", Default: true, Commentary: &tr},
		{Type: "audio", Language: "en", VisualImpaired: &tr},
		{Type: "audio", Language: "en"},
	}
	if got := pick(streams, "audio", []string{"en"}, "", false, nil, "en"); got != 2 {
		t.Fatalf("pick = %d, want 2 (main track over default commentary/AD)", got)
	}
}

// The When Evil Lurks remux an English viewer got: Spanish original,
// Italian dub flagged default, and the only English audio is a commentary.
// The commentary must not play as the film's audio, and the original beats
// the default-flagged dub because the viewer asked for a language the file
// lacks.
func TestWantedLanguageCommentaryLosesToOriginal(t *testing.T) {
	streams := []core.StreamInfo{
		{Type: "audio", Language: "spa", Codec: "dts"},
		{Type: "audio", Language: "eng", Codec: "ac3", Title: "Commentary by author Gabriel Eljaiek-Rodriguez"},
		{Type: "audio", Language: "ita", Codec: "dts", Default: true},
	}
	if got := pick(streams, "audio", []string{"en"}, "", false, nil, "es"); got != 0 {
		t.Fatalf("pick = %d, want 0 (Spanish original)", got)
	}
	// A remembered English choice does not lift the commentary either.
	memory := &Choice{Language: "en"}
	if got := pick(streams, "audio", []string{"en"}, "", false, memory, "es"); got != 0 {
		t.Fatalf("remembered: pick = %d, want 0", got)
	}
	// With no language preference at all, the default flag still decides.
	if got := pick(streams, "audio", nil, "", false, nil, "es"); got != 2 {
		t.Fatalf("no preference: pick = %d, want 2 (default flag)", got)
	}
	// A file whose only audio is commentary still plays it.
	only := []core.StreamInfo{{Type: "audio", Language: "eng", Title: "Commentary"}}
	if got := pick(only, "audio", []string{"en"}, "", false, nil, "es"); got != 0 {
		t.Fatalf("commentary only: pick = %d, want 0", got)
	}
}

func TestSelectSignsWithNoSingleLanguage(t *testing.T) {
	ctx := context.Background()
	svc := New(store.OpenTest(t))
	info := core.MediaInfo{Streams: []core.StreamInfo{
		{Type: "audio", Language: "eng"},
		{Type: "subtitle", Language: "eng", Codec: "ass", Title: "Femme (Modified)"},
		{Type: "subtitle", Language: "zxx", Codec: "hdmv_pgs_subtitle", Title: "Official Signs Songs", Default: true},
		{Type: "subtitle", Language: "zxx", Codec: "ass", Title: "Femme (Signs Songs) (Modified)"},
		{Type: "subtitle", Language: "eng", Codec: "hdmv_pgs_subtitle", Title: "Official Full"},
		{Type: "subtitle", Language: "zxx", Codec: "ass", Title: "Full Signs and Dialogue"},
	}}
	for _, tc := range []struct {
		name, mode, style, audio, signs string
		addTagged, removeFull, textPair bool
		want                            int
	}{
		{name: "dub", mode: "foreign-only", audio: "eng", signs: "zxx", want: 3},
		{name: "undetermined", mode: "forced-only", audio: "eng", signs: "und", want: 3},
		{name: "probe cleared undetermined", mode: "forced-only", audio: "eng", want: 3},
		{name: "multiple", mode: "always", style: "forced", audio: "eng", signs: "mul", want: 3},
		{name: "off with foreign audio", mode: "off", audio: "jpn", signs: "zxx", want: 3},
		{name: "tagged forced wins", mode: "forced-only", audio: "eng", signs: "zxx", addTagged: true, want: 6},
		{name: "dialogue", mode: "foreign-only", audio: "jpn", signs: "zxx", want: 1},
		{name: "dialogue missing", mode: "always", audio: "jpn", signs: "zxx", removeFull: true, want: -1},
		{name: "signs without full", mode: "forced-only", audio: "eng", signs: "zxx", removeFull: true, want: 3},
		{name: "text with a matching full counterpart", mode: "forced-only", audio: "eng", signs: "zxx", textPair: true, want: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			streams := append([]core.StreamInfo(nil), info.Streams...)
			streams[0].Language, streams[3].Language = tc.audio, tc.signs
			rules := Default()
			rules.AudioLanguages = []string{"en"}
			rules.SubtitleLanguages = []string{"en"}
			rules.SubtitleMode = tc.mode
			if tc.style != "" {
				rules.SubtitleStyle = tc.style
			}
			if tc.removeFull {
				streams[1].Language, streams[4].Language = "zxx", "zxx"
				rules.SubtitleLanguages = append(rules.SubtitleLanguages, "zxx")
			}
			if tc.textPair {
				streams[2].Codec = "subrip"
				streams[4].Language = "fr"
			}
			if tc.addTagged {
				streams = append(streams, core.StreamInfo{Type: "subtitle", Language: "eng", Codec: "hdmv_pgs_subtitle", Forced: true})
			}
			got, err := svc.selectRules(ctx, 7, core.MovieKey(1), core.MediaInfo{Streams: streams}, "ja", rules)
			if err != nil || got.Subtitle != tc.want {
				t.Fatalf("selection = %+v, %v, want subtitle %d", got, err, tc.want)
			}
		})
	}
}
