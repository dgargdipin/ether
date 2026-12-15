package debrid

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// verdictFake answers bulk checks with per-hash verdicts.
type verdictFake struct {
	verdicts map[string]CacheVerdict
	checks   int
}

func (f *verdictFake) Kind() string { return "debridge" }
func (f *verdictFake) Find(context.Context, string) (string, error) {
	return "", ErrUnsupported
}
func (f *verdictFake) Acquire(context.Context, AcquireRequest) (*Acquired, error) {
	return nil, ErrUnsupported
}
func (f *verdictFake) Link(context.Context, Handle) (DirectLink, error) {
	return DirectLink{}, ErrUnsupported
}
func (f *verdictFake) Remove(context.Context, string) error { return nil }
func (f *verdictFake) Account(context.Context) (Account, error) {
	return Account{User: "u", Premium: true}, nil
}
func (f *verdictFake) CheckCached(ctx context.Context, hashes []string) (map[string]bool, error) {
	vs, err := f.checkCachedVerdicts(ctx, hashes)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for h, v := range vs {
		if v.State != CacheUnknown {
			out[h] = v.State == CacheCached
		}
	}
	return out, nil
}
func (f *verdictFake) checkCachedVerdicts(_ context.Context, hashes []string) (map[string]CacheVerdict, error) {
	f.checks++
	out := map[string]CacheVerdict{}
	for _, h := range hashes {
		if v, ok := f.verdicts[strings.ToLower(h)]; ok {
			out[strings.ToLower(h)] = v
		}
	}
	return out, nil
}

func verdictService(f *verdictFake) *Service {
	cfg := config.Debrid{Providers: []config.DebridProvider{
		{ID: "db-1", Kind: config.DebridDebridge, APIKey: "k", BaseURL: "https://db.example", Enabled: true},
	}}
	return NewService(cfg, Options{NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) {
		return f, nil
	}})
}

var (
	hashCached    = strings.Repeat("aa", 20)
	hashNotCached = strings.Repeat("bb", 20)
	hashUnknown   = strings.Repeat("cc", 20)
	hashTTL0      = strings.Repeat("dd", 20)
)

// Unknown verdicts are never remembered and never make a check
// definitive; a zero-TTL cached verdict is usable now but re-asked
// next time; definitive verdicts are remembered.
func TestServiceTriStateCheckCached(t *testing.T) {
	ctx := context.Background()
	f := &verdictFake{verdicts: map[string]CacheVerdict{
		hashCached:    {State: CacheCached, TTL: -1},
		hashNotCached: {State: CacheNotCached, TTL: -1},
		hashUnknown:   {State: CacheUnknown, TTL: -1},
		hashTTL0:      {State: CacheCached, TTL: 0},
	}}
	svc := verdictService(f)
	hashes := []string{hashCached, hashNotCached, hashUnknown, hashTTL0}

	hits, definitive := svc.CheckCached(ctx, hashes)
	if definitive {
		t.Fatal("check with an unknown hash reported definitive")
	}
	if !hits[hashCached] || hits[hashNotCached] || hits[hashUnknown] || !hits[hashTTL0] {
		t.Fatalf("hits %v", hits)
	}
	if _, ok, _ := svc.knownFor(ctx, "db-1", hashUnknown); ok {
		t.Fatal("unknown verdict remembered")
	}
	if c, ok, _ := svc.knownFor(ctx, "db-1", hashCached); !ok || !c {
		t.Fatal("cached verdict not remembered")
	}
	if c, ok, _ := svc.knownFor(ctx, "db-1", hashNotCached); !ok || c {
		t.Fatal("not-cached verdict not remembered")
	}
	if _, ok, _ := svc.knownFor(ctx, "db-1", hashTTL0); ok {
		t.Fatal("zero-TTL verdict remembered despite no caching guarantee")
	}

	// Second call: remembered hashes are not re-asked; unknown and
	// zero-TTL ones are.
	before := f.checks
	hits, _ = svc.CheckCached(ctx, hashes)
	if f.checks != before+1 {
		t.Fatalf("provider checks %d -> %d", before, f.checks)
	}
	if !hits[hashCached] || !hits[hashTTL0] {
		t.Fatalf("second hits %v", hits)
	}

	// With only definitive answers the check is definitive.
	if _, definitive := svc.CheckCached(ctx, []string{hashCached, hashNotCached}); !definitive {
		t.Fatal("all-definitive check not definitive")
	}
}

// A provider TTL caps how long a verdict is remembered.
func TestServiceVerdictTTLCapsMemory(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	f := &verdictFake{verdicts: map[string]CacheVerdict{
		hashCached: {State: CacheCached, TTL: time.Minute},
	}}
	cfg := config.Debrid{Providers: []config.DebridProvider{
		{ID: "db-1", Kind: config.DebridDebridge, APIKey: "k", BaseURL: "https://db.example", Enabled: true},
	}}
	svc := NewService(cfg, Options{
		Now: func() time.Time { return now },
		NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) {
			return f, nil
		},
	})
	svc.CheckCached(ctx, []string{hashCached})
	if _, ok, _ := svc.knownFor(ctx, "db-1", hashCached); !ok {
		t.Fatal("verdict not remembered inside its TTL")
	}
	now = now.Add(2 * time.Minute)
	if _, ok, _ := svc.knownFor(ctx, "db-1", hashCached); ok {
		t.Fatal("verdict remembered past its provider TTL")
	}
}

func TestDiscoveryVerdictsPersistAfterResponse(t *testing.T) {
	db := store.OpenTest(t)
	f := &verdictFake{verdicts: make(map[string]CacheVerdict)}
	svc := verdictService(f)
	svc.db = db
	defer svc.Close()
	var hashes []string
	for i := range 260 {
		hash := fmt.Sprintf("%040x", i)
		hashes = append(hashes, hash)
		f.verdicts[hash] = CacheVerdict{State: CacheCached, TTL: -1}
	}
	request, finish := DeferVerdictWrites(t.Context())
	ctx, stats := store.WithQueryStats(CarryVerdictWrites(t.Context(), request))
	if hits, definitive := svc.CheckCached(ctx, hashes); !definitive || len(hits) != len(hashes) {
		t.Fatalf("discovery returned %d verdicts, definitive=%t", len(hits), definitive)
	}
	var persisted int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM debrid_torrents").Scan(&persisted); err != nil || persisted != 0 || stats.Writes() != 0 {
		t.Fatalf("before response: %d persisted rows, %d writes, %v", persisted, stats.Writes(), err)
	}
	finish()
	svc.Close()
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM debrid_torrents WHERE cached=1").Scan(&persisted); err != nil || persisted != len(hashes) {
		t.Fatalf("after response: %d persisted rows, want %d, %v", persisted, len(hashes), err)
	}
}

type heldVerdictProvider struct {
	*verdictFake
	entered chan struct{}
}

func (p heldVerdictProvider) checkCachedVerdicts(ctx context.Context, _ []string) (map[string]CacheVerdict, error) {
	close(p.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestStreamingCacheDiscoveryPublishesWhileEarlierProviderWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.Debrid{Providers: []config.DebridProvider{
			{ID: "slow", Kind: config.DebridDebridge, APIKey: "slow-key", BaseURL: "https://slow.example", Enabled: true},
			{ID: "fast", Kind: config.DebridDebridge, APIKey: "fast-key", BaseURL: "https://fast.example", Enabled: true},
		}}
		slow := heldVerdictProvider{verdictFake: &verdictFake{}, entered: make(chan struct{})}
		fast := &verdictFake{verdicts: map[string]CacheVerdict{hashCached: {State: CacheCached, TTL: -1}}}
		svc := NewService(cfg, Options{NewProvider: func(p config.DebridProvider, _ ProviderOptions) (Provider, error) {
			if p.ID == "slow" {
				return slow, nil
			}
			return fast, nil
		}})
		defer svc.Close()
		published := make(chan []core.Release, 1)
		checks := NewIndexer(nil, svc).earlyCacheChecks(t.Context(), func(batch []core.Release) { published <- batch })
		defer func() {
			checks.cancel()
			checks.wg.Wait()
		}()
		checks.add([]core.Release{{ID: "cached", Protocol: core.ProtocolTorrent, InfoHash: hashCached}})
		<-slow.entered
		synctest.Wait()
		select {
		case got := <-published:
			if len(got) != 1 || got[0].ID != "cached" {
				t.Fatalf("published releases = %+v", got)
			}
		default:
			t.Fatal("cached release was withheld while the earlier provider was waiting")
		}
	})
}
