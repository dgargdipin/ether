package identify

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestReviewArrAuthoritativeAndFields(t *testing.T) {
	searchCalls := 0
	searcher := SearcherFunc(func(_ context.Context, _ string, _ int, _ string) ([]Candidate, error) {
		searchCalls++
		return nil, nil
	})

	entries := []Entry{
		// Zero-value Kind & Season=0 must default to movie (not episode).
		{RelPath: "Movies/Zero Kind.mkv", Kind: KindVideo, Size: 1000},
		// Arr KindMovie overrides TV-like filename & clears TV fields.
		{RelPath: "Show/Season 01/Show - S01E02.mkv", Kind: KindVideo, Size: 1000},
		// Arr KindEpisode on a non-TV filename sets Candidate.Kind="tv".
		{RelPath: "Shows/plain.mkv", Kind: KindVideo, Size: 1000},
		// Arr runs before extras detection.
		{RelPath: "The Interview (2014)/The Interview-trailer.mkv", Kind: KindVideo, Size: 1000},
		// Two Arr-managed versions of the same film share VersionGroup.
		{RelPath: "The Matrix (1999)/Matrix 4K.mkv", Kind: KindVideo, Size: 1000},
		{RelPath: "The Matrix (1999)/Matrix 1080p.mkv", Kind: KindVideo, Size: 1000},
		// Conflicting Arr IDs must prevent stacking even with part1/part2 suffixes.
		{RelPath: "Kill Bill/Kill Bill.part1.mkv", Kind: KindVideo, Size: 1000},
		{RelPath: "Kill Bill/Kill Bill.part2.mkv", Kind: KindVideo, Size: 1000},
	}

	opts := Options{
		Searcher: searcher,
		Arr: map[string]ArrInfo{
			"Movies/Zero Kind.mkv":                           {IDs: IDs{TMDB: 603}},
			"Show/Season 01/Show - S01E02.mkv":               {IDs: IDs{TMDB: 27205}, Kind: KindMovie},
			"Shows/plain.mkv":                                {IDs: IDs{TVDB: 81189}, Kind: KindEpisode, Season: 3, Episodes: []int{7}},
			"The Interview (2014)/The Interview-trailer.mkv": {IDs: IDs{TMDB: 228967}, Kind: KindMovie},
			"The Matrix (1999)/Matrix 4K.mkv":                {IDs: IDs{TMDB: 603}, Kind: KindMovie},
			"The Matrix (1999)/Matrix 1080p.mkv":             {IDs: IDs{TMDB: 603}, Kind: KindMovie},
			"Kill Bill/Kill Bill.part1.mkv":                  {IDs: IDs{TMDB: 24}, Kind: KindMovie},
			"Kill Bill/Kill Bill.part2.mkv":                  {IDs: IDs{TMDB: 393}, Kind: KindMovie},
		},
	}

	props, err := Identify(context.Background(), entries, opts)
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	if searchCalls != 0 {
		t.Fatalf("Searcher called %d times for Arr-managed entries, want 0", searchCalls)
	}
	byRel := map[string]Proposal{}
	for _, p := range props {
		byRel[p.RelPath] = p
	}

	// Zero-value ArrInfo -> KindMovie, Season=-1, Candidate.Kind="movie".
	p := byRel["Movies/Zero Kind.mkv"]
	if p.Kind != KindMovie || p.Season != -1 || len(p.Candidates) != 1 || p.Candidates[0].Kind != "movie" {
		t.Errorf("Zero Kind: got Kind=%q Season=%d Cands=%+v", p.Kind, p.Season, p.Candidates)
	}

	// Arr KindMovie clears TV fields parsed from filename/folder.
	p = byRel["Show/Season 01/Show - S01E02.mkv"]
	if p.Kind != KindMovie || p.Season != -1 || len(p.Episodes) != 0 || len(p.Absolute) != 0 || p.AirDate != "" {
		t.Errorf("Arr KindMovie leaked TV fields: %+v", p)
	}

	// Arr KindEpisode sets Candidate.Kind="tv".
	p = byRel["Shows/plain.mkv"]
	if p.Kind != KindEpisode || len(p.Candidates) != 1 || p.Candidates[0].Kind != "tv" {
		t.Errorf("Arr KindEpisode: got Kind=%q Cands=%+v", p.Kind, p.Candidates)
	}

	// Arr beats extras detection.
	p = byRel["The Interview (2014)/The Interview-trailer.mkv"]
	if p.Kind != KindMovie || p.Source != "arr" {
		t.Errorf("Arr vs extra: got Kind=%q Source=%q, want movie/arr", p.Kind, p.Source)
	}

	// Arr movie versions share VersionGroup.
	p4k := byRel["The Matrix (1999)/Matrix 4K.mkv"]
	p1080 := byRel["The Matrix (1999)/Matrix 1080p.mkv"]
	if p4k.VersionGroup == "" || p4k.VersionGroup != p1080.VersionGroup {
		t.Errorf("Arr VersionGroup mismatch: 4K=%q 1080p=%q", p4k.VersionGroup, p1080.VersionGroup)
	}

	// Conflicting Arr IDs do not stack.
	p1, ok1 := byRel["Kill Bill/Kill Bill.part1.mkv"]
	p2, ok2 := byRel["Kill Bill/Kill Bill.part2.mkv"]
	if !ok1 || !ok2 || len(p1.Parts) != 0 || len(p2.Parts) != 0 {
		t.Errorf("Conflicting Arr IDs were falsely stacked: ok1=%v ok2=%v p1.Parts=%v p2.Parts=%v", ok1, ok2, p1.Parts, p2.Parts)
	}
}

func TestReviewExtrasNoFalsePositives(t *testing.T) {
	rows := []row{
		{
			name:    "movie The Interview",
			entries: []string{"v:The Interview (2014)/The Interview (2014).mkv"},
			want:    []want{{rel: "The Interview (2014)/The Interview (2014).mkv", kind: KindMovie, needsLook: true}},
		},
		{
			name:    "movie The Other",
			entries: []string{"v:The Other (1972).mkv"},
			want:    []want{{rel: "The Other (1972).mkv", kind: KindMovie, needsLook: true}},
		},
		{
			name:    "movie Crime Scene",
			entries: []string{"v:Crime Scene (2021).mkv"},
			want:    []want{{rel: "Crime Scene (2021).mkv", kind: KindMovie, needsLook: true}},
		},
		{
			name:    "movie The Big Short",
			entries: []string{"v:The Big Short (2015).mkv"},
			want:    []want{{rel: "The Big Short (2015).mkv", kind: KindMovie, needsLook: true}},
		},
		{
			name:    "movie The Trailer",
			entries: []string{"v:The Trailer (2019).mkv"},
			want:    []want{{rel: "The Trailer (2019).mkv", kind: KindMovie, needsLook: true}},
		},
		{
			name:    "episode titled The Interview",
			entries: []string{"v:Breaking Bad/Season 01/Breaking Bad - S01E05 - The Interview.mkv"},
			want:    []want{{rel: "Breaking Bad/Season 01/Breaking Bad - S01E05 - The Interview.mkv", kind: KindEpisode, tmdb: 1396, season: 1, eps: []int{5}}},
		},
		{
			name:    "episode titled Non-Interview",
			entries: []string{"v:Breaking Bad/Season 01/Breaking Bad - S01E06 - Non-Interview.mkv"},
			want:    []want{{rel: "Breaking Bad/Season 01/Breaking Bad - S01E06 - Non-Interview.mkv", kind: KindEpisode, tmdb: 1396, season: 1, eps: []int{6}}},
		},
		{
			name:    "singular folder Trailer is not extras folder",
			entries: []string{"v:Trailer/Trailer (2019).mkv"},
			want:    []want{{rel: "Trailer/Trailer (2019).mkv", kind: KindMovie, needsLook: true}},
		},
		{
			name:    "singular folder Extra is not extras folder",
			entries: []string{"v:Extra/Extra (2020).mkv"},
			want:    []want{{rel: "Extra/Extra (2020).mkv", kind: KindMovie, needsLook: true}},
		},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) { runRow(t, r) })
	}
}

func TestReviewStackedPartsNoFalseGrouping(t *testing.T) {
	separateCases := []struct {
		name  string
		files []string
	}{
		{
			name:  "Kill Bill Part 1 and Part 2",
			files: []string{"Movies/Kill Bill Part 1.mkv", "Movies/Kill Bill Part 2.mkv"},
		},
		{
			name: "Deathly Hallows Part 1 and Part 2",
			files: []string{
				"Movies/Harry Potter and the Deathly Hallows - Part 1.mkv",
				"Movies/Harry Potter and the Deathly Hallows - Part 2.mkv",
			},
		},
		{
			name:  "Dune Part 1 and Part 2 with years",
			files: []string{"Movies/Dune Part 1 (2021).mkv", "Movies/Dune Part 2 (2024).mkv"},
		},
		{
			name: "Back to the Future Part 2 and Part 3 (no part 1)",
			files: []string{
				"Movies/Back to the Future (1985) Part 2.mkv",
				"Movies/Back to the Future (1985) Part 3.mkv",
			},
		},
		{
			name:  "Sparta and Spartb (no separator before part)",
			files: []string{"Movies/Sparta.mkv", "Movies/Spartb.mkv"},
		},
		{
			name:  "Attempt 1 and Attempt 2 (no separator before pt)",
			files: []string{"Movies/Attempt 1.mkv", "Movies/Attempt 2.mkv"},
		},
		{
			name:  "duplicate part numbers stay separate",
			files: []string{"Movies/Inception (2010) cd1.mkv", "Movies/Inception (2010) cd1.mp4"},
		},
	}

	for _, tc := range separateCases {
		t.Run(tc.name, func(t *testing.T) {
			var entries []Entry
			for _, f := range tc.files {
				entries = append(entries, Entry{RelPath: f, Kind: KindVideo, Size: 1000})
			}
			props, err := Identify(context.Background(), entries, Options{})
			if err != nil {
				t.Fatalf("Identify: %v", err)
			}
			if len(props) != len(tc.files) {
				t.Fatalf("got %d proposals (%v), want %d separate proposals", len(props), rels(props), len(tc.files))
			}
			for _, p := range props {
				if len(p.Parts) != 0 {
					t.Errorf("proposal %s unexpectedly stacked: Parts=%v", p.RelPath, p.Parts)
				}
			}
		})
	}

	// True stacked copy with year before spaced Part 1 / Part 2 still stacks.
	t.Run("year before spaced Part 1 and Part 2 stacks", func(t *testing.T) {
		runRow(t, row{
			name: "spaced part with year",
			entries: []string{
				"v:Inception (2010)/Inception (2010) Part 1.mkv",
				"v:Inception (2010)/Inception (2010) Part 2.mkv",
			},
			want: []want{{
				rel:   "Inception (2010)/Inception (2010) Part 1.mkv",
				kind:  KindMovie,
				tmdb:  27205,
				parts: []string{"Inception (2010)/Inception (2010) Part 1.mkv", "Inception (2010)/Inception (2010) Part 2.mkv"},
			}},
		})
	})
}

func TestReviewScoringHardening(t *testing.T) {
	// 1. Substring containment ("Up" vs "Up in the Air") must not clear ConfidenceBar.
	t.Run("short title substring containment does not auto-match", func(t *testing.T) {
		s := SearcherFunc(func(_ context.Context, _ string, _ int, _ string) ([]Candidate, error) {
			return []Candidate{
				{IDs: IDs{TMDB: 22947}, Title: "Up in the Air", Year: 2009, Kind: "movie"},
			}, nil
		})
		props, err := Identify(context.Background(), []Entry{{RelPath: "Up (2009).mkv", Kind: KindVideo}}, Options{Searcher: s})
		if err != nil {
			t.Fatalf("Identify: %v", err)
		}
		if len(props) != 1 || !props[0].NeedsLook {
			t.Fatalf("Up (2009) falsely matched Up in the Air: %+v", props)
		}
	})

	// 2. Roman sequel numerals ("Rocky" vs "Rocky II", "Rocky II" vs "Rocky III").
	for _, pair := range [][2]string{
		{"Rocky", "Rocky II"},
		{"Rocky II", "Rocky III"},
		{"Star Wars Episode IV", "Star Wars Episode VI"},
	} {
		if sim := titleSimilarity(pair[0], pair[1]); sim > 0.6 {
			t.Errorf("titleSimilarity(%q, %q) = %.2f, want <= 0.6", pair[0], pair[1], sim)
		}
	}

	// 3. Kind mismatch ("tv" candidate for movie query) must stay below ConfidenceBar.
	t.Run("kind mismatch stays below ConfidenceBar", func(t *testing.T) {
		p := parsedName{Title: "Fargo", Year: 2014, IsTV: false}
		c := Candidate{IDs: IDs{TMDB: 60622}, Title: "Fargo", Year: 2014, Kind: "tv"}
		if sc := scoreCandidate(p, c); sc >= ConfidenceBar {
			t.Errorf("scoreCandidate(movie vs tv) = %.2f, want < %.2f", sc, ConfidenceBar)
		}
	})

	// 4. 4-word title differing in one content word (Dice 0.75) lands in NeedsLook.
	t.Run("4-word near-miss lands in NeedsLook", func(t *testing.T) {
		s := SearcherFunc(func(_ context.Context, _ string, _ int, _ string) ([]Candidate, error) {
			return []Candidate{
				{IDs: IDs{TMDB: 123025}, Title: "The Dark Knight Returns", Year: 2012, Kind: "movie"},
			}, nil
		})
		props, err := Identify(context.Background(), []Entry{{RelPath: "The Dark Knight Rises (2012).mkv", Kind: KindVideo}}, Options{Searcher: s})
		if err != nil {
			t.Fatalf("Identify: %v", err)
		}
		if len(props) != 1 || !props[0].NeedsLook {
			t.Fatalf("4-word near-miss falsely auto-matched: %+v", props)
		}
	})
}

func TestReviewNFOHardening(t *testing.T) {
	t.Run("xml bomb doctype stripped", func(t *testing.T) {
		nfo := `<?xml version="1.0"?>
<!DOCTYPE lolz [
  <!ENTITY lol "lol">
  <!ENTITY spoof "<tmdbid>999999</tmdbid>">
]>
<movie><tmdbid>603</tmdbid></movie>`
		d := parseNFO([]byte(nfo))
		if d.IDs.TMDB != 603 {
			t.Fatalf("TMDB = %d, want 603", d.IDs.TMDB)
		}
	})

	t.Run("commented id ignored", func(t *testing.T) {
		nfo := `<movie><!-- <tmdbid>999</tmdbid> --><tmdbid>603</tmdbid></movie>`
		d := parseNFO([]byte(nfo))
		if d.IDs.TMDB != 603 {
			t.Fatalf("TMDB = %d, want 603", d.IDs.TMDB)
		}
	})

	t.Run("nested actor set collection ids ignored", func(t *testing.T) {
		nfo := `<movie>
			<actor><name>Keanu</name><tmdbid>6384</tmdbid><uniqueid type="tmdb">6384</uniqueid></actor>
			<set><name>Matrix Collection</name><tmdbid>2344</tmdbid></set>
			<collection><tmdbid>7777</tmdbid></collection>
			<tmdbid>603</tmdbid>
		</movie>`
		d := parseNFO([]byte(nfo))
		if d.IDs.TMDB != 603 {
			t.Fatalf("TMDB = %d, want 603 (nested ID hijacked movie ID)", d.IDs.TMDB)
		}
	})

	t.Run("uniqueid default true wins regardless of attribute order", func(t *testing.T) {
		nfo := `<movie>
			<uniqueid type="tmdb">999</uniqueid>
			<uniqueid default="true" type="tmdb">603</uniqueid>
		</movie>`
		d := parseNFO([]byte(nfo))
		if d.IDs.TMDB != 603 {
			t.Fatalf("TMDB = %d, want 603", d.IDs.TMDB)
		}
	})

	t.Run("legacy imdb id element", func(t *testing.T) {
		d := parseNFO([]byte(`<movie><id>tt0133093</id></movie>`))
		if d.IDs.IMDB != "tt0133093" {
			t.Fatalf("IMDB = %q, want tt0133093", d.IDs.IMDB)
		}
	})

	t.Run("xml fallback tvdb url", func(t *testing.T) {
		d := parseNFO([]byte(`<tvshow><plot>See https://thetvdb.com/dereferrer/series/81189</plot></tvshow>`))
		if d.IDs.TVDB != 81189 {
			t.Fatalf("TVDB = %d, want 81189", d.IDs.TVDB)
		}
	})

	t.Run("bounded by MaxNFOBytes", func(t *testing.T) {
		buf := bytes.Repeat([]byte(" "), MaxNFOBytes+1024)
		buf = append(buf, []byte("<movie><tmdbid>603</tmdbid></movie>")...)
		d := parseNFO(buf)
		if d.HasIDs {
			t.Fatalf("expected bytes past MaxNFOBytes to be ignored, got %+v", d.IDs)
		}
	})
}

func TestReviewTVVsMovieAndPersonal(t *testing.T) {
	rows := []row{
		{
			name:    "dash year not anime absolute",
			entries: []string{"v:The Matrix - 1999.mkv"},
			want:    []want{{rel: "The Matrix - 1999.mkv", kind: KindMovie, tmdb: 603}},
		},
		{
			name:    "dash year with bracket quality not anime absolute",
			entries: []string{"v:Inception - 2010 [1080p].mkv"},
			want:    []want{{rel: "Inception - 2010 [1080p].mkv", kind: KindMovie, tmdb: 27205}},
		},
		{
			name:    "dash resolution not anime absolute",
			entries: []string{"v:Blade Runner (1982) - 1080.mkv"},
			want:    []want{{rel: "Blade Runner (1982) - 1080.mkv", kind: KindMovie, tmdb: 78}},
		},
		{
			name:    "dash number with paren year not anime absolute",
			entries: []string{"v:Fahrenheit - 451 (1966).mkv"},
			want:    []want{{rel: "Fahrenheit - 451 (1966).mkv", kind: KindMovie, needsLook: true}},
		},
		{
			name:    "Movies/42/42 (2013) is movie not season 42",
			entries: []string{"v:Movies/42/42 (2013).mkv"},
			want:    []want{{rel: "Movies/42/42 (2013).mkv", kind: KindMovie, needsLook: true}},
		},
		{
			name:    "Family/2023/07/Beach.mp4 is personal not season 7",
			entries: []string{"v:Family/2023/07/Beach.mp4"},
			want:    []want{{rel: "Family/2023/07/Beach.mp4", kind: KindPersonal, personalPath: []string{"Family", "2023", "07"}}},
		},
		{
			name:    "date-prefixed personal video not daily TV show",
			entries: []string{"v:Family/2023/2023-07-04 Picnic.mp4"},
			want:    []want{{rel: "Family/2023/2023-07-04 Picnic.mp4", kind: KindPersonal, personalPath: []string{"Family", "2023"}}},
		},
		{
			name:    "camera-prefixed dated clip not daily TV show",
			entries: []string{"v:Phone/VID_2024-03-05.mp4"},
			want:    []want{{rel: "Phone/VID_2024-03-05.mp4", kind: KindPersonal, personalPath: []string{"Phone"}}},
		},
		{
			name:    "flat TV Shows container folder uses filename show title",
			entries: []string{"v:TV Shows/Breaking Bad - S01E01.mkv"},
			want:    []want{{rel: "TV Shows/Breaking Bad - S01E01.mkv", kind: KindEpisode, tmdb: 1396, season: 1, eps: []int{1}}},
		},
		{
			name:    "flat Downloads container folder uses filename show title",
			entries: []string{"v:Downloads/Breaking.Bad.S01E01.1080p.mkv"},
			want:    []want{{rel: "Downloads/Breaking.Bad.S01E01.1080p.mkv", kind: KindEpisode, tmdb: 1396, season: 1, eps: []int{1}}},
		},
		{
			name:    "hyphenated personal video not NeedsLook from info.Group",
			entries: []string{"v:Family/Mom-Birthday.mp4"},
			want:    []want{{rel: "Family/Mom-Birthday.mp4", kind: KindPersonal, personalPath: []string{"Family"}}},
		},
		{
			name:    "hyphenated phone clip IMG-4021 is personal",
			entries: []string{"v:IMG-4021.mov"},
			want:    []want{{rel: "IMG-4021.mov", kind: KindPersonal}},
		},
		{
			name:    "modifier letter colon normalised",
			entries: []string{"v:The Movie\uA789 Subtitle (2020)/The Movie\uA789 Subtitle (2020).mkv"},
			want:    []want{{rel: "The Movie\uA789 Subtitle (2020)/The Movie\uA789 Subtitle (2020).mkv", kind: KindMovie, tmdb: 999002}},
		},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) { runRow(t, r) })
	}
}

func TestReviewSidecars(t *testing.T) {
	t.Run("hi before language is SDH not Hindi", func(t *testing.T) {
		runRow(t, row{
			name:    "hi.en.srt",
			entries: []string{"v:M/The Matrix (1999).mkv", "s:M/The Matrix (1999).hi.en.srt"},
			want: []want{{
				rel:      "M/The Matrix (1999).mkv",
				kind:     KindMovie,
				sidecars: []Sidecar{{Language: "en", SDH: true}},
			}},
		})
	})

	t.Run("standalone hi is Hindi not SDH", func(t *testing.T) {
		runRow(t, row{
			name:    "standalone hi.srt",
			entries: []string{"v:M/The Matrix (1999).mkv", "s:M/The Matrix (1999).hi.srt"},
			want: []want{{
				rel:      "M/The Matrix (1999).mkv",
				kind:     KindMovie,
				sidecars: []Sidecar{{Language: "hi", SDH: false}},
			}},
		})
	})

	t.Run("dotted title ending in language code keeps sidecars", func(t *testing.T) {
		runRow(t, row{
			name: "Show.S01E01.No",
			entries: []string{
				"v:Breaking Bad/Season 01/Breaking.Bad.S01E01.No.mkv",
				"s:Breaking Bad/Season 01/Breaking.Bad.S01E01.No.en.srt",
				"s:Breaking Bad/Season 01/Breaking.Bad.S01E01.No.srt",
			},
			want: []want{{
				rel:    "Breaking Bad/Season 01/Breaking.Bad.S01E01.No.mkv",
				kind:   KindEpisode,
				season: 1,
				eps:    []int{1},
				sidecars: []Sidecar{
					{Language: "en"},
					{Language: ""},
				},
			}},
		})
	})

	t.Run("Subs folder does not steal sibling prefix subtitles", func(t *testing.T) {
		entries := []Entry{
			{RelPath: "M/Movie (2020).mkv", Kind: KindVideo},
			{RelPath: "M/Movie (2020) 2.mkv", Kind: KindVideo},
			{RelPath: "M/Subs/Movie (2020).en.srt", Kind: KindSubtitle},
			{RelPath: "M/Subs/Movie (2020) 2.en.srt", Kind: KindSubtitle},
		}
		props, err := Identify(context.Background(), entries, Options{})
		if err != nil {
			t.Fatalf("Identify: %v", err)
		}
		byRel := map[string]Proposal{}
		for _, p := range props {
			byRel[p.RelPath] = p
		}
		if got := byRel["M/Movie (2020).mkv"].Sidecars; len(got) != 1 || got[0].RelPath != "M/Subs/Movie (2020).en.srt" {
			t.Errorf("Movie (2020) sidecars = %+v, want only M/Subs/Movie (2020).en.srt", got)
		}
		if got := byRel["M/Movie (2020) 2.mkv"].Sidecars; len(got) != 1 || got[0].RelPath != "M/Subs/Movie (2020) 2.en.srt" {
			t.Errorf("Movie (2020) 2 sidecars = %+v, want only M/Subs/Movie (2020) 2.en.srt", got)
		}
	})

	t.Run("Unicode case folding length mismatch does not panic", func(t *testing.T) {
		// Turkish dotted capital İ (2 UTF-8 bytes) folds in strings.ToLower to
		// "i\u0307" (3 UTF-8 bytes). Passing the longer base must never panic.
		base := strings.ToLower("\u0130")
		sc := parseSubtitleName("\u0130.srt", base)
		if sc.RelPath != "\u0130.srt" {
			t.Errorf("unexpected RelPath: %q", sc.RelPath)
		}
	})
}

func TestVersionGroupNoNULBytes(t *testing.T) {
	entries := []Entry{
		{RelPath: "Film (2024)/Film (2024) - 2160p.mkv", Kind: KindVideo},
		{RelPath: "Film (2024)/Film (2024) - 1080p.mkv", Kind: KindVideo},
	}
	props, err := Identify(context.Background(), entries, Options{})
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	if len(props) != 2 {
		t.Fatalf("expected 2 proposals, got %d", len(props))
	}
	for _, p := range props {
		if p.VersionGroup == "" {
			t.Fatalf("%s has empty VersionGroup", p.RelPath)
		}
		if strings.ContainsRune(p.VersionGroup, 0) {
			t.Fatalf("%s VersionGroup %q contains NUL byte", p.RelPath, p.VersionGroup)
		}
	}
	if props[0].VersionGroup != props[1].VersionGroup {
		t.Fatalf("VersionGroup mismatch: %q != %q", props[0].VersionGroup, props[1].VersionGroup)
	}
}
