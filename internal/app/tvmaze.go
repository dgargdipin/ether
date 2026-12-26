package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
)

const (
	tvmazeTimeout       = 3 * time.Second
	tvmazeMatchTTL      = 24 * time.Hour
	tvmazeUnverifiedTTL = time.Hour
)

var (
	tvmazeHTTP            = egress.Client(egress.CapMetadata, tvmazeTimeout)
	errTVmazeUnverified   = errors.New("TVmaze did not verify the title identifier")
	errTVmazeLookupBudget = errors.New("TVmaze title lookup budget used")
)

type tvmazeKey struct {
	tvdb int64
	imdb string
	tmdb int64 // Used when the configured TVDB source can supply TMDB evidence.
}

type tvdbAliasSource interface {
	Configured() bool
	ShowExternalIDs(context.Context, int64) (core.IDs, error)
}

func (a *App) tvdbAliasSource() tvdbAliasSource {
	if a.metadataSources == nil {
		return nil
	}
	src, ok := a.metadataSources.Get(core.MetadataTVDB).(tvdbAliasSource)
	if !ok || !src.Configured() {
		return nil
	}
	return src
}

type tvmazeVerdict struct {
	err     error
	expires time.Time
}

type tvmazeVerification struct {
	mu       sync.Mutex
	verdicts *lru.Cache[tvmazeKey, tvmazeVerdict]
	flight   flight.Group[tvmazeKey, struct{}]
}

func (v *tvmazeVerification) verdict(key tvmazeKey) (tvmazeVerdict, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.verdicts == nil {
		return tvmazeVerdict{}, false
	}
	return v.verdicts.Get(key)
}

func (v *tvmazeVerification) store(key tvmazeKey, entry tvmazeVerdict) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.verdicts == nil {
		v.verdicts = lru.New(lru.Options[tvmazeKey, tvmazeVerdict]{MaxEntries: 4096})
	}
	v.verdicts.Add(key, entry)
}

func (v *tvmazeVerification) verify(ctx context.Context, baseURL string, tvdb, tmdb int64, imdb string, official tvdbAliasSource) error {
	key := tvmazeKey{tvdb: tvdb, imdb: imdb}
	if official != nil {
		key.tmdb = tmdb
	}
	// Play also remembers upstream failures. Keep retries those, but a
	// definitive conflict is reusable in either direction.
	reusable := func(err error) bool {
		return !core.KeepWork(ctx) || err == nil || errors.Is(err, errTVmazeUnverified)
	}
	if entry, ok := v.verdict(key); ok && time.Now().Before(entry.expires) && reusable(entry.err) {
		return entry.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !resolver.ClaimAlternateTVDBLookup(ctx) {
		return errTVmazeLookupBudget
	}
	_, err := v.flight.DoDetached(ctx, key, func(ctx context.Context) (struct{}, error) {
		if entry, ok := v.verdict(key); ok && time.Now().Before(entry.expires) && reusable(entry.err) {
			return struct{}{}, entry.err
		}
		// Each waiter may leave independently. The shared lookup still has
		// a hard deadline and can populate the cache for the next search.
		lookupCtx, cancel := context.WithTimeout(ctx, tvmazeTimeout)
		defer cancel()
		// TVmaze can only compare IMDb IDs when the expected ID is
		// available. The official source can also verify a TMDB match.
		err := core.ErrNotFound
		if imdb != "" {
			err = verifyTVmazeIMDb(lookupCtx, baseURL, tvdb, imdb)
		}
		if errors.Is(err, core.ErrNotFound) {
			err = errTVmazeUnverified
			if official != nil {
				if core.KeepWork(ctx) {
					return struct{}{}, core.ErrSourceUnavailable
				}
				err = verifyOfficialTVDB(lookupCtx, official, key)
			}
		}
		ttl := tvmazeMatchTTL
		if err != nil {
			ttl = tvmazeUnverifiedTTL
		}
		if reusable(err) {
			v.store(key, tvmazeVerdict{err: err, expires: time.Now().Add(ttl)})
		}
		return struct{}{}, err
	})
	return err
}

func verifyTVmazeIMDb(ctx context.Context, baseURL string, tvdb int64, imdb string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/lookup/shows?thetvdb="+strconv.FormatInt(tvdb, 10), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", httpclient.UserAgent())
	resp, err := tvmazeHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return core.ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("TVmaze title lookup: HTTP %d", resp.StatusCode)
	}
	var show struct {
		Externals struct {
			TVDB int64  `json:"thetvdb"`
			IMDb string `json:"imdb"`
		} `json:"externals"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&show); err != nil {
		return err
	}
	if show.Externals.TVDB != tvdb {
		return errTVmazeUnverified
	}
	if show.Externals.IMDb == "" {
		return core.ErrNotFound
	}
	if canonicalIMDB(show.Externals.IMDb) != imdb {
		return errTVmazeUnverified
	}
	return nil
}

func verifyOfficialTVDB(ctx context.Context, source tvdbAliasSource, key tvmazeKey) error {
	ids, err := source.ShowExternalIDs(ctx, key.tvdb)
	if err != nil {
		return err
	}
	expected := core.IDs{TMDB: key.tmdb, IMDB: key.imdb}
	if match, conflict := releaseparse.CompareTitleIDs(ids, expected); ids.TVDB == key.tvdb && match && !conflict {
		return nil
	}
	return errTVmazeUnverified
}
