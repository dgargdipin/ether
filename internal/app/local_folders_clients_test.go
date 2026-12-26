package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type localClientsRemoteMedia struct {
	mu       sync.Mutex
	opens    []string
	searches map[int64]int
	releases map[int64]core.Release
	bodies   map[string][]byte
}

func newLocalClientsRemoteMedia() *localClientsRemoteMedia {
	m := &localClientsRemoteMedia{
		searches: map[int64]int{},
		releases: map[int64]core.Release{},
		bodies:   map[string][]byte{},
	}
	add := func(tmdbID int64, relID, title string, year int) {
		body := append([]byte("REMOTE-RELEASE-BYTES-"+relID+"-"), bytes.Repeat([]byte("R"), 6<<20)...)
		m.releases[tmdbID] = core.Release{
			ID:       relID,
			GUID:     relID,
			Indexer:  "remote fixture",
			Name:     fmt.Sprintf("%s.%d.720p.WEB-DL.H264.AAC", strings.ReplaceAll(title, " ", "."), year),
			Size:     int64(len(body)),
			TitleIDs: core.IDs{TMDB: tmdbID},
			Info: core.ReleaseInfo{
				Title:      title,
				Year:       year,
				Height:     720,
				Source:     core.SourceWEBDL,
				VideoCodec: "h264",
				AudioCodec: "aac",
				Container:  "mp4",
			},
		}
		m.bodies[relID] = body
	}
	add(603, "remote-matrix-720p", "The Matrix", 1999)
	add(27205, "remote-inception-720p", "Inception", 2010)
	return m
}

func (m *localClientsRemoteMedia) Name() string { return "remote fixture" }

func (m *localClientsRemoteMedia) Search(_ context.Context, q core.SearchRequest) ([]core.Release, error) {
	m.mu.Lock()
	m.searches[q.IDs.TMDB]++
	rel, ok := m.releases[q.IDs.TMDB]
	m.mu.Unlock()
	if !ok || q.Type != core.TypeMovie {
		return nil, nil
	}
	return []core.Release{rel}, nil
}

func (m *localClientsRemoteMedia) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	m.mu.Lock()
	body, ok := m.bodies[r.ID]
	m.mu.Unlock()
	if !ok {
		return nil, core.ErrNotFound
	}
	return append([]byte(nil), body...), nil
}

func (m *localClientsRemoteMedia) Check(context.Context, []byte) (bool, error) { return true, nil }
func (m *localClientsRemoteMedia) CheckRelease(context.Context, string, []byte) (bool, error) {
	return true, nil
}

func (m *localClientsRemoteMedia) Open(_ context.Context, releaseID string, nzb []byte) (core.MediaSource, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opens = append(m.opens, releaseID)
	body, ok := m.bodies[releaseID]
	if !ok || len(nzb) == 0 {
		return nil, core.ErrNotFound
	}
	return &operabilitySource{id: releaseID, body: body}, nil
}

func (m *localClientsRemoteMedia) Prefetch(context.Context, string, []byte, int64, int64) error {
	return nil
}

func (m *localClientsRemoteMedia) opensCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.opens)
}

func (m *localClientsRemoteMedia) searchesOf(tmdbID int64) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.searches[tmdbID]
}

// noRequestProbeTranscoder fails if any client browse, detail, or playback
// path attempts a request-time media probe instead of using stored
// local_files.probe data.
type noRequestProbeTranscoder struct {
	operabilityTranscoder
	probes atomic.Int32
}

func (t *noRequestProbeTranscoder) Probe(_ context.Context, input string) (*core.MediaInfo, error) {
	t.probes.Add(1)
	return nil, fmt.Errorf("unexpected request-time transcoder probe for %q", input)
}

type localClientsSearcher struct{}

func (localClientsSearcher) Search(_ context.Context, query string, _ int, kind string) ([]identify.Candidate, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	switch {
	case kind == "movie" && strings.Contains(q, "matrix"):
		return []identify.Candidate{{IDs: identify.IDs{TMDB: 603, IMDB: "tt0133093"}, Title: "The Matrix", Year: 1999, Kind: "movie"}}, nil
	case kind == "movie" && strings.Contains(q, "fight club"):
		return []identify.Candidate{{IDs: identify.IDs{TMDB: 550, IMDB: "tt0137523"}, Title: "Fight Club", Year: 1999, Kind: "movie"}}, nil
	case (kind == "tv" || kind == "show") && strings.Contains(q, "breaking bad"):
		return []identify.Candidate{{IDs: identify.IDs{TMDB: 1396, TVDB: 81189, IMDB: "tt0903747"}, Title: "Breaking Bad", Year: 2008, Kind: "tv"}}, nil
	default:
		return nil, nil
	}
}

func (localClientsSearcher) EpisodeExists(_ context.Context, ids identify.IDs, season, episode int) (bool, bool) {
	if ids.TMDB == 1396 && season == 1 {
		return episode == 1 || episode == 2, true
	}
	return false, false
}

type localClientsTMDB struct {
	searchDown
}

func (localClientsTMDB) MovieDetails(_ context.Context, id int64) (*tmdb.MovieDetails, error) {
	switch id {
	case 603:
		return &tmdb.MovieDetails{
			Movie: tmdb.Movie{
				ID:          603,
				Title:       "The Matrix",
				Overview:    "A computer hacker learns about the true nature of reality.",
				ReleaseDate: "1999-03-31",
				Popularity:  120,
				VoteAverage: 8.7,
				VoteCount:   25000,
			},
			Runtime: 136,
			IMDBID:  "tt0133093",
		}, nil
	case 550:
		return &tmdb.MovieDetails{
			Movie: tmdb.Movie{
				ID:          550,
				Title:       "Fight Club",
				Overview:    "An insomniac office worker and a devil-may-care soap maker form an underground fight club.",
				ReleaseDate: "1999-10-15",
				Popularity:  110,
				VoteAverage: 8.4,
				VoteCount:   24000,
			},
			Runtime: 139,
			IMDBID:  "tt0137523",
		}, nil
	case 27205:
		return &tmdb.MovieDetails{
			Movie: tmdb.Movie{
				ID:          27205,
				Title:       "Inception",
				Overview:    "A thief who steals corporate secrets through dream-sharing technology.",
				ReleaseDate: "2010-07-16",
				Popularity:  130,
				VoteAverage: 8.4,
				VoteCount:   32000,
			},
			Runtime: 148,
			IMDBID:  "tt1375666",
		}, nil
	default:
		return nil, errMetadataDown
	}
}

func (localClientsTMDB) TVDetails(_ context.Context, id int64) (*tmdb.TVDetails, error) {
	if id != 1396 {
		return nil, errMetadataDown
	}
	return &tmdb.TVDetails{
		TVShow: tmdb.TVShow{
			ID:           1396,
			Name:         "Breaking Bad",
			Overview:     "A chemistry teacher diagnosed with inoperable lung cancer turns to manufacturing methamphetamine.",
			FirstAirDate: "2008-01-20",
			Popularity:   150,
			VoteAverage:  8.9,
			VoteCount:    14000,
		},
		Status:           "Ended",
		EpisodeRunTime:   []int{47},
		NumberOfSeasons:  1,
		NumberOfEpisodes: 2,
		LastAirDate:      "2008-01-27",
		Seasons: []tmdb.SeasonSummary{
			{
				ID:           3572,
				Name:         "Season 1",
				SeasonNumber: 1,
				EpisodeCount: 2,
				AirDate:      "2008-01-20",
			},
		},
	}, nil
}

func (localClientsTMDB) SeasonDetails(_ context.Context, tvID int64, season int) (*tmdb.SeasonDetails, error) {
	if tvID != 1396 || season != 1 {
		return nil, errMetadataDown
	}
	rt1, rt2 := 58, 48
	return &tmdb.SeasonDetails{
		ID:           3572,
		Name:         "Season 1",
		SeasonNumber: 1,
		AirDate:      "2008-01-20",
		Episodes: []tmdb.Episode{
			{
				ID:            62085,
				ShowID:        1396,
				Name:          "Pilot",
				Overview:      "Walter White enters the meth trade.",
				SeasonNumber:  1,
				EpisodeNumber: 1,
				AirDate:       "2008-01-20",
				Runtime:       &rt1,
				VoteAverage:   8.5,
				VoteCount:     500,
			},
			{
				ID:            62086,
				ShowID:        1396,
				Name:          "Cat's in the Bag...",
				Overview:      "Walt and Jesse clean up the aftermath.",
				SeasonNumber:  1,
				EpisodeNumber: 2,
				AirDate:       "2008-01-27",
				Runtime:       &rt2,
				VoteAverage:   8.3,
				VoteCount:     450,
			},
		},
	}, nil
}

func (localClientsTMDB) EpisodeExternalIDs(_ context.Context, tvID int64, season, episode int) (*tmdb.ExternalIDs, error) {
	if tvID == 1396 && season == 1 && (episode == 1 || episode == 2) {
		return &tmdb.ExternalIDs{TVDBID: 349232 + int64(episode)}, nil
	}
	return nil, errMetadataDown
}

func writeTimedFixtureFile(t *testing.T, root, rel string, data []byte, mtime time.Time) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(full, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	// Scan probes use the resolved filesystem path (including macOS /var aliases).
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func makeTinyMP4Bytes(t *testing.T, ffmpegPath string) []byte {
	t.Helper()
	if ffmpegPath == "" {
		return bytes.Repeat([]byte("MP4F"), 1024)
	}
	out := filepath.Join(t.TempDir(), "tiny.mp4")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(
		ctx,
		ffmpegPath,
		"-nostdin",
		"-hide_banner",
		"-loglevel", "error",
		"-y",
		"-f", "lavfi",
		"-i", "color=c=crimson:s=64x64:d=2",
		"-frames:v", "6",
		"-c:v", "mpeg4",
		"-f", "mp4",
		"-movflags", "+faststart",
		out,
	)
	if raw, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg tiny mp4 failed: %v (%s)", err, raw)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestLocalFoldersClientsEndToEnd(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	cfg, err := config.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}

	ffmpegPath, _ := exec.LookPath("ffmpeg")
	configuredFFmpeg := ffmpegPath
	if configuredFFmpeg == "" {
		configuredFFmpeg = "/nonexistent/ffmpeg"
	}

	remoteMedia := newLocalClientsRemoteMedia()
	transcoder := &noRequestProbeTranscoder{
		operabilityTranscoder: operabilityTranscoder{max: 4},
	}

	localRootDir := t.TempDir()
	arrRootDir := t.TempDir()
	arrServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(arrServer.Close)
	arrRow := config.ArrIntegration{
		ID:     "radarr-local",
		Kind:   "radarr",
		Name:   "Radarr",
		URL:    arrServer.URL,
		APIKey: "radarr-test-key",
		ArrSyncSettings: config.ArrSyncSettings{
			ArrPath:   "/radarr-movies",
			EtherPath: arrRootDir,
		},
	}
	if err := arrRow.Normalize(); err != nil {
		t.Fatal(err)
	}

	if err := cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Plex.Token = "test-owner"
		// Poison FFprobePath so any accidental request-time ffprobe fails.
		c.Transcode.FFmpegPath = configuredFFmpeg
		c.Transcode.FFprobePath = "/nonexistent/poisoned-ffprobe"
		c.Server.MaxStreams = 8
		c.Server.DefaultStreamLimit = 8
		c.ArrIntegrations = []config.ArrIntegration{arrRow}
		c.Frontends = map[string]config.Frontend{
			"plex":     {Enabled: true},
			"jellyfin": {Enabled: true, Settings: map[string]any{"port": float64(18296), "discovery": false}},
			"emby":     {Enabled: true, Settings: map[string]any{"port": float64(18297), "discovery": false}},
			"vela":     {Enabled: true},
		}
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].MinSizeMBPerMin = 0
			c.Quality.Profiles[i].MaxSizeMBPerMin = 0
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Poison process-level localFFprobe cache as well so probeLocalFile cannot
	// shell out to system ffprobe during client requests.
	localFFprobeMu.Lock()
	prevProbePath, prevProbeErr := localFFprobePath, localFFprobeErr
	localFFprobePath, localFFprobeErr = "", errors.New("poisoned ffprobe")
	localFFprobeMu.Unlock()
	t.Cleanup(func() {
		localFFprobeMu.Lock()
		localFFprobePath, localFFprobeErr = prevProbePath, prevProbeErr
		localFFprobeMu.Unlock()
	})

	a, err := New(ctx, Options{
		DataDir:           dataDir,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		FixtureMedia:      remoteMedia,
		FixtureTranscoder: transcoder,
		plextvHTTP:        &http.Client{Transport: fakePlexTVTransport{}},
		diskUsage:         func() (int64, int64, error) { return 1 << 40, 1 << 39, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)

	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	userGUID, err := ids.GUID(ids.User, owner.ID)
	if err != nil {
		t.Fatal(err)
	}

	a.catalog.SetTMDB(localClientsTMDB{})
	// Seed 90 settled (2021) global catalogue movies and 90 shows with higher
	// popularity/rating so Home's 6 deduplicated lead rows + utility rows (~72
	// slots) are filled by global items rather than deduplicating our local
	// library items out of the library's own Recently Added row.
	seedGenres := [][]string{{"Action", "Sci-Fi"}, {"Drama", "Thriller"}, {"Comedy"}, {"Crime", "Mystery"}}
	for i := 1; i <= 90; i++ {
		relDate := time.Date(2021, time.January, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i)
		genres := seedGenres[i%len(seedGenres)]
		globalMovie := core.Title{
			Key:           core.MovieKey(int64(90000 + i)),
			Type:          core.TypeMovie,
			Title:         fmt.Sprintf("Global Catalogue Movie %03d", i),
			Year:          2021,
			Released:      relDate,
			ContentRating: "PG-13",
			Genres:        genres,
			Popularity:    500,
			VoteCount:     80000,
			Rating:        9.5,
		}
		if err := a.catalog.UpsertTitle(ctx, globalMovie, true); err != nil {
			t.Fatal(err)
		}
		globalShow := core.Title{
			Key:           core.ShowKey(int64(91000 + i)),
			Type:          core.TypeShow,
			Title:         fmt.Sprintf("Global Catalogue Show %03d", i),
			Year:          2021,
			Released:      relDate,
			ContentRating: "TV-14",
			Genres:        genres,
			Popularity:    500,
			VoteCount:     80000,
			Rating:        9.5,
		}
		if err := a.catalog.UpsertTitle(ctx, globalShow, true); err != nil {
			t.Fatal(err)
		}
	}

	// Build shared temp-root fixture:
	// - 2 movies (The Matrix 4K DV/HDR/Atmos/DTS:X + .en.srt sidecar; Fight Club 1080p)
	// - 1 show (Breaking Bad) with 2 episodes (S01E01, S01E02)
	// - 3 personal videos nested in 2 folders (Family/2019/Birthday.mp4, Family/2019/Reunion.mp4, Trips/Roadtrip.mp4)
	// - 1 Arr-managed file (Inception in Radarr root)
	now := time.Now().UTC().Truncate(time.Second)
	settledOld := now.Add(-72 * time.Hour)

	// Matched media payloads exceed resolver's 5 MiB implausibly-small floor.
	matrixBytes := append([]byte("LOCAL-MATRIX-4K-DV-ATMOS-PAYLOAD-"), bytes.Repeat([]byte("M"), 6<<20)...)
	matrixSRTBytes := []byte("1\n00:00:01,000 --> 00:00:03,000\nWake up, Neo.\n")
	fightClubBytes := append([]byte("LOCAL-FIGHT-CLUB-1080P-PAYLOAD-"), bytes.Repeat([]byte("F"), 6<<20)...)
	bbE1Bytes := append([]byte("LOCAL-BREAKING-BAD-S01E01-PAYLOAD-"), bytes.Repeat([]byte("1"), 6<<20)...)
	bbE2Bytes := append([]byte("LOCAL-BREAKING-BAD-S01E02-PAYLOAD-"), bytes.Repeat([]byte("2"), 6<<20)...)
	arrInceptionBytes := append([]byte("LOCAL-ARR-INCEPTION-PAYLOAD-"), bytes.Repeat([]byte("A"), 6<<20)...)
	personalMP4Bytes := makeTinyMP4Bytes(t, ffmpegPath)

	matrixPath := writeTimedFixtureFile(t, localRootDir, "The Matrix (1999)/The Matrix (1999).mkv", matrixBytes, settledOld)
	writeTimedFixtureFile(t, localRootDir, "The Matrix (1999)/The Matrix (1999).en.srt", matrixSRTBytes, settledOld)
	fightClubPath := writeTimedFixtureFile(t, localRootDir, "Fight Club (1999)/Fight Club (1999).mp4", fightClubBytes, settledOld)
	bbE1Path := writeTimedFixtureFile(t, localRootDir, "Breaking Bad (2008)/Season 01/Breaking Bad - S01E01 - Pilot.mkv", bbE1Bytes, settledOld)
	bbE2Path := writeTimedFixtureFile(t, localRootDir, "Breaking Bad (2008)/Season 01/Breaking Bad - S01E02 - Cat's in the Bag.mkv", bbE2Bytes, settledOld)

	birthdayPath := writeTimedFixtureFile(t, localRootDir, "Family/2019/Birthday.mp4", personalMP4Bytes, now.Add(-2*time.Hour))
	reunionPath := writeTimedFixtureFile(t, localRootDir, "Family/2019/Reunion.mp4", personalMP4Bytes, now.Add(-3*time.Hour))
	roadtripPath := writeTimedFixtureFile(t, localRootDir, "Trips/Roadtrip.mp4", personalMP4Bytes, now.Add(-4*time.Hour))

	arrInceptionPath := writeTimedFixtureFile(t, arrRootDir, "Inception (2010)/Inception (2010).mkv", arrInceptionBytes, settledOld)
	seedArrSnapshot(t, a, arrRow, collections.ArrItem{
		ID:      101,
		TMDB:    27205,
		IMDB:    "tt1375666",
		HasFile: true,
		Path:    "/radarr-movies/Inception (2010)",
		MovieFile: collections.ArrFile{
			RelativePath: "Inception (2010).mkv",
			Size:         int64(len(arrInceptionBytes)),
		},
	}, core.MovieKey(27205))

	bTrue := true
	probesByPath := map[string]localmedia.Probe{
		filepath.Clean(matrixPath): localmedia.NewProbe(core.MediaInfo{
			Container:      "matroska",
			Duration:       136 * time.Minute,
			Size:           int64(len(matrixBytes)),
			FileSize:       int64(len(matrixBytes)),
			BitrateKbps:    55000,
			ChaptersProbed: true,
			Chapters: []core.Chapter{
				{ID: 1, Title: "Chapter 1", Start: 0, End: 10 * time.Minute},
				{ID: 2, Title: "Chapter 2", Start: 10 * time.Minute, End: 136 * time.Minute},
			},
			Streams: []core.StreamInfo{
				{
					Index:                      0,
					Type:                       "video",
					Codec:                      "hevc",
					Profile:                    "Main 10",
					Width:                      3840,
					Height:                     2160,
					BitDepth:                   10,
					ColorPrimaries:             "bt2020",
					ColorTransfer:              "smpte2084",
					ColorSpace:                 "bt2020nc",
					DolbyVision:                true,
					DolbyVisionProfile:         8,
					DolbyVisionLevel:           6,
					DolbyVisionBLPresent:       &bTrue,
					DolbyVisionCompatibilityID: 1,
					FrameRate:                  23.976,
					Default:                    true,
				},
				{
					Index:         1,
					Type:          "audio",
					Codec:         "truehd",
					Profile:       "Dolby TrueHD + Dolby Atmos",
					Channels:      8,
					ChannelLayout: "7.1",
					Language:      "eng",
					Title:         "TrueHD 7.1 Atmos",
					Default:       true,
				},
				{
					Index:         2,
					Type:          "audio",
					Codec:         "dts",
					Profile:       "DTS-HD MA + DTS:X",
					Channels:      8,
					ChannelLayout: "7.1",
					Language:      "jpn",
					Title:         "DTS:X 7.1",
				},
				{
					Index:    3,
					Type:     "subtitle",
					Codec:    "subrip",
					Language: "fra",
					Title:    "French",
				},
			},
		}),
		filepath.Clean(fightClubPath): localmedia.NewProbe(core.MediaInfo{
			Container:   "mp4",
			Duration:    139 * time.Minute,
			Size:        int64(len(fightClubBytes)),
			FileSize:    int64(len(fightClubBytes)),
			BitrateKbps: 12000,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Profile: "High", Width: 1920, Height: 1080, BitDepth: 8, Default: true},
				{Index: 1, Type: "audio", Codec: "aac", Channels: 6, ChannelLayout: "5.1", Language: "eng", Default: true},
			},
		}),
		filepath.Clean(bbE1Path): localmedia.NewProbe(core.MediaInfo{
			Container:   "matroska",
			Duration:    58 * time.Minute,
			Size:        int64(len(bbE1Bytes)),
			FileSize:    int64(len(bbE1Bytes)),
			BitrateKbps: 10000,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "hevc", Width: 1920, Height: 1080, BitDepth: 10, Default: true},
				{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, ChannelLayout: "5.1", Language: "eng", Default: true},
			},
		}),
		filepath.Clean(bbE2Path): localmedia.NewProbe(core.MediaInfo{
			Container:   "matroska",
			Duration:    48 * time.Minute,
			Size:        int64(len(bbE2Bytes)),
			FileSize:    int64(len(bbE2Bytes)),
			BitrateKbps: 9500,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "hevc", Width: 1920, Height: 1080, BitDepth: 10, Default: true},
				{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, ChannelLayout: "5.1", Language: "eng", Default: true},
			},
		}),
		filepath.Clean(birthdayPath): localmedia.NewProbe(core.MediaInfo{
			Container:   "mp4",
			Duration:    10 * time.Second,
			Size:        int64(len(personalMP4Bytes)),
			FileSize:    int64(len(personalMP4Bytes)),
			BitrateKbps: 1500,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "mpeg4", Width: 64, Height: 64, Default: true},
			},
		}),
		filepath.Clean(reunionPath): localmedia.NewProbe(core.MediaInfo{
			Container:   "mp4",
			Duration:    10 * time.Second,
			Size:        int64(len(personalMP4Bytes)),
			FileSize:    int64(len(personalMP4Bytes)),
			BitrateKbps: 1500,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "mpeg4", Width: 64, Height: 64, Default: true},
			},
		}),
		filepath.Clean(roadtripPath): localmedia.NewProbe(core.MediaInfo{
			Container:   "mp4",
			Duration:    20 * time.Minute,
			Size:        int64(len(personalMP4Bytes)),
			FileSize:    int64(len(personalMP4Bytes)),
			BitrateKbps: 1500,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "mpeg4", Width: 64, Height: 64, Default: true},
			},
		}),
		filepath.Clean(arrInceptionPath): localmedia.NewProbe(core.MediaInfo{
			Container:   "matroska",
			Duration:    148 * time.Minute,
			Size:        int64(len(arrInceptionBytes)),
			FileSize:    int64(len(arrInceptionBytes)),
			BitrateKbps: 18000,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Profile: "High", Width: 1920, Height: 1080, BitDepth: 8, Default: true},
				{Index: 1, Type: "audio", Codec: "eac3", Channels: 6, ChannelLayout: "5.1", Language: "eng", Default: true},
			},
		}),
	}

	svc := a.localMediaService()
	localLib, err := a.libraries.CreateLocalFolders(ctx, "Home Media", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	// Test library membership independently of Home overlap. Earlier playback
	// requests can legitimately put these same titles on the viewer's Home.
	pageKey := core.LibraryPage(localLib.ID, a.libraryRowsTab(ctx, localLib.ID))
	page, _ := a.personalize.Page(ctx, pageKey)
	skipHome := false
	page.SkipHome = &skipHome
	if _, err := a.personalize.SavePage(ctx, page); err != nil {
		t.Fatal(err)
	}
	localRoot, err := svc.CreateRoot(ctx, localLib.ID, localRootDir)
	if err != nil {
		t.Fatal(err)
	}
	arrLib, err := a.libraries.CreateLocalFolders(ctx, "Movies on disk", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	arrLocalRoot, err := svc.CreateRoot(ctx, arrLib.ID, arrRootDir)
	if err != nil {
		t.Fatal(err)
	}

	searcher := localClientsSearcher{}
	var ingestProbeAllowed atomic.Bool
	ingestProbeAllowed.Store(true)
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{
		Searcher:       searcher,
		EpisodeChecker: searcher.EpisodeExists,
		ArrForRoot:     a.localArrForRoot,
		Materialize:    a.materializeLocalTitles,
		SettleAge:      time.Millisecond,
		ProbeFile: func(_ context.Context, absPath string) (localmedia.Probe, error) {
			if !ingestProbeAllowed.Load() {
				return localmedia.Probe{}, fmt.Errorf("ProbeFile called outside ingest scan for %q", absPath)
			}
			p, ok := probesByPath[filepath.Clean(absPath)]
			if !ok {
				return localmedia.Probe{}, fmt.Errorf("missing fixture probe for %q", absPath)
			}
			return p, nil
		},
	})
	if _, err := runner.ScanRoot(ctx, strconv.FormatInt(localRoot.ID, 10)); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.ScanRoot(ctx, strconv.FormatInt(arrLocalRoot.ID, 10)); err != nil {
		t.Fatal(err)
	}
	// Arr files acquire their stored stream details through playback preparation.
	arrFiles, err := svc.ListFilesInDir(ctx, arrLocalRoot.ID, "Inception (2010)")
	if err != nil || len(arrFiles) != 1 {
		t.Fatalf("Arr fixture files: %v, %v", arrFiles, err)
	}
	if err := runner.EnsureProbed(ctx, arrFiles[0].ID); err != nil {
		t.Fatal(err)
	}
	ingestProbeAllowed.Store(false)

	// Verify personal posters cache has zero extracted JPEGs after ingest scan.
	posterCacheDir := filepath.Join(dataDir, "cache", "personal-posters")
	assertPosterCacheEmpty := func(stage string) {
		t.Helper()
		entries, err := os.ReadDir(posterCacheDir)
		if err != nil {
			if os.IsNotExist(err) {
				return
			}
			t.Fatalf("%s: read poster cache: %v", stage, err)
		}
		for _, e := range entries {
			if strings.HasSuffix(strings.ToLower(e.Name()), ".jpg") {
				t.Fatalf("%s: unexpected extracted poster %q before image request", stage, e.Name())
			}
		}
	}
	assertPosterCacheEmpty("after ingest scan")

	// Look up personal file IDs for key assertions.
	personal2019Files, err := svc.ListFilesInDir(ctx, localRoot.ID, "Family/2019")
	if err != nil || len(personal2019Files) != 2 {
		t.Fatalf("Family/2019 files = %+v, err=%v", personal2019Files, err)
	}
	tripsFiles, err := svc.ListFilesInDir(ctx, localRoot.ID, "Trips")
	if err != nil || len(tripsFiles) != 1 {
		t.Fatalf("Trips files = %+v, err=%v", tripsFiles, err)
	}
	var birthdayFile, reunionFile localmedia.File
	for _, f := range personal2019Files {
		switch filepath.Base(f.RelPath) {
		case "Birthday.mp4":
			birthdayFile = f
		case "Reunion.mp4":
			reunionFile = f
		}
	}
	roadtripFile := tripsFiles[0]
	if birthdayFile.ID == 0 || reunionFile.ID == 0 || roadtripFile.ID == 0 {
		t.Fatalf("missing personal files: birthday=%+v reunion=%+v roadtrip=%+v", birthdayFile, reunionFile, roadtripFile)
	}
	birthdayKey := core.LocalKey(birthdayFile.ID)
	roadtripKey := core.LocalKey(roadtripFile.ID)

	matrixKey := core.MovieKey(603)
	fightClubKey := core.MovieKey(550)
	inceptionKey := core.MovieKey(27205)
	bbShowKey := core.ShowKey(1396)
	bbSeason1Key := core.SeasonKey(1396, 1)
	bbE1Key := core.EpisodeKey(1396, 1, 1)
	bbE2Key := core.EpisodeKey(1396, 1, 2)

	// Boot real HTTP server with Plex, Jellyfin, Emby, and Vela mounted.
	server := httptest.NewServer(a.Handler())
	t.Cleanup(server.Close)
	a.frontends.start(ctx, server.Listener.Addr())
	t.Cleanup(a.frontends.stop)

	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	jfToken, err := grants.Issue(ctx, owner.ID, nil, "jellyfin", core.Device{ID: "dev-jf"})
	if err != nil {
		t.Fatal(err)
	}
	emToken, err := grants.Issue(ctx, owner.ID, nil, "emby", core.Device{ID: "dev-emby"})
	if err != nil {
		t.Fatal(err)
	}

	httpClient := server.Client()
	var idemSeq atomic.Int64
	doReq := func(method, path, body string, headers map[string]string) (int, http.Header, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if body != "" && (strings.HasPrefix(body, "{") || strings.HasPrefix(body, "[")) && req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if method == http.MethodPost && strings.HasPrefix(path, "/vela/v0/") && req.Header.Get("Idempotency-Key") == "" {
			req.Header.Set("Idempotency-Key", fmt.Sprintf("idem-%d", idemSeq.Add(1)))
		}
		res, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, res.Header.Clone(), raw
	}

	plexHeaders := map[string]string{
		"X-Plex-Token":              "test-owner",
		"X-Plex-Client-Identifier":  "plex-client-w6",
		"X-Plex-Session-Identifier": "plex-sess-w6",
		"X-Plex-Product":            "Plex Web",
		"Accept":                    "application/json",
	}
	plexDVHeaders := map[string]string{
		"X-Plex-Token":              "test-owner",
		"X-Plex-Client-Identifier":  "plex-atv-w6",
		"X-Plex-Session-Identifier": "plex-atv-sess-w6",
		"X-Plex-Product":            "Plex for Apple TV",
		"X-Plex-Platform":           "tvOS",
		"X-Plex-Device":             "Apple TV",
		"Accept":                    "application/json",
	}
	plexXMLHeaders := map[string]string{
		"X-Plex-Token":             "test-owner",
		"X-Plex-Client-Identifier": "plex-client-w6",
		"Accept":                   "application/xml",
	}
	jfHeaders := map[string]string{
		"Authorization": `MediaBrowser Client="Jellyfin Web", Device="Browser", DeviceId="dev-jf", Version="10.9.0", Token="` + jfToken + `"`,
	}
	emHeaders := map[string]string{
		"X-Emby-Token":     emToken,
		"X-Emby-Device-Id": "dev-emby",
	}

	velaDev := core.Device{ID: "dev-vela"}
	velaToken, err := grants.Issue(ctx, owner.ID, nil, "vela", velaDev)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grants.IssueRefresh(ctx, "vela", velaToken, velaDev); err != nil {
		t.Fatal(err)
	}
	velaHeaders := map[string]string{
		"Authorization":    "Bearer " + velaToken,
		"X-Vela-Device-Id": "dev-vela",
	}

	localLibIDStr := strconv.FormatInt(int64(localLib.ID), 10)
	localLibGUID, err := ids.GUID(ids.View, int64(localLib.ID))
	if err != nil {
		t.Fatal(err)
	}
	matrixGUID := ids.RatingKeyGUID(matrixKey)
	inceptionGUID := ids.RatingKeyGUID(inceptionKey)
	bbShowGUID := ids.RatingKeyGUID(bbShowKey)
	birthdayGUID := ids.RatingKeyGUID(birthdayKey)
	roadtripGUID := ids.RatingKeyGUID(roadtripKey)

	var plexBirthdayThumb string
	var velaReunionPosterURL string

	t.Run("plex", func(t *testing.T) {
		// 1. /library/sections lists Home Media (type="movie") and /library/sections/{id} includes {"folder", "By Folder"}.
		code, _, raw := doReq(http.MethodGet, "/library/sections", "", plexHeaders)
		if code != http.StatusOK {
			t.Fatalf("/library/sections: %d %s", code, raw)
		}
		var sectionsDoc struct {
			MediaContainer struct {
				Directory []struct {
					Key   string `json:"key"`
					Title string `json:"title"`
					Type  string `json:"type"`
				} `json:"Directory"`
			} `json:"MediaContainer"`
		}
		if err := json.Unmarshal(raw, &sectionsDoc); err != nil {
			t.Fatal(err)
		}
		foundSection := false
		for _, d := range sectionsDoc.MediaContainer.Directory {
			if d.Key == localLibIDStr && d.Title == "Home Media" {
				if d.Type != "movie" {
					t.Fatalf("plex section type = %q, want movie", d.Type)
				}
				foundSection = true
			}
		}
		if !foundSection {
			t.Fatalf("Home Media section %s missing from /library/sections: %s", localLibIDStr, raw)
		}

		code, _, raw = doReq(http.MethodGet, "/library/sections/"+localLibIDStr, "", plexHeaders)
		if code != http.StatusOK {
			t.Fatalf("/library/sections/%s: %d %s", localLibIDStr, code, raw)
		}
		var secIndex struct {
			MediaContainer struct {
				Directory []struct {
					Key   string `json:"key"`
					Title string `json:"title"`
				} `json:"Directory"`
			} `json:"MediaContainer"`
		}
		if err := json.Unmarshal(raw, &secIndex); err != nil {
			t.Fatal(err)
		}
		hasByFolder := false
		for _, d := range secIndex.MediaContainer.Directory {
			if d.Key == "folder" && d.Title == "By Folder" {
				hasByFolder = true
			}
		}
		if !hasByFolder {
			t.Fatalf("missing By Folder directory in /library/sections/%s: %s", localLibIDStr, raw)
		}

		// 2. Browse /all and type=1|2|3|4 lists matched movies, shows, seasons, and episodes; show/season children work.
		type plexListDoc struct {
			MediaContainer struct {
				Metadata []struct {
					RatingKey string `json:"ratingKey"`
					Title     string `json:"title"`
					Type      string `json:"type"`
					Thumb     string `json:"thumb"`
					Key       string `json:"key"`
				} `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		getRatingKeys := func(path string) ([]string, plexListDoc) {
			t.Helper()
			c, _, b := doReq(http.MethodGet, path, "", plexHeaders)
			if c != http.StatusOK {
				t.Fatalf("GET %s -> %d %s", path, c, b)
			}
			var doc plexListDoc
			if err := json.Unmarshal(b, &doc); err != nil {
				t.Fatalf("decode %s: %v (%s)", path, err, b)
			}
			out := make([]string, 0, len(doc.MediaContainer.Metadata))
			for _, m := range doc.MediaContainer.Metadata {
				out = append(out, m.RatingKey)
			}
			return out, doc
		}

		allKeys, _ := getRatingKeys("/library/sections/" + localLibIDStr + "/all")
		for _, want := range []core.RatingKey{matrixKey, fightClubKey, bbShowKey} {
			if !slices.Contains(allKeys, want.String()) {
				t.Fatalf("/all keys %v missing %s", allKeys, want.String())
			}
		}
		if slices.Contains(allKeys, birthdayKey.String()) {
			t.Fatalf("/all leaked personal video %s: %v", birthdayKey.String(), allKeys)
		}

		movieKeys, _ := getRatingKeys("/library/sections/" + localLibIDStr + "/all?type=1")
		if len(movieKeys) != 2 || !slices.Contains(movieKeys, matrixKey.String()) || !slices.Contains(movieKeys, fightClubKey.String()) {
			t.Fatalf("type=1 keys = %v, want 2 matched movies", movieKeys)
		}
		showKeys, _ := getRatingKeys("/library/sections/" + localLibIDStr + "/all?type=2")
		if len(showKeys) != 1 || showKeys[0] != bbShowKey.String() {
			t.Fatalf("type=2 keys = %v, want [%s]", showKeys, bbShowKey.String())
		}
		seasonKeys, _ := getRatingKeys("/library/sections/" + localLibIDStr + "/all?type=3")
		if len(seasonKeys) != 1 || seasonKeys[0] != bbSeason1Key.String() {
			t.Fatalf("type=3 keys = %v, want [%s]", seasonKeys, bbSeason1Key.String())
		}
		epKeys, _ := getRatingKeys("/library/sections/" + localLibIDStr + "/all?type=4")
		if len(epKeys) != 2 || !slices.Contains(epKeys, bbE1Key.String()) || !slices.Contains(epKeys, bbE2Key.String()) {
			t.Fatalf("type=4 keys = %v, want 2 episodes", epKeys)
		}

		showChildren, _ := getRatingKeys("/library/metadata/" + bbShowKey.String() + "/children")
		if !slices.Contains(showChildren, bbSeason1Key.String()) {
			t.Fatalf("show children %v missing season 1 (%s)", showChildren, bbSeason1Key.String())
		}
		seasonChildren, _ := getRatingKeys("/library/metadata/" + bbSeason1Key.String() + "/children")
		if len(seasonChildren) != 2 || !slices.Contains(seasonChildren, bbE1Key.String()) || !slices.Contains(seasonChildren, bbE2Key.String()) {
			t.Fatalf("season children = %v, want 2 episodes", seasonChildren)
		}

		// 3. /library/metadata/<matrixKey> reports stored probe facts + external sidecar .srt.
		// Query with DV-capable Apple TV headers so Dolby Vision Profile 8 + HDR10 transfer are reported in full.
		code, _, raw = doReq(http.MethodGet, "/library/metadata/"+matrixKey.String(), "", plexDVHeaders)
		if code != http.StatusOK {
			t.Fatalf("/library/metadata/%s: %d %s", matrixKey.String(), code, raw)
		}
		var metaDoc struct {
			MediaContainer struct {
				Metadata []struct {
					RatingKey string `json:"ratingKey"`
					Title     string `json:"title"`
					Chapter   []struct {
						Tag string `json:"tag"`
					} `json:"Chapter"`
					Media []struct {
						Container       string `json:"container"`
						VideoCodec      string `json:"videoCodec"`
						VideoResolution string `json:"videoResolution"`
						AudioCodec      string `json:"audioCodec"`
						AudioChannels   int    `json:"audioChannels"`
						Part            []struct {
							Key    string `json:"key"`
							Stream []struct {
								StreamType           int    `json:"streamType"`
								Codec                string `json:"codec"`
								LanguageCode         string `json:"languageCode"`
								Channels             int    `json:"channels"`
								DOVIPresent          bool   `json:"DOVIPresent"`
								DOVIProfile          int    `json:"DOVIProfile"`
								ColorTrc             string `json:"colorTrc"`
								DisplayTitle         string `json:"displayTitle"`
								ExtendedDisplayTitle string `json:"extendedDisplayTitle"`
								Key                  string `json:"key"`
							} `json:"Stream"`
						} `json:"Part"`
					} `json:"Media"`
				} `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		if err := json.Unmarshal(raw, &metaDoc); err != nil {
			t.Fatal(err)
		}
		if len(metaDoc.MediaContainer.Metadata) != 1 || len(metaDoc.MediaContainer.Metadata[0].Media) == 0 {
			t.Fatalf("unexpected metadata response: %s", raw)
		}
		media0 := metaDoc.MediaContainer.Metadata[0].Media[0]
		if media0.Container != "mkv" || media0.VideoCodec != "hevc" || media0.VideoResolution != "4k" || media0.AudioCodec != "truehd" || media0.AudioChannels != 8 {
			t.Fatalf("plex Media summary mismatch: %+v", media0)
		}
		if len(media0.Part) == 0 {
			t.Fatalf("plex Part missing: %s", raw)
		}
		var sawVideoDV, sawAtmosEng, sawDTSXJpn, sawEmbeddedFra, sawExternalEngSRT bool
		var externalSubKey string
		for _, st := range media0.Part[0].Stream {
			label := strings.ToLower(st.DisplayTitle + " " + st.ExtendedDisplayTitle)
			switch st.StreamType {
			case 1:
				if st.Codec == "hevc" && st.DOVIPresent && st.DOVIProfile == 8 && st.ColorTrc == "smpte2084" {
					sawVideoDV = true
				}
			case 2:
				if st.Codec == "truehd" && st.Channels == 8 && st.LanguageCode == "eng" && strings.Contains(label, "atmos") {
					sawAtmosEng = true
				}
				if (st.Codec == "dca" || st.Codec == "dts") && st.Channels == 8 && st.LanguageCode == "jpn" && strings.Contains(label, "dts:x") {
					sawDTSXJpn = true
				}
			case 3:
				if st.LanguageCode == "fra" && st.Key == "" {
					sawEmbeddedFra = true
				}
				if st.Codec == "srt" && st.LanguageCode == "eng" && st.Key != "" {
					sawExternalEngSRT = true
					externalSubKey = st.Key
				}
			}
		}
		if !sawVideoDV || !sawAtmosEng || !sawDTSXJpn || !sawEmbeddedFra || !sawExternalEngSRT {
			t.Fatalf("plex streams incomplete (dv=%v atmos=%v dtsx=%v fra=%v extSrt=%v): %s",
				sawVideoDV, sawAtmosEng, sawDTSXJpn, sawEmbeddedFra, sawExternalEngSRT, raw)
		}

		// Fetch external sidecar subtitle over HTTP.
		subCode, _, subBytes := doReq(http.MethodGet, externalSubKey, "", plexHeaders)
		if subCode != http.StatusOK || !strings.Contains(string(subBytes), "Wake up, Neo.") {
			t.Fatalf("plex sidecar subtitle GET %s -> %d %q", externalSubKey, subCode, subBytes)
		}

		// 4. Playback picks local-file:<id> ahead of remote releases for both Local folders and Arr files.
		for _, tc := range []struct {
			name string
			key  core.RatingKey
			want []byte
		}{
			{"local-folders-matrix", matrixKey, matrixBytes},
			{"arr-managed-inception", inceptionKey, arrInceptionBytes},
		} {
			decPath := "/video/:/transcode/universal/decision?path=" + url.QueryEscape("/library/metadata/"+tc.key.String()) + "&session=plex-play-" + tc.name + "&directPlay=1&directStream=1"
			dCode, _, dBody := doReq(http.MethodGet, decPath, "", plexHeaders)
			if dCode != http.StatusOK {
				t.Fatalf("plex decision %s: %d %s", tc.name, dCode, dBody)
			}
			var decDoc struct {
				MediaContainer struct {
					Metadata []struct {
						Media []struct {
							Part []struct {
								Key string `json:"key"`
							} `json:"Part"`
						} `json:"Media"`
					} `json:"Metadata"`
				} `json:"MediaContainer"`
			}
			if err := json.Unmarshal(dBody, &decDoc); err != nil {
				t.Fatal(err)
			}
			partKey := decDoc.MediaContainer.Metadata[0].Media[0].Part[0].Key
			pCode, _, pBytes := doReq(http.MethodGet, partKey, "", plexHeaders)
			if pCode != http.StatusOK || !bytes.Equal(pBytes, tc.want) {
				t.Fatalf("plex direct play %s (%s) -> %d len=%d want len=%d", tc.name, partKey, pCode, len(pBytes), len(tc.want))
			}
		}
		if remoteMedia.opensCount() != 0 {
			t.Fatalf("plex playback opened remote release instead of local file: %v", remoteMedia.opens)
		}

		// 5. Personal folder hierarchy under /library/sections/X/folder (?parent=..., paging, XML <Directory>).
		xmlCode, _, xmlRaw := doReq(http.MethodGet, "/library/sections/"+localLibIDStr+"/folder", "", plexXMLHeaders)
		if xmlCode != http.StatusOK || !strings.Contains(string(xmlRaw), "<Directory ") || !strings.Contains(string(xmlRaw), `title="Family"`) {
			t.Fatalf("plex XML /folder missing <Directory title=\"Family\">: %d %s", xmlCode, xmlRaw)
		}

		// Verify container paging on root folders (X-Plex-Container-Start=0&X-Plex-Container-Size=1).
		pCode, _, pRaw := doReq(http.MethodGet, "/library/sections/"+localLibIDStr+"/folder?X-Plex-Container-Start=0&X-Plex-Container-Size=1", "", plexHeaders)
		if pCode != http.StatusOK {
			t.Fatalf("plex paged /folder: %d %s", pCode, pRaw)
		}
		var pagedRoot struct {
			MediaContainer struct {
				TotalSize int `json:"totalSize"`
				Size      int `json:"size"`
			} `json:"MediaContainer"`
		}
		if err := json.Unmarshal(pRaw, &pagedRoot); err != nil || pagedRoot.MediaContainer.Size != 1 || pagedRoot.MediaContainer.TotalSize != 2 {
			t.Fatalf("plex paged /folder = %+v (%s)", pagedRoot, pRaw)
		}

		_, rootFolderDoc := getRatingKeys("/library/sections/" + localLibIDStr + "/folder")
		var familyRatingKey string
		for _, m := range rootFolderDoc.MediaContainer.Metadata {
			if m.Title == "Family" {
				familyRatingKey = m.RatingKey
			}
		}
		if familyRatingKey == "" {
			t.Fatalf("Family folder missing from /folder: %+v", rootFolderDoc)
		}

		_, familySubDoc := getRatingKeys("/library/sections/" + localLibIDStr + "/folder?parent=" + familyRatingKey)
		if len(familySubDoc.MediaContainer.Metadata) != 1 || familySubDoc.MediaContainer.Metadata[0].Title != "2019" {
			t.Fatalf("Family children = %+v, want [2019]", familySubDoc.MediaContainer.Metadata)
		}
		y2019Key := familySubDoc.MediaContainer.Metadata[0].RatingKey

		_, leavesDoc := getRatingKeys("/library/sections/" + localLibIDStr + "/folder?parent=" + y2019Key)
		if len(leavesDoc.MediaContainer.Metadata) != 2 {
			t.Fatalf("2019 children = %+v, want 2 personal videos", leavesDoc.MediaContainer.Metadata)
		}
		for _, item := range leavesDoc.MediaContainer.Metadata {
			if item.Title == "" || item.Thumb == "" || item.Type != "movie" {
				t.Fatalf("personal item missing title/thumb/type: %+v", item)
			}
			if item.RatingKey == birthdayKey.String() {
				plexBirthdayThumb = item.Thumb
			}
		}
		if plexBirthdayThumb == "" {
			t.Fatalf("Birthday personal video not found in 2019 folder: %+v", leavesDoc.MediaContainer.Metadata)
		}
	})

	t.Run("home_videos_web", func(t *testing.T) {
		for _, legacy := range []bool{true, false} {
			name := "New Home Videos"
			present := libraries.DefaultCataloguePresentations(core.TypeHomeVideo)
			if legacy {
				name = "Existing Home Videos"
				present.MediaBrowser.CollectionType = "movies"
			} else if present.MediaBrowser.CollectionType != "homevideos" {
				t.Fatalf("new library default = %q", present.MediaBrowser.CollectionType)
			}
			lib, err := a.libraries.Create(ctx, name, core.TypeHomeVideo, nil, "", present, libraries.WithCatalogueSources([]string{}))
			if err != nil {
				t.Fatal(err)
			}
			rootDir := t.TempDir()
			clip := writeTimedFixtureFile(t, rootDir, "Birthday.mp4", personalMP4Bytes, settledOld)
			probesByPath[filepath.Clean(clip)] = probesByPath[filepath.Clean(birthdayPath)]
			root, err := svc.CreateRoot(ctx, lib.ID, rootDir)
			if err != nil {
				t.Fatal(err)
			}
			ingestProbeAllowed.Store(true)
			_, err = runner.ScanRoot(ctx, strconv.FormatInt(root.ID, 10))
			ingestProbeAllowed.Store(false)
			if err != nil {
				t.Fatal(err)
			}
			libGUID, err := ids.GUID(ids.View, int64(lib.ID))
			if err != nil {
				t.Fatal(err)
			}
			for _, client := range []struct {
				prefix, views string
				headers       map[string]string
			}{
				{"/jellyfin", "/UserViews?userId=" + userGUID, jfHeaders},
				{"/emby", "/Users/" + userGUID + "/Views", emHeaders},
			} {
				type item struct{ ID, Name, Type, CollectionType string }
				get := func(path string) []item {
					t.Helper()
					code, _, raw := doReq(http.MethodGet, client.prefix+path, "", client.headers)
					var page struct{ Items []item }
					if err := json.Unmarshal(raw, &page); code != http.StatusOK || err != nil {
						t.Fatalf("%s %s got %d: %s (decode %v)", client.prefix, path, code, raw, err)
					}
					return page.Items
				}
				views := get(client.views)
				if !slices.ContainsFunc(views, func(it item) bool { return it.ID == libGUID && it.Name == name && it.CollectionType == "homevideos" }) {
					t.Fatalf("%s %s lacks the Home Videos collection: %+v", client.prefix, name, views)
				}
				itemsPath := "/Items"
				if client.prefix == "/emby" {
					itemsPath = "/Users/" + userGUID + itemsPath
				}
				query := url.Values{
					"userId": {userGUID}, "parentId": {libGUID},
					"enableImageTypes": {"Primary", "Backdrop"},
					"fields":           {"MediaSourceCount", "PrimaryImageAspectRatio"},
					"imageTypeLimit":   {"1"}, "limit": {"100"}, "startIndex": {"0"},
					"sortBy": {"SortName"}, "sortOrder": {"Ascending"},
				}
				// Jellyfin Web 12.4 sends repeated item types for its
				// nonrecursive Folders tab. Videos and Movies recurse.
				for _, tab := range []struct {
					types     []string
					recursive string
				}{
					{[]string{"Folder", "Photo", "PhotoAlbum", "Video"}, "false"},
					{[]string{"Video"}, "true"},
				} {
					query["includeItemTypes"] = tab.types
					query.Set("recursive", tab.recursive)
					if items := get(itemsPath + "?" + query.Encode()); len(items) != 1 || items[0].Name != "Birthday" || items[0].Type != "Video" {
						t.Fatalf("%s %s (%v) got %+v, want one Video", client.prefix, name, tab.types, items)
					}
				}
				query.Set("includeItemTypes", "Movie")
				if movies := get(itemsPath + "?" + query.Encode()); len(movies) != 0 {
					t.Fatalf("%s %s returned personal files as Movies: %+v", client.prefix, name, movies)
				}
			}
		}
	})

	t.Run("jellyfin_emby", func(t *testing.T) {
		// 1. /Users/{u}/Views exposes CollectionType "unknown" in Jellyfin and "mixed" in Emby.
		checkViews := func(prefix string, hdr map[string]string, wantCollectionType string) {
			t.Helper()
			code, _, raw := doReq(http.MethodGet, prefix+"/Users/"+userGUID+"/Views", "", hdr)
			if code != http.StatusOK {
				t.Fatalf("%s Views: %d %s", prefix, code, raw)
			}
			var doc struct {
				Items []struct {
					ID             string `json:"Id"`
					Name           string `json:"Name"`
					CollectionType string `json:"CollectionType"`
				} `json:"Items"`
			}
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, it := range doc.Items {
				if it.ID == localLibGUID && it.Name == "Home Media" {
					if it.CollectionType != wantCollectionType {
						t.Fatalf("%s Home Media CollectionType = %q, want %q", prefix, it.CollectionType, wantCollectionType)
					}
					found = true
				}
			}
			if !found {
				t.Fatalf("%s Views missing Home Media (%s): %s", prefix, localLibGUID, raw)
			}
		}
		checkViews("/jellyfin", jfHeaders, "unknown")
		checkViews("/emby", emHeaders, "mixed")

		// 2. Items queries by IncludeItemTypes (Movie, Series, Episode, Folder, Video) and ParentId.
		type mbItem struct {
			ID        string            `json:"Id"`
			Name      string            `json:"Name"`
			Type      string            `json:"Type"`
			MediaType string            `json:"MediaType"`
			IsFolder  bool              `json:"IsFolder"`
			ImageTags map[string]string `json:"ImageTags"`
		}
		queryItems := func(prefix string, hdr map[string]string, query string) []mbItem {
			t.Helper()
			code, _, raw := doReq(http.MethodGet, prefix+"/Users/"+userGUID+"/Items?"+query, "", hdr)
			if code != http.StatusOK {
				t.Fatalf("%s Items?%s -> %d %s", prefix, query, code, raw)
			}
			var doc struct {
				Items []mbItem `json:"Items"`
			}
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			return doc.Items
		}

		movies := queryItems("/jellyfin", jfHeaders, "ParentId="+localLibGUID+"&IncludeItemTypes=Movie&Recursive=true")
		if len(movies) != 2 {
			t.Fatalf("jellyfin Movie items = %+v, want 2", movies)
		}
		// Check that the indexed adapter handles this mixed request, and
		// that the client's numeric start index crosses the source boundary.
		mixedFilter := core.Filter{CatalogueSources: []string{core.LocalCatalogueSource(localLib.ID)}}
		mixed, handled, err := (localPersonalAdapter{app: a}).BrowseMixedTitleRank(
			core.WithLibraryVisibilityScope(ctx, mixedFilter), owner, localLib,
			frontend.ItemQuery{Filter: mixedFilter, MediaBrowserTypes: true, Sort: core.SortTitle, Offset: 1, Limit: 2})
		if err != nil || !handled || !mixed.TotalExact || mixed.Total != 5 || len(mixed.Items) != 2 ||
			mixed.Items[0].Title != "Family" || mixed.Items[1].Title != "Fight Club" {
			t.Fatalf("mixed title rank page = %+v, handled = %t, err = %v", mixed, handled, err)
		}
		clientMixed := queryItems("/jellyfin", jfHeaders, "ParentId="+localLibGUID+"&SortBy=SortName&StartIndex=1&Limit=2")
		if len(clientMixed) != 2 || clientMixed[0].Name != "Family" || clientMixed[1].Name != "Fight Club" {
			t.Fatalf("jellyfin mixed title page = %+v", clientMixed)
		}
		shows := queryItems("/jellyfin", jfHeaders, "ParentId="+localLibGUID+"&IncludeItemTypes=Series&Recursive=true")
		if len(shows) != 1 || shows[0].ID != bbShowGUID {
			t.Fatalf("jellyfin Series items = %+v, want Breaking Bad (%s)", shows, bbShowGUID)
		}
		episodes := queryItems("/jellyfin", jfHeaders, "ParentId="+localLibGUID+"&IncludeItemTypes=Episode&Recursive=true")
		if len(episodes) != 2 {
			t.Fatalf("jellyfin Episode items = %+v, want 2", episodes)
		}

		// Personal items are a Folder tree with Video leaves.
		rootFolders := queryItems("/jellyfin", jfHeaders, "ParentId="+localLibGUID+"&IncludeItemTypes=Folder")
		if len(rootFolders) != 2 {
			t.Fatalf("jellyfin root Folder items = %+v, want [Family, Trips]", rootFolders)
		}
		var familyFolderID string
		for _, f := range rootFolders {
			if f.Type != "Folder" || !f.IsFolder {
				t.Fatalf("expected Folder item, got %+v", f)
			}
			if f.Name == "Family" {
				familyFolderID = f.ID
			}
		}
		if familyFolderID == "" {
			t.Fatalf("Family folder missing: %+v", rootFolders)
		}

		subFolders := queryItems("/jellyfin", jfHeaders, "ParentId="+familyFolderID)
		if len(subFolders) != 1 || subFolders[0].Name != "2019" || subFolders[0].Type != "Folder" || !subFolders[0].IsFolder {
			t.Fatalf("Family children = %+v, want [2019 Folder]", subFolders)
		}

		leaves := queryItems("/emby", emHeaders, "ParentId="+subFolders[0].ID)
		if len(leaves) != 2 {
			t.Fatalf("2019 video leaves = %+v, want 2", leaves)
		}
		for _, leaf := range leaves {
			if leaf.Type != "Video" || leaf.MediaType != "Video" || leaf.IsFolder || leaf.ImageTags["Primary"] == "" {
				t.Fatalf("personal video DTO mismatch: %+v", leaf)
			}
		}

		recursiveVideos := queryItems("/jellyfin", jfHeaders, "ParentId="+localLibGUID+"&IncludeItemTypes=Video&Recursive=true")
		if len(recursiveVideos) != 3 {
			t.Fatalf("recursive Video query = %+v, want 3 personal videos", recursiveVideos)
		}

		// 3. MediaSources / MediaStreams come from stored probe and external sidecar subtitles have IsExternal=true.
		// 4. PlaybackInfo picks the local file ahead of remote releases.
		const directPlayProfileBody = `{"IsPlayback":true,"EnableDirectPlay":true,"EnableDirectStream":true,"DeviceProfile":{"MaxStreamingBitrate":200000000,"DirectPlayProfiles":[{"Type":"Video","Container":"mkv,matroska,webm,mp4,m4v","VideoCodec":"hevc,h264,mpeg4,av1","AudioCodec":"truehd,eac3,ac3,aac,dts,dca"}],"TranscodingProfiles":[{"Type":"Video","Protocol":"hls","Container":"mp4","VideoCodec":"h264","AudioCodec":"aac"}]}}`
		checkPlaybackInfo := func(name, guid string, wantBytes []byte, checkMatrixStreams bool) {
			t.Helper()
			code, _, raw := doReq(http.MethodPost, "/jellyfin/Items/"+guid+"/PlaybackInfo", directPlayProfileBody, jfHeaders)
			if code != http.StatusOK {
				t.Fatalf("jellyfin PlaybackInfo %s: %d %s", name, code, raw)
			}
			var pb struct {
				PlaySessionID string `json:"PlaySessionId"`
				MediaSources  []struct {
					ID           string `json:"Id"`
					Container    string `json:"Container"`
					MediaStreams []struct {
						Type         string `json:"Type"`
						Codec        string `json:"Codec"`
						Language     string `json:"Language"`
						Channels     int    `json:"Channels"`
						IsExternal   bool   `json:"IsExternal"`
						DisplayTitle string `json:"DisplayTitle"`
						VideoRange   string `json:"VideoRange"`
					} `json:"MediaStreams"`
				} `json:"MediaSources"`
			}
			if err := json.Unmarshal(raw, &pb); err != nil || len(pb.MediaSources) == 0 {
				t.Fatalf("decode PlaybackInfo %s: %v (%s)", name, err, raw)
			}
			ms := pb.MediaSources[0]
			if checkMatrixStreams {
				var sawVideo, sawAtmos, sawDTSX, sawInternalSub, sawExternalSub bool
				for _, st := range ms.MediaStreams {
					disp := strings.ToLower(st.DisplayTitle + " " + st.VideoRange)
					switch st.Type {
					case "Video":
						if st.Codec == "hevc" {
							sawVideo = true
						}
					case "Audio":
						if st.Codec == "truehd" && st.Channels == 8 && st.Language == "eng" && strings.Contains(disp, "atmos") {
							sawAtmos = true
						}
						if st.Codec == "dts" && st.Channels == 8 && st.Language == "jpn" {
							sawDTSX = true
						}
					case "Subtitle":
						if st.Language == "fra" && !st.IsExternal {
							sawInternalSub = true
						}
						if (st.Language == "en" || st.Language == "eng") && st.IsExternal {
							sawExternalSub = true
						}
					}
				}
				if !sawVideo || !sawAtmos || !sawDTSX || !sawInternalSub || !sawExternalSub {
					t.Fatalf("jellyfin MediaStreams mismatch (v=%v atmos=%v dtsx=%v intSub=%v extSub=%v): %s",
						sawVideo, sawAtmos, sawDTSX, sawInternalSub, sawExternalSub, raw)
				}
			}

			sCode, _, sBytes := doReq(http.MethodGet, "/jellyfin/Videos/"+guid+"/stream?Static=true&MediaSourceId="+url.QueryEscape(ms.ID), "", jfHeaders)
			if sCode != http.StatusOK || !bytes.Equal(sBytes, wantBytes) {
				t.Fatalf("jellyfin static stream %s -> %d len=%d want len=%d", name, sCode, len(sBytes), len(wantBytes))
			}
			if pb.PlaySessionID != "" {
				a.playback.Stop(pb.PlaySessionID)
			}
		}

		checkPlaybackInfo("matrix", matrixGUID, matrixBytes, true)
		checkPlaybackInfo("arr-inception", inceptionGUID, arrInceptionBytes, false)
		checkPlaybackInfo("personal-birthday", birthdayGUID, personalMP4Bytes, false)

		if remoteMedia.opensCount() != 0 {
			t.Fatalf("jellyfin playback opened remote release: %v", remoteMedia.opens)
		}
	})

	t.Run("vela", func(t *testing.T) {
		// 1. /vela/v0/libraries exposes Home Media as kind="mixed" with standard "folders" ViewTab (no new screen type).
		code, _, raw := doReq(http.MethodGet, "/vela/v0/libraries", "", velaHeaders)
		if code != http.StatusOK {
			t.Fatalf("vela /libraries: %d %s", code, raw)
		}
		var libsDoc struct {
			Libraries []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
				Kind string `json:"kind"`
				Tabs []struct {
					ID     string `json:"id"`
					Label  string `json:"label"`
					Kind   string `json:"kind"`
					Level  string `json:"level"`
					Layout string `json:"layout"`
				} `json:"tabs"`
			} `json:"items"`
		}
		if err := json.Unmarshal(raw, &libsDoc); err != nil {
			t.Fatal(err)
		}
		var foundLib bool
		var foundFoldersTab bool
		for _, lib := range libsDoc.Libraries {
			if lib.ID == localLibIDStr && lib.Name == "Home Media" {
				foundLib = true
				if lib.Kind != "mixed" {
					t.Fatalf("vela library kind = %q, want mixed", lib.Kind)
				}
				for _, tab := range lib.Tabs {
					if tab.ID == "folders" && tab.Kind == string(core.TabView) && tab.Level == "folder" {
						foundFoldersTab = true
					}
				}
			}
		}
		if !foundLib || !foundFoldersTab {
			t.Fatalf("vela library or folders tab missing (lib=%v tab=%v): %s", foundLib, foundFoldersTab, raw)
		}

		// 2. Matched browse, kind filter, and show/season/episode children.
		type velaCard struct {
			ID        string `json:"id"`
			Title     string `json:"name"`
			Type      string `json:"kind"`
			KindLevel string `json:"level"`
			Artwork   []struct {
				Kind  string `json:"kind"`
				Sizes []struct {
					URL string `json:"url"`
				} `json:"sizes"`
			} `json:"artwork"`
		}
		type velaEntry struct {
			velaCard
			WrappedTitle *velaCard `json:"title"`
		}
		velaPosterURL := func(c velaCard) string {
			for _, a := range c.Artwork {
				if a.Kind == "poster" && len(a.Sizes) > 0 {
					return a.Sizes[0].URL
				}
			}
			return ""
		}
		getVelaItems := func(path string) []velaCard {
			t.Helper()
			c, _, b := doReq(http.MethodGet, path, "", velaHeaders)
			if c != http.StatusOK {
				t.Fatalf("vela GET %s -> %d %s", path, c, b)
			}
			var doc struct {
				Items []velaEntry `json:"items"`
			}
			if err := json.Unmarshal(b, &doc); err != nil {
				t.Fatalf("vela decode %s: %v (%s)", path, err, b)
			}
			out := make([]velaCard, 0, len(doc.Items))
			for _, entry := range doc.Items {
				if entry.WrappedTitle != nil {
					out = append(out, *entry.WrappedTitle)
				} else {
					out = append(out, entry.velaCard)
				}
			}
			return out
		}

		allItems := getVelaItems("/vela/v0/libraries/" + localLibIDStr + "/items")
		if len(allItems) != 3 {
			t.Fatalf("vela library items = %+v, want 3 matched top-level titles", allItems)
		}
		movieItems := getVelaItems("/vela/v0/libraries/" + localLibIDStr + "/items?kind=movie")
		if len(movieItems) != 2 {
			t.Fatalf("vela kind=movie items = %+v, want 2", movieItems)
		}
		showItems := getVelaItems("/vela/v0/libraries/" + localLibIDStr + "/items?kind=show")
		if len(showItems) != 1 || showItems[0].ID != bbShowGUID {
			t.Fatalf("vela kind=show items = %+v, want [%s]", showItems, bbShowGUID)
		}

		seasons := getVelaItems("/vela/v0/titles/" + bbShowGUID + "/children")
		if len(seasons) != 1 {
			t.Fatalf("vela show children = %+v, want 1 season", seasons)
		}
		eps := getVelaItems("/vela/v0/titles/" + seasons[0].ID + "/children")
		if len(eps) != 2 {
			t.Fatalf("vela season children = %+v, want 2 episodes", eps)
		}

		// 3. Personal folder view via existing Vela library items (?level=folder) & /titles/{id}/children.
		folders := getVelaItems("/vela/v0/libraries/" + localLibIDStr + "/items?level=folder")
		if len(folders) != 2 {
			t.Fatalf("vela root folders = %+v, want [Family, Trips]", folders)
		}
		var familyID string
		for _, f := range folders {
			if f.KindLevel != "folder" {
				t.Fatalf("vela folder kindLevel = %q, want folder (%+v)", f.KindLevel, f)
			}
			if f.Title == "Family" {
				familyID = f.ID
			}
		}
		if familyID == "" {
			t.Fatalf("vela Family folder missing: %+v", folders)
		}
		sub := getVelaItems("/vela/v0/titles/" + familyID + "/children")
		if len(sub) != 1 || sub[0].Title != "2019" || sub[0].KindLevel != "folder" {
			t.Fatalf("vela Family children = %+v, want [2019 folder]", sub)
		}
		videos := getVelaItems("/vela/v0/titles/" + sub[0].ID + "/children")
		if len(videos) != 2 {
			t.Fatalf("vela 2019 videos = %+v, want 2", videos)
		}
		for _, v := range videos {
			pURL := velaPosterURL(v)
			if v.KindLevel != "video" || v.Title == "" || pURL == "" {
				t.Fatalf("vela personal video card missing kindLevel/title/poster: %+v", v)
			}
			if v.Title == "Reunion" {
				velaReunionPosterURL = pURL
			}
		}
		if velaReunionPosterURL == "" {
			t.Fatalf("vela Reunion poster URL missing: %+v", videos)
		}

		// 4. Detail technical info + /versions ("Local" source) + playback picking local file.
		dCode, _, dRaw := doReq(http.MethodGet, "/vela/v0/titles/"+matrixGUID, "", velaHeaders)
		if dCode != http.StatusOK {
			t.Fatalf("vela detail matrix: %d %s", dCode, dRaw)
		}
		if !strings.Contains(strings.ToLower(string(dRaw)), "hevc") || !strings.Contains(string(dRaw), "Chapter 1") {
			t.Fatalf("vela detail missing stored probe technical info/chapters: %s", dRaw)
		}

		verCode, _, verRaw := doReq(http.MethodGet, "/vela/v0/titles/"+matrixGUID+"/versions", "", velaHeaders)
		if verCode != http.StatusOK || !strings.Contains(string(verRaw), `"source":"Local"`) {
			t.Fatalf("vela versions missing Local source: %d %s", verCode, verRaw)
		}

		for idx, playGUID := range []string{matrixGUID, inceptionGUID, birthdayGUID} {
			pCode, _, pRaw := doReq(
				http.MethodPost,
				"/vela/v0/playback",
				fmt.Sprintf(`{"titleId":%q,"idempotencyKey":"play-%d","client":{"device":{"id":"dev-vela","name":"Vela Test"},"protocolVersions":[0],"maxWidth":3840,"maxHeight":2160,"videoCodecs":["hevc","h264","mpeg4"],"audioCodecs":["truehd","eac3","aac","dts"],"containers":["mkv","matroska","mp4"],"subtitleFormats":["srt","vtt"],"hls":true}}`, playGUID, idx),
				velaHeaders,
			)
			if pCode != http.StatusOK {
				t.Fatalf("vela playback %s: %d %s", playGUID, pCode, pRaw)
			}
			var plan struct {
				SessionID string `json:"sessionId"`
			}
			if err := json.Unmarshal(pRaw, &plan); err != nil || plan.SessionID == "" {
				t.Fatalf("vela playback session decode %s: %v (%s)", playGUID, err, pRaw)
			}
			a.playback.Stop(plan.SessionID)
		}
		if remoteMedia.opensCount() != 0 {
			t.Fatalf("vela playback opened remote release: %v", remoteMedia.opens)
		}
	})

	t.Run("personal_posters", func(t *testing.T) {
		// Even after scan AND folder listings across Plex, Jellyfin/Emby, and Vela,
		// zero personal poster JPEGs may exist on disk!
		assertPosterCacheEmpty("after folder listings across all clients")

		placeholder := personalPosterPlaceholderJPEG()
		if len(placeholder) == 0 {
			t.Fatal("personalPosterPlaceholderJPEG returned empty slice")
		}

		// First image request (Jellyfin Primary poster for Birthday) must NOT block on ffmpeg:
		// returns immediate 200 JPEG placeholder with Cache-Control: private, no-store.
		jfImgPath := "/jellyfin/Items/" + birthdayGUID + "/Images/Primary"
		code1, hdr1, body1 := doReq(http.MethodGet, jfImgPath, "", nil)
		if code1 != http.StatusOK {
			t.Fatalf("first personal poster GET: %d", code1)
		}
		if ct := hdr1.Get("Content-Type"); !strings.HasPrefix(ct, "image/jpeg") {
			t.Fatalf("first personal poster Content-Type = %q, want image/jpeg", ct)
		}
		if cc := hdr1.Get("Cache-Control"); !strings.Contains(strings.ToLower(cc), "no-store") {
			t.Fatalf("first personal poster Cache-Control = %q, want no-store", cc)
		}
		if !bytes.Equal(body1, placeholder) {
			t.Fatalf("first personal poster response did not serve immediate placeholder (got %d bytes, want %d)", len(body1), len(placeholder))
		}

		if ffmpegPath == "" {
			t.Skip("ffmpeg not installed on host; skipping background frame extraction assertion")
		}

		// Wait for background singleflight ffmpeg worker to write cached JPEG for Birthday.
		wantPrefix := strconv.FormatInt(birthdayFile.ID, 10) + "-"
		var cachedFile string
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			entries, _ := os.ReadDir(posterCacheDir)
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), wantPrefix) && strings.HasSuffix(e.Name(), ".jpg") {
					cachedFile = filepath.Join(posterCacheDir, e.Name())
					break
				}
			}
			if cachedFile != "" {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if cachedFile == "" {
			t.Fatalf("background personal poster extraction did not write %s*.jpg in %s", wantPrefix, posterCacheDir)
		}
		diskJPEG, err := os.ReadFile(cachedFile)
		if err != nil || len(diskJPEG) == 0 || bytes.Equal(diskJPEG, placeholder) {
			t.Fatalf("extracted poster invalid: len=%d err=%v equalsPlaceholder=%v", len(diskJPEG), err, bytes.Equal(diskJPEG, placeholder))
		}

		// Subsequent requests serve the extracted JPEG without no-store across Jellyfin and Plex.
		code2, hdr2, body2 := doReq(http.MethodGet, jfImgPath, "", nil)
		if code2 != http.StatusOK || strings.Contains(strings.ToLower(hdr2.Get("Cache-Control")), "no-store") || !bytes.Equal(body2, diskJPEG) {
			t.Fatalf("second jellyfin poster GET -> %d cc=%q equalsDisk=%v", code2, hdr2.Get("Cache-Control"), bytes.Equal(body2, diskJPEG))
		}

		pCode, pHdr, pBody := doReq(http.MethodGet, plexBirthdayThumb, "", plexHeaders)
		if pCode != http.StatusOK || strings.Contains(strings.ToLower(pHdr.Get("Cache-Control")), "no-store") || bytes.Equal(pBody, placeholder) {
			t.Fatalf("plex cached personal poster GET %s -> %d cc=%q equalsPlaceholder=%v", plexBirthdayThumb, pCode, pHdr.Get("Cache-Control"), bytes.Equal(pBody, placeholder))
		}

		// Also verify Vela's personal poster URL triggers lazy extraction for Reunion (which was untouched until now!).
		reunionPrefix := strconv.FormatInt(reunionFile.ID, 10) + "-"
		entriesBefore, _ := os.ReadDir(posterCacheDir)
		for _, e := range entriesBefore {
			if strings.HasPrefix(e.Name(), reunionPrefix) {
				t.Fatalf("Reunion poster %q extracted before its own image request", e.Name())
			}
		}
		vImg1Code, vImg1Hdr, _ := doReq(http.MethodGet, velaReunionPosterURL, "", nil)
		if vImg1Code != http.StatusOK || !strings.Contains(strings.ToLower(vImg1Hdr.Get("Cache-Control")), "no-store") {
			t.Fatalf("first vela personal poster GET %s -> %d cc=%q", velaReunionPosterURL, vImg1Code, vImg1Hdr.Get("Cache-Control"))
		}
		var reunionCached bool
		deadline = time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			entries, _ := os.ReadDir(posterCacheDir)
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), reunionPrefix) && strings.HasSuffix(e.Name(), ".jpg") {
					reunionCached = true
					break
				}
			}
			if reunionCached {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if !reunionCached {
			t.Fatalf("vela personal poster request did not extract %s*.jpg", reunionPrefix)
		}
		vImg2Code, vImg2Hdr, vImg2Body := doReq(http.MethodGet, velaReunionPosterURL, "", nil)
		if vImg2Code != http.StatusOK || strings.Contains(strings.ToLower(vImg2Hdr.Get("Cache-Control")), "no-store") || bytes.Equal(vImg2Body, placeholder) {
			t.Fatalf("second vela personal poster GET -> %d cc=%q equalsPlaceholder=%v", vImg2Code, vImg2Hdr.Get("Cache-Control"), bytes.Equal(vImg2Body, placeholder))
		}
	})

	t.Run("rows_search_ownership", func(t *testing.T) {
		// 1. Library Recently added includes matched items (standing release/air-date rule) and personal items (file mtime).
		code, _, raw := doReq(http.MethodGet, "/library/sections/"+localLibIDStr+"/recentlyAdded", "", plexHeaders)
		if code != http.StatusOK {
			t.Fatalf("plex section recentlyAdded: %d %s", code, raw)
		}
		var recentDoc struct {
			MediaContainer struct {
				Metadata []struct {
					RatingKey string `json:"ratingKey"`
					Title     string `json:"title"`
				} `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		if err := json.Unmarshal(raw, &recentDoc); err != nil {
			t.Fatal(err)
		}
		recentKeys := make([]string, 0, len(recentDoc.MediaContainer.Metadata))
		for _, m := range recentDoc.MediaContainer.Metadata {
			recentKeys = append(recentKeys, m.RatingKey)
		}
		// Personal items have recent file mtimes (-2h, -3h, -4h); Fight Club (1999-10-15) is newer than The Matrix (1999-03-31).
		idxBirthday := slices.Index(recentKeys, birthdayKey.String())
		idxRoadtrip := slices.Index(recentKeys, roadtripKey.String())
		idxFightClub := slices.Index(recentKeys, fightClubKey.String())
		idxMatrix := slices.Index(recentKeys, matrixKey.String())
		if idxBirthday < 0 || idxRoadtrip < 0 || idxFightClub < 0 || idxMatrix < 0 {
			t.Fatalf("section recentlyAdded missing expected items: %v (%s)", recentKeys, raw)
		}
		if !(idxBirthday < idxRoadtrip && idxFightClub < idxMatrix) {
			t.Fatalf("section recentlyAdded ordering violated standing rule (personal mtime & movie release date): %v", recentKeys)
		}

		// Library-scoped rows in Vela and Latest in Jellyfin also include the library's items.
		vRowsCode, _, vRowsRaw := doReq(http.MethodGet, "/vela/v0/libraries/"+localLibIDStr+"/rows", "", velaHeaders)
		if vRowsCode != http.StatusOK || !strings.Contains(string(vRowsRaw), "Birthday") || !strings.Contains(string(vRowsRaw), "Fight Club") {
			t.Fatalf("vela library rows missing personal/matched recently added: %d %s", vRowsCode, vRowsRaw)
		}
		jfLatestCode, _, jfLatestRaw := doReq(http.MethodGet, "/jellyfin/Users/"+userGUID+"/Items/Latest?ParentId="+localLibGUID, "", jfHeaders)
		if jfLatestCode != http.StatusOK || !strings.Contains(string(jfLatestRaw), "Birthday") || !strings.Contains(string(jfLatestRaw), "Fight Club") {
			t.Fatalf("jellyfin library Latest missing items: %d %s", jfLatestCode, jfLatestRaw)
		}

		// 2. Personal items MUST stay out of global home rows and recommendations.
		for _, globalCheck := range []struct {
			name string
			path string
			hdr  map[string]string
		}{
			{"plex-home-hubs", "/hubs", plexHeaders},
			{"vela-home-rows", "/vela/v0/rows", velaHeaders},
			{"jellyfin-global-latest", "/jellyfin/Items/Latest?userId=" + userGUID, jfHeaders},
			{"emby-global-latest", "/emby/Users/" + userGUID + "/Items/Latest", emHeaders},
		} {
			gCode, _, gRaw := doReq(http.MethodGet, globalCheck.path, "", globalCheck.hdr)
			if gCode != http.StatusOK {
				t.Fatalf("%s: %d %s", globalCheck.name, gCode, gRaw)
			}
			for _, personalName := range []string{"Birthday", "Reunion", "Roadtrip"} {
				if strings.Contains(string(gRaw), personalName) {
					t.Fatalf("%s leaked personal item %q into global rows: %s", globalCheck.name, personalName, gRaw)
				}
			}
		}

		// 3. Search finds matched local items across Plex, Jellyfin, and Vela, and excludes personal items.
		pSearchCode, _, pSearchRaw := doReq(http.MethodGet, "/hubs/search?query=Matrix", "", plexHeaders)
		if pSearchCode != http.StatusOK || !strings.Contains(string(pSearchRaw), "The Matrix") {
			t.Fatalf("plex search missed The Matrix: %d %s", pSearchCode, pSearchRaw)
		}
		pPersCode, _, pPersRaw := doReq(http.MethodGet, "/hubs/search?query=Roadtrip", "", plexHeaders)
		if pPersCode != http.StatusOK || strings.Contains(string(pPersRaw), "Roadtrip") {
			t.Fatalf("plex global search leaked personal item Roadtrip: %d %s", pPersCode, pPersRaw)
		}

		jfSearchCode, _, jfSearchRaw := doReq(http.MethodGet, "/jellyfin/Users/"+userGUID+"/Items?Recursive=true&SearchTerm=Matrix", "", jfHeaders)
		if jfSearchCode != http.StatusOK || !strings.Contains(string(jfSearchRaw), "The Matrix") {
			t.Fatalf("jellyfin search missed The Matrix: %d %s", jfSearchCode, jfSearchRaw)
		}
		jfPersCode, _, jfPersRaw := doReq(http.MethodGet, "/jellyfin/Users/"+userGUID+"/Items?Recursive=true&SearchTerm=Roadtrip", "", jfHeaders)
		if jfPersCode != http.StatusOK || strings.Contains(string(jfPersRaw), "Roadtrip") {
			t.Fatalf("jellyfin global search leaked personal item Roadtrip: %d %s", jfPersCode, jfPersRaw)
		}

		vSearchCode, _, vSearchRaw := doReq(http.MethodPost, "/vela/v0/search", `{"query":"Matrix","mode":"fast"}`, velaHeaders)
		if vSearchCode != http.StatusOK || !strings.Contains(string(vSearchRaw), "The Matrix") {
			t.Fatalf("vela search missed The Matrix: %d %s", vSearchCode, vSearchRaw)
		}
		vPersCode, _, vPersRaw := doReq(http.MethodPost, "/vela/v0/search", `{"query":"Roadtrip","mode":"fast"}`, velaHeaders)
		var vPersDoc struct {
			Items []json.RawMessage `json:"items"`
		}
		if vPersCode != http.StatusOK || json.Unmarshal(vPersRaw, &vPersDoc) != nil || len(vPersDoc.Items) != 0 {
			t.Fatalf("vela global search leaked personal item Roadtrip: %d %s", vPersCode, vPersRaw)
		}

		// 4. "In your library" membership, local-first VersionInstant badges, and cold-detail VersionSlots.
		matrixTitle, err := a.catalog.Get(ctx, matrixKey)
		if err != nil {
			t.Fatal(err)
		}
		bbTitle, err := a.catalog.Get(ctx, bbShowKey)
		if err != nil {
			t.Fatal(err)
		}
		if !a.libProfiles.InLibrary(ctx, matrixTitle, localLib.ID) {
			t.Fatal("libProfiles.InLibrary(The Matrix, Home Media) = false, want true")
		}
		if !a.libProfiles.InLibrary(ctx, bbTitle, localLib.ID) {
			t.Fatal("libProfiles.InLibrary(Breaking Bad, Home Media) = false, want true")
		}
		personalTitle := core.Title{Key: birthdayKey, Type: core.TypeMovie, Title: "Birthday"}
		if a.libProfiles.InLibrary(ctx, &personalTitle, localLib.ID) {
			t.Fatal("libProfiles.InLibrary(personal item, Home Media) = true, want false")
		}

		// Fight Club has never been played or searched yet -> cold detail VersionSlots must populate instant local slot with 0 remote searches.
		searchesBefore := remoteMedia.searchesOf(550)
		fightClubTitle, err := a.catalog.Get(ctx, fightClubKey)
		if err != nil {
			t.Fatal(err)
		}
		slots, err := a.resolver.VersionSlots(ctx, core.ResolveRequest{
			Title:  fightClubTitle,
			User:   owner,
			Client: core.ClientCaps{MaxHeight: 2160},
		}, core.MaxVariants, true)
		if err != nil {
			t.Fatal(err)
		}
		if remoteMedia.searchesOf(550) != searchesBefore {
			t.Fatalf("cold VersionSlots triggered remote search: %d -> %d", searchesBefore, remoteMedia.searchesOf(550))
		}
		foundLocalInstant := false
		for _, slot := range slots {
			if slot.Availability == core.VersionInstant && slot.Release.GrantedLocalFile() {
				foundLocalInstant = true
			}
		}
		if !foundLocalInstant {
			t.Fatalf("cold VersionSlots missing instant Local slot: %+v", slots)
		}
	})

	t.Run("watch_state", func(t *testing.T) {
		// Verify progress and watched state behave identically across Plex, Jellyfin/Emby, and Vela
		// for BOTH a matched local item (The Matrix) AND a personal item (Roadtrip, core.LocalKey(fileID)).
		for _, tc := range []struct {
			name        string
			key         core.RatingKey
			guid        string
			durationMS  int64
			offsetMS    int64
			offsetTicks int64
		}{
			{
				name:        "matched-matrix",
				key:         matrixKey,
				guid:        matrixGUID,
				durationMS:  136 * 60 * 1000,
				offsetMS:    10 * 60 * 1000,
				offsetTicks: 10 * 60 * 10_000_000,
			},
			{
				name:        "personal-roadtrip",
				key:         roadtripKey,
				guid:        roadtripGUID,
				durationMS:  20 * 60 * 1000,
				offsetMS:    5 * 60 * 1000,
				offsetTicks: 5 * 60 * 10_000_000,
			},
		} {
			// 1. Report progress via Plex /:/timeline -> visible in Plex, Jellyfin/Emby, and Vela.
			tlPath := fmt.Sprintf("/:/timeline?ratingKey=%s&key=%s&state=paused&time=%d&duration=%d",
				tc.key.String(), url.QueryEscape("/library/metadata/"+tc.key.String()), tc.offsetMS, tc.durationMS)
			code, _, raw := doReq(http.MethodGet, tlPath, "", plexHeaders)
			if code != http.StatusOK {
				t.Fatalf("%s plex timeline: %d %s", tc.name, code, raw)
			}

			// Check Plex viewOffset.
			pCode, _, pRaw := doReq(http.MethodGet, "/library/metadata/"+tc.key.String(), "", plexHeaders)
			if pCode != http.StatusOK || !strings.Contains(string(pRaw), fmt.Sprintf(`"viewOffset":%d`, tc.offsetMS)) {
				t.Fatalf("%s plex metadata missing viewOffset %d: %d %s", tc.name, tc.offsetMS, pCode, pRaw)
			}

			// Check Jellyfin & Emby PlaybackPositionTicks.
			for _, mb := range []struct {
				prefix string
				hdr    map[string]string
			}{
				{"/jellyfin", jfHeaders},
				{"/emby", emHeaders},
			} {
				mCode, _, mRaw := doReq(http.MethodGet, mb.prefix+"/Users/"+userGUID+"/Items/"+tc.guid, "", mb.hdr)
				if mCode != http.StatusOK || !strings.Contains(string(mRaw), fmt.Sprintf(`"PlaybackPositionTicks":%d`, tc.offsetTicks)) {
					t.Fatalf("%s %s missed progress ticks %d: %d %s", tc.name, mb.prefix, tc.offsetTicks, mCode, mRaw)
				}
			}

			// Check Vela watch.positionSeconds.
			vCode, _, vRaw := doReq(http.MethodGet, "/vela/v0/titles/"+tc.guid, "", velaHeaders)
			wantSec := tc.offsetMS / 1000
			if vCode != http.StatusOK || !strings.Contains(string(vRaw), fmt.Sprintf(`"positionSeconds":%d`, wantSec)) {
				t.Fatalf("%s vela detail missed positionSeconds %d: %d %s", tc.name, wantSec, vCode, vRaw)
			}

			// 2. Mark played in Vela -> visible as Played in Jellyfin/Emby and viewCount in Plex.
			wCode, _, wRaw := doReq(http.MethodPost, "/vela/v0/titles/"+tc.guid+"/watch", `{"played":true}`, velaHeaders)
			if wCode != http.StatusOK {
				t.Fatalf("%s vela mark played: %d %s", tc.name, wCode, wRaw)
			}
			jfCode, _, jfRaw := doReq(http.MethodGet, "/jellyfin/Users/"+userGUID+"/Items/"+tc.guid, "", jfHeaders)
			if jfCode != http.StatusOK || !strings.Contains(string(jfRaw), `"Played":true`) {
				t.Fatalf("%s jellyfin missed Vela played=true: %d %s", tc.name, jfCode, jfRaw)
			}
			pCode2, _, pRaw2 := doReq(http.MethodGet, "/library/metadata/"+tc.key.String(), "", plexHeaders)
			if pCode2 != http.StatusOK || !strings.Contains(string(pRaw2), `"viewCount":`) {
				t.Fatalf("%s plex missed Vela played=true (viewCount): %d %s", tc.name, pCode2, pRaw2)
			}

			// 3. Mark unplayed in Jellyfin -> clears played state across Vela, Emby, and Plex.
			uCode, _, uRaw := doReq(http.MethodDelete, "/jellyfin/Users/"+userGUID+"/PlayedItems/"+tc.guid, "", jfHeaders)
			if uCode >= 300 {
				t.Fatalf("%s jellyfin mark unplayed: %d %s", tc.name, uCode, uRaw)
			}
			emCode, _, emRaw := doReq(http.MethodGet, "/emby/Users/"+userGUID+"/Items/"+tc.guid, "", emHeaders)
			if emCode != http.StatusOK || strings.Contains(string(emRaw), `"Played":true`) {
				t.Fatalf("%s emby missed unplayed: %d %s", tc.name, emCode, emRaw)
			}
			vCode2, _, vRaw2 := doReq(http.MethodGet, "/vela/v0/titles/"+tc.guid, "", velaHeaders)
			if vCode2 != http.StatusOK || strings.Contains(string(vRaw2), `"played":true`) {
				t.Fatalf("%s vela missed unplayed: %d %s", tc.name, vCode2, vRaw2)
			}
		}
	})

	t.Run("watched personal video beyond the first 5000", func(t *testing.T) {
		const files = 5002
		changes := make([]localmedia.Change, files)
		proposals := make([]localmedia.Proposal, files)
		for i := range files {
			rel := fmt.Sprintf("Archive/clip_%05d.mp4", i)
			changes[i] = localmedia.Change{Op: localmedia.OpAdded, Entry: localmedia.Entry{
				RelPath: rel, Size: 1024, ModTime: time.Unix(1700000000, 0), Kind: localmedia.KindVideo,
			}}
			proposals[i] = localmedia.Proposal{RelPath: rel, Kind: "personal"}
		}
		if err := svc.ApplyChanges(ctx, localRoot.ID, changes); err != nil {
			t.Fatal(err)
		}
		if err := svc.ApplyProposals(ctx, localRoot.ID, proposals); err != nil {
			t.Fatal(err)
		}
		archive, err := svc.GetPersonalFolderByPath(ctx, localLib.ID, "Archive")
		if err != nil {
			t.Fatal(err)
		}
		p, err := svc.ListPersonalDirectory(ctx, localLib.ID, archive.Path, 1, files-1)
		if err != nil || len(p.Items) != 1 {
			t.Fatalf("last personal video: %+v, %v", p, err)
		}
		if err := a.state.ScrobbleMany(ctx, owner.ID, []core.RatingKey{core.LocalKey(p.Items[0].FileID)}); err != nil {
			t.Fatal(err)
		}
		folderID := ids.RatingKeyGUID(core.LocalFolderKey(archive.ID))
		for prefix, headers := range map[string]map[string]string{"/jellyfin": jfHeaders, "/emby": emHeaders} {
			code, _, raw := doReq(http.MethodGet, prefix+"/Users/"+userGUID+"/Items?ParentId="+folderID+"&IncludeItemTypes=Video&IsPlayed=true&Limit=1", "", headers)
			if code != http.StatusOK || !strings.Contains(string(raw), p.Items[0].Title) {
				t.Fatalf("%s watched folder: %d %s, want %q", prefix, code, raw, p.Items[0].Title)
			}
		}
	})

	if got := transcoder.probes.Load(); got != 0 {
		t.Fatalf("request-time transcoder probes = %d, want 0", got)
	}
}

func setupSplitEpisodeFolders(t *testing.T) (*App, *core.User, core.Library, core.Library) {
	t.Helper()
	a := setupTestApp(t, true)
	ctx := context.Background()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Seed Breaking Bad with 2 seasons and 3 episodes in the canonical catalogue.
	showKey := core.ShowKey(1396)
	s1Key := core.SeasonKey(1396, 1)
	s2Key := core.SeasonKey(1396, 2)
	e11Key := core.EpisodeKey(1396, 1, 1)
	e12Key := core.EpisodeKey(1396, 1, 2)
	e21Key := core.EpisodeKey(1396, 2, 1)
	rel := time.Date(2008, 1, 20, 0, 0, 0, 0, time.UTC)
	for _, title := range []core.Title{
		{Key: showKey, Type: core.TypeShow, Title: "Breaking Bad", Year: 2008, Released: rel, LeafCount: 3, ChildCount: 2, IDs: core.IDs{TMDB: 1396}},
		{Key: s1Key, Type: core.TypeSeason, Title: "Season 1", Season: 1, ShowKey: showKey, ParentTitle: "Breaking Bad", ShowIDs: core.IDs{TMDB: 1396}, LeafCount: 2},
		{Key: s2Key, Type: core.TypeSeason, Title: "Season 2", Season: 2, ShowKey: showKey, ParentTitle: "Breaking Bad", ShowIDs: core.IDs{TMDB: 1396}, LeafCount: 1},
		{Key: e11Key, Type: core.TypeEpisode, Title: "Pilot", Season: 1, Episode: 1, ShowKey: showKey, ParentTitle: "Season 1", ShowTitle: "Breaking Bad", ShowIDs: core.IDs{TMDB: 1396}, Released: rel},
		{Key: e12Key, Type: core.TypeEpisode, Title: "Cat's in the Bag", Season: 1, Episode: 2, ShowKey: showKey, ParentTitle: "Season 1", ShowTitle: "Breaking Bad", ShowIDs: core.IDs{TMDB: 1396}, Released: rel.AddDate(0, 0, 7)},
		{Key: e21Key, Type: core.TypeEpisode, Title: "Seven Thirty-Seven", Season: 2, Episode: 1, ShowKey: showKey, ParentTitle: "Season 2", ShowTitle: "Breaking Bad", ShowIDs: core.IDs{TMDB: 1396}, Released: rel.AddDate(1, 0, 0)},
	} {
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}

	svc := a.localMediaService()
	libA, err := a.libraries.CreateLocalFolders(ctx, "Folder A", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	libB, err := a.libraries.CreateLocalFolders(ctx, "Folder B", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	rootA, err := svc.CreateRoot(ctx, libA.ID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rootB, err := svc.CreateRoot(ctx, libB.ID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	attachEpisode := func(rootID int64, relPath string, season, episode int) {
		t.Helper()
		if err := svc.ApplyChanges(ctx, rootID, []localmedia.Change{{
			Op: localmedia.OpAdded,
			Entry: localmedia.Entry{
				RelPath: relPath, Size: 8 << 20, ModTime: time.Unix(1700000000, 0), Kind: localmedia.KindVideo,
			},
		}}); err != nil {
			t.Fatal(err)
		}
		if err := svc.ApplyProposals(ctx, rootID, []localmedia.Proposal{{
			RelPath:    relPath,
			Kind:       "episode",
			Candidates: []localmedia.Candidate{{TMDB: 1396, Title: "Breaking Bad", Year: 2008, Kind: "episode", Score: 1}},
			Confidence: 1,
			Source:     "parse+search",
			Season:     season,
			Episodes:   []int{episode},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	// Folder A owns only S01E01; Folder B owns S01E02 and S02E01.
	attachEpisode(rootA.ID, "Breaking Bad/S01E01.mkv", 1, 1)
	attachEpisode(rootB.ID, "Breaking Bad/S01E02.mkv", 1, 2)
	attachEpisode(rootB.ID, "Breaking Bad/S02E01.mkv", 2, 1)
	a.publishLibrarySections()

	return a, owner, libA, libB
}

func TestPlexFolderLibraryShowAllLeavesAndLeafCountScoped(t *testing.T) {
	a, owner, libA, libB := setupSplitEpisodeFolders(t)
	ctx := context.Background()
	showKey := core.ShowKey(1396)
	s1Key := core.SeasonKey(1396, 1)
	e11Key := core.EpisodeKey(1396, 1, 1)
	e12Key := core.EpisodeKey(1396, 1, 2)

	// Mark S01E02 (in Folder B) watched; Folder A must still report viewedLeafCount=0.
	if err := a.state.ScrobbleMany(ctx, owner.ID, []core.RatingKey{e12Key}); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	a.frontends.start(ctx, srv.Listener.Addr())
	t.Cleanup(a.frontends.stop)

	plexGet := func(path string) struct {
		MediaContainer struct {
			Directory []struct {
				Key             string `json:"key"`
				LeafCount       int    `json:"leafCount"`
				ViewedLeafCount int    `json:"viewedLeafCount"`
			} `json:"Directory"`
			Metadata []struct {
				RatingKey       string `json:"ratingKey"`
				Type            string `json:"type"`
				LeafCount       int    `json:"leafCount"`
				ChildCount      int    `json:"childCount"`
				ViewedLeafCount int    `json:"viewedLeafCount"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	} {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Plex-Token", "test-owner")
		req.Header.Set("X-Plex-Client-Identifier", "plex-folder-scope-test")
		req.Header.Set("Accept", "application/json")
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, res.StatusCode, raw)
		}
		var out struct {
			MediaContainer struct {
				Directory []struct {
					Key             string `json:"key"`
					LeafCount       int    `json:"leafCount"`
					ViewedLeafCount int    `json:"viewedLeafCount"`
				} `json:"Directory"`
				Metadata []struct {
					RatingKey       string `json:"ratingKey"`
					Type            string `json:"type"`
					LeafCount       int    `json:"leafCount"`
					ChildCount      int    `json:"childCount"`
					ViewedLeafCount int    `json:"viewedLeafCount"`
				} `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode %s: %v (%s)", path, err, raw)
		}
		return out
	}

	secA := strconv.FormatInt(int64(libA.ID), 10)
	// Section listings inside Folder A scope leafCount/childCount/viewedLeafCount strictly to Folder A.
	for _, path := range []string{"/library/sections/" + secA + "/all", "/library/sections/" + secA + "/all?type=2"} {
		mc := plexGet(path).MediaContainer
		if len(mc.Metadata) != 1 || mc.Metadata[0].RatingKey != showKey.String() ||
			mc.Metadata[0].LeafCount != 1 || mc.Metadata[0].ChildCount != 1 || mc.Metadata[0].ViewedLeafCount != 0 {
			t.Fatalf("%s metadata = %+v, want show with leafCount=1 childCount=1 viewedLeafCount=0", path, mc.Metadata)
		}
	}
	seasonsMC := plexGet("/library/sections/" + secA + "/all?type=3").MediaContainer
	if len(seasonsMC.Metadata) != 1 || seasonsMC.Metadata[0].RatingKey != s1Key.String() ||
		seasonsMC.Metadata[0].LeafCount != 1 || seasonsMC.Metadata[0].ViewedLeafCount != 0 {
		t.Fatalf("section A seasons = %+v, want only S1 with leafCount=1 viewedLeafCount=0", seasonsMC.Metadata)
	}
	sectionLeaves := plexGet("/library/sections/" + secA + "/allLeaves").MediaContainer
	if len(sectionLeaves.Metadata) != 1 || sectionLeaves.Metadata[0].RatingKey != e11Key.String() {
		t.Fatalf("section A allLeaves = %+v, want only S01E01 (%s)", sectionLeaves.Metadata, e11Key)
	}

	// When only Folder A exposes the show (built-in TV Shows & Folder B hidden),
	// direct /library/metadata/{show}, /children, and /allLeaves also scope strictly to Folder A.
	if err := a.libraries.SetHidden(ctx, core.LibraryShows, true); err != nil {
		t.Fatal(err)
	}
	if err := a.libraries.SetHidden(ctx, libB.ID, true); err != nil {
		t.Fatal(err)
	}
	a.publishLibrarySections()

	showDetail := plexGet("/library/metadata/" + showKey.String()).MediaContainer
	if len(showDetail.Metadata) != 1 || showDetail.Metadata[0].LeafCount != 1 ||
		showDetail.Metadata[0].ChildCount != 1 || showDetail.Metadata[0].ViewedLeafCount != 0 {
		t.Fatalf("show detail = %+v, want leafCount=1 childCount=1 viewedLeafCount=0", showDetail.Metadata)
	}
	showChildren := plexGet("/library/metadata/" + showKey.String() + "/children").MediaContainer
	if len(showChildren.Metadata) != 1 || showChildren.Metadata[0].RatingKey != s1Key.String() ||
		showChildren.Metadata[0].LeafCount != 1 || showChildren.Metadata[0].ViewedLeafCount != 0 {
		t.Fatalf("show children = %+v, want only S1 with leafCount=1", showChildren.Metadata)
	}
	if len(showChildren.Directory) != 1 || showChildren.Directory[0].LeafCount != 1 || showChildren.Directory[0].ViewedLeafCount != 0 {
		t.Fatalf("show children allLeaves directory = %+v, want leafCount=1 viewedLeafCount=0", showChildren.Directory)
	}
	showLeaves := plexGet("/library/metadata/" + showKey.String() + "/allLeaves").MediaContainer
	if len(showLeaves.Metadata) != 1 || showLeaves.Metadata[0].RatingKey != e11Key.String() {
		t.Fatalf("show allLeaves = %+v, want only S01E01 (%s)", showLeaves.Metadata, e11Key)
	}
}

// Moonfin asks at the server root. A favorite in a folder that is no longer
// shared must not fill a page or contribute to its total, even when another
// episode of the same show is still visible.
func TestMoonfinLocalEpisodeFavoritesHTTP(t *testing.T) {
	a, owner, _, libB := setupSplitEpisodeFolders(t)
	ctx := t.Context()
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	viewerID, err := local.CreateViewer(ctx, "moonfin", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.ActiveUser(ctx, viewerID)
	if err != nil {
		t.Fatal(err)
	}
	viewer.AllowedLibraries = []core.LibraryID{libB.ID}
	if err := a.users.UpdateUser(ctx, *viewer); err != nil {
		t.Fatal(err)
	}
	// Seed existing favorites directly so access changes cannot prune the
	// test input. Only the owner has favorited the final episode.
	first, second, last := core.EpisodeKey(1396, 1, 1), core.EpisodeKey(1396, 1, 2), core.EpisodeKey(1396, 2, 1)
	for id, keys := range map[int64][]core.RatingKey{
		owner.ID: {last, second},
		viewerID: {first, second},
	} {
		for i, key := range keys {
			if _, err := a.db.ExecContext(ctx, `INSERT INTO favorites_items(viewer_id,kind,subject_id,role,added_at,sort_order)
				VALUES(?,'title',?,'episode',1,?)`, id, key.String(), i); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Both folders remain available to the owner. Remove the built-in
	// catalogue so it cannot supply a second path to the same episodes.
	if err := a.libraries.SetHidden(ctx, core.LibraryShows, true); err != nil {
		t.Fatal(err)
	}
	a.publishLibrarySections()
	inst, err := a.frontends.registry.Mount(ctx, "jellyfin")
	if err != nil {
		t.Fatal(err)
	}
	defer a.frontends.registry.Unmount(ctx, "jellyfin")
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	check := func(id int64, want ...core.RatingKey) {
		t.Helper()
		uid, err := ids.GUID(ids.User, id)
		if err != nil {
			t.Fatal(err)
		}
		token, err := grants.Issue(ctx, id, nil, "jellyfin", core.Device{ID: uid})
		if err != nil {
			t.Fatal(err)
		}
		for offset := 0; offset <= len(want); offset++ {
			path := "/jellyfin/Items?userId=" + uid + "&Recursive=true&Filters=IsFavorite&IncludeItemTypes=Episode&SortBy=SortName&SortOrder=Ascending&StartIndex=" + strconv.Itoa(offset) + "&Limit=1&EnableTotalRecordCount=true&Fields=UserData"
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Header.Set("Authorization", `MediaBrowser Client="Moonfin", DeviceId="`+uid+`", Token="`+token+`"`)
			w := httptest.NewRecorder()
			inst.Handler().ServeHTTP(w, r)
			var page struct {
				TotalRecordCount int
				Items            []struct {
					ID       string `json:"Id"`
					UserData struct{ IsFavorite bool }
				}
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.TotalRecordCount != len(want) {
				t.Fatalf("viewer %d offset %d want total %d, got HTTP %d %s", id, offset, len(want), w.Code, w.Body)
			}
			if offset == len(want) {
				if len(page.Items) != 0 {
					t.Fatalf("viewer %d past end: %+v", id, page)
				}
			} else if len(page.Items) != 1 || page.Items[0].ID != ids.RatingKeyGUID(want[offset]) || !page.Items[0].UserData.IsFavorite {
				t.Fatalf("viewer %d offset %d want favorite %s, got %+v", id, offset, want[offset], page)
			}
		}
	}
	check(owner.ID, second, last)
	check(viewerID, second)
}
