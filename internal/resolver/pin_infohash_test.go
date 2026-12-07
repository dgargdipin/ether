package resolver

import (
	"context"
	"encoding/base32"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

type infoHashTestIndexer struct {
	searches atomic.Int64
	fetches  atomic.Int64

	mu       sync.Mutex
	missing  bool
	payloads map[string]debrid.Payload
	seen     []core.Release
}

func (i *infoHashTestIndexer) Name() string { return "test" }

func (i *infoHashTestIndexer) Search(_ context.Context, _ core.SearchRequest) ([]core.Release, error) {
	i.searches.Add(1)
	return nil, nil
}

func (i *infoHashTestIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	i.fetches.Add(1)
	i.mu.Lock()
	defer i.mu.Unlock()
	i.seen = append(i.seen, r)
	if i.missing {
		return nil, core.ErrNotAvailable
	}
	if p, ok := i.payloads[r.InfoHash]; ok {
		p.ReleaseID = r.ID
		p.InfoHash = r.InfoHash
		return p.Encode(), nil
	}
	return nil, core.ErrNotAvailable
}

func TestPinByInfoHashValidationAndLifecycle(t *testing.T) {
	const hexHash = "0123456789abcdef0123456789abcdef01234567"
	rawBytes, err := hex.DecodeString(hexHash)
	if err != nil {
		t.Fatal(err)
	}
	b32Hash := base32.StdEncoding.EncodeToString(rawBytes)

	idx := &infoHashTestIndexer{
		payloads: map[string]debrid.Payload{
			hexHash: {
				Provider: "rd",
				Kind:     "realdebrid",
				InfoHash: hexHash,
				Path:     "The.Signal.1999.2160p.UHD.BluRay.REMUX.HEVC-GRP/The.Signal.1999.2160p.UHD.BluRay.REMUX.HEVC-GRP.mkv",
				Size:     42 << 30,
			},
		},
	}
	db := openTestDB(t)
	svc := New(idx, fakeHealth{}, db, testCfg(), Options{})
	movie := matrixTitle()
	ep1 := &core.Title{Key: core.EpisodeKey(200, 1, 1), Type: core.TypeEpisode, ShowTitle: "Dark", Title: "Secrets", Season: 1, Episode: 1}
	ep2 := &core.Title{Key: core.EpisodeKey(200, 1, 2), Type: core.TypeEpisode, ShowTitle: "Dark", Title: "Lies", Season: 1, Episode: 2}
	cat := fakeCatalog{titles: map[core.RatingKey]*core.Title{
		movie.Key: movie,
		ep1.Key:   ep1,
		ep2.Key:   ep2,
	}}
	srv := httptest.NewServer(svc.ConsoleHandler(ConsoleDeps{
		Catalog: cat,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}))
	t.Cleanup(srv.Close)
	f := &consoleFixture{svc: svc, srv: srv}

	// Reject URLs, unknown URL fields (trackers included), missing release specifier, or both releaseId and infoHash.
	// A pasted magnet in infoHash is accepted: only its btih survives (#1129).
	badBodies := []string{
		`{"key":"` + movie.Key.String() + `"}`,
		`{"key":"` + movie.Key.String() + `","releaseId":"hd","infoHash":"` + hexHash + `"}`,
		`{"key":"` + movie.Key.String() + `","infoHash":"https://example.com/file.torrent"}`,
		`{"key":"` + movie.Key.String() + `","infoHash":"` + hexHash + `","magnetUrl":"magnet:?xt=urn:btih:` + hexHash + `&tr=https://evil.example/announce"}`,
		`{"key":"` + movie.Key.String() + `","infoHash":"` + hexHash + `","url":"https://evil.example/payload"}`,
		`{"key":"` + movie.Key.String() + `","infoHash":"not-a-valid-hash"}`,
	}
	for _, body := range badBodies {
		if status := f.do(t, http.MethodPost, "/pins", body, nil); status != http.StatusBadRequest {
			t.Fatalf("body %s: got status %d, want 400", body, status)
		}
	}

	// Pinning by base32 info hash normalizes to lowercase hex and makes zero indexer/debrid calls.
	var pinned Pin
	if status := f.do(t, http.MethodPost, "/pins",
		`{"key":"`+movie.Key.String()+`","infoHash":"`+b32Hash+`","fallback":true,"note":"held on RD"}`,
		&pinned); status != http.StatusOK {
		t.Fatalf("POST /pins base32 status = %d", status)
	}
	if idx.searches.Load() != 0 || idx.fetches.Load() != 0 {
		t.Fatalf("expected zero network calls at pin time, got searches=%d fetches=%d", idx.searches.Load(), idx.fetches.Load())
	}
	if pinned.Release.ID != "btih:"+hexHash || pinned.Release.InfoHash != hexHash || pinned.Release.MagnetURL != "" {
		t.Fatalf("browser pin = %+v", pinned.Release)
	}
	stored, ok := svc.PinFor(movie.Key)
	if !ok || stored.Release.MagnetURL != "magnet:?xt=urn:btih:"+hexHash || UpkeepHash(stored) != hexHash {
		t.Fatalf("stored pin = %+v, upkeepHash=%q", stored, UpkeepHash(stored))
	}

	otherKey := core.MovieKey(9999)
	if _, err := svc.Pin(t.Context(), otherKey, "Another film", stored.Release, ""); err != nil {
		t.Fatal(err)
	}

	// First health check resolves the debrid payload, marks the pin healthy, and learns the file name, quality, and size.
	var hr HealthResult
	if status := f.do(t, http.MethodPost, "/health",
		`{"key":"`+movie.Key.String()+`","releaseId":"`+pinned.Release.ID+`"}`, &hr); status != http.StatusOK {
		t.Fatalf("POST /health status = %d", status)
	}
	if !hr.Healthy || idx.fetches.Load() != 1 {
		t.Fatalf("health = %+v, fetches = %d", hr, idx.fetches.Load())
	}
	_ = svc.flushBookkeeping(context.Background())
	stored, _ = svc.PinFor(movie.Key)
	if stored.LastStatus != PinHealthy || stored.Release.Size != 42<<30 || stored.Release.Info.Height != 2160 {
		t.Fatalf("learned pin = %+v (info=%+v)", stored.Release, stored.Release.Info)
	}

	// Reloading from SQLite retains the learned metadata.
	svc.loadPins(context.Background())
	reloaded, _ := svc.PinFor(movie.Key)
	if reloaded.Release.Name != "The.Signal.1999.2160p.UHD.BluRay.REMUX.HEVC-GRP" || reloaded.Release.Size != 42<<30 {
		t.Fatalf("reloaded pin = %+v", reloaded.Release)
	}

	otherPin, ok := svc.PinFor(otherKey)
	if !ok || otherPin.Release.Name != hexHash || otherPin.Release.FileName != "" ||
		otherPin.Release.Info.Height != 0 || otherPin.Release.Size != 0 {
		t.Fatalf("checking one film changed the other film's pin: %+v", otherPin)
	}

	// When the release later disappears from the debrid account, the existing pin check reports it unavailable.
	idx.mu.Lock()
	idx.missing = true
	idx.mu.Unlock()
	if status := f.do(t, http.MethodPost, "/health",
		`{"key":"`+movie.Key.String()+`","releaseId":"`+pinned.Release.ID+`"}`, &hr); status != http.StatusOK {
		t.Fatalf("POST /health missing status = %d", status)
	}
	if hr.Healthy {
		t.Fatalf("expected unhealthy check when release missing on debrid: %+v", hr)
	}
	afterMiss, _ := svc.PinFor(movie.Key)
	if afterMiss.LastStatus != PinUnavailable {
		t.Fatalf("after missing check status = %q, want %q", afterMiss.LastStatus, PinUnavailable)
	}

	// Batch pinning episodes by infoHash creates distinct per-episode release IDs and targets without network calls.
	fetchesBeforeBatch := idx.fetches.Load()
	var batchOut struct {
		Pins []Pin `json:"pins"`
	}
	batchBody := `{"pins":[` +
		`{"key":"` + ep1.Key.String() + `","infoHash":"` + hexHash + `","name":"Dark.S01.1080p.NF.WEB-DL"},` +
		`{"key":"` + ep2.Key.String() + `","infoHash":"` + hexHash + `","name":"Dark.S01.1080p.NF.WEB-DL"}` +
		`],"fallback":true}`
	if status := f.do(t, http.MethodPost, "/pins/batch", batchBody, &batchOut); status != http.StatusOK {
		t.Fatalf("POST /pins/batch status = %d", status)
	}
	if idx.fetches.Load() != fetchesBeforeBatch || idx.searches.Load() != 0 {
		t.Fatalf("batch pin made unexpected network calls: searches=%d fetches=%d", idx.searches.Load(), idx.fetches.Load())
	}
	if len(batchOut.Pins) != 2 || batchOut.Pins[0].Release.ID == batchOut.Pins[1].Release.ID {
		t.Fatalf("expected distinct per-episode release IDs, got %+v", batchOut.Pins)
	}
	r1, ok1 := svc.LookupRelease(batchOut.Pins[0].Release.ID)
	r2, ok2 := svc.LookupRelease(batchOut.Pins[1].Release.ID)
	if !ok1 || !ok2 || r1.Target == nil || r2.Target == nil || r1.Target.Episode != 1 || r2.Target.Episode != 2 {
		t.Fatalf("episode targets r1=%+v r2=%+v", r1.Target, r2.Target)
	}
}
