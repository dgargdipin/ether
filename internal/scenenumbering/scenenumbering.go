// Package scenenumbering lazily reads untrusted XEM episode mappings.
// Only a TVDB absolute-number match establishes a TMDB episode's identity.
package scenenumbering

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

const DefaultURL = "https://thexem.info/map/all"

type Options struct {
	URL    string
	Client *http.Client
	Now    func() time.Time
}
type number struct {
	Season   int `json:"season"`
	Episode  int `json:"episode"`
	Absolute int `json:"absolute"`
}
type entry struct {
	numbers     *mapping
	lastSuccess time.Time
	lastAttempt time.Time
	retryAt     time.Time
	err         error
	loading     chan struct{}
}
type Service struct {
	opts  Options
	mu    sync.Mutex
	shows map[int64]*entry
}

func New(opts Options) *Service {
	if opts.URL == "" {
		opts.URL = DefaultURL
	}
	if opts.Client == nil {
		opts.Client = (&safefetch.Guard{}).Client(&http.Client{Transport: egress.Transport(egress.CapMetadata)})
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Service{opts: opts, shows: map[int64]*entry{}}
}

// Lookup reads XEM only on demand; canonical facts are read only after an
// entry exists. Canonical numbering remains authoritative.
func (s *Service) Lookup(ctx context.Context, req core.SearchRequest, canonical func() (core.EpisodeLayout, error)) (core.ReleaseNumbering, error) {
	if req.Type != core.TypeEpisode || req.IDs.TVDB <= 0 || req.Season <= 0 || req.Episode <= 0 {
		return core.ReleaseNumbering{}, nil
	}
	if absoluteNumber(req) <= 0 {
		return core.ReleaseNumbering{}, nil
	}
	numbers, err := s.load(ctx, req.IDs.TVDB)
	if err != nil || numbers == nil {
		return core.ReleaseNumbering{}, err
	}
	layout, err := canonical()
	if err != nil {
		return core.ReleaseNumbering{}, err
	}
	return numbers.lookup(req, layout), nil
}

func (s *Service) load(ctx context.Context, id int64) (*mapping, error) {
	for {
		s.mu.Lock()
		e := s.shows[id]
		if e != nil && s.opts.Now().Before(e.retryAt) {
			n, err := e.numbers, e.err
			s.mu.Unlock()
			return n, err
		}
		if e != nil && e.loading != nil {
			wait := e.loading
			s.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		// Bound memory even when many different shows are resolved. No background sweeper.
		if e == nil && len(s.shows) >= 512 {
			for k, v := range s.shows {
				if v.loading == nil {
					delete(s.shows, k)
					break
				}
			}
		}
		if e == nil {
			e = &entry{}
			s.shows[id] = e
		}
		e.loading = make(chan struct{})
		s.mu.Unlock()
		numbers, err := s.fetch(id)
		s.mu.Lock()
		e.lastAttempt = s.opts.Now()
		e.err = err
		if err != nil {
			e.retryAt = e.lastAttempt.Add(time.Hour)
		} else {
			e.numbers = numbers
			e.lastSuccess = e.lastAttempt
			e.retryAt = e.lastSuccess.Add(7 * 24 * time.Hour)
		}
		close(e.loading)
		e.loading = nil
		s.mu.Unlock()
		return numbers, err
	}
}

func (s *Service) fetch(id int64) (*mapping, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.opts.URL+"?origin=tvdb&id="+strconv.FormatInt(id, 10), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", httpclient.UserAgent())
	resp, err := s.opts.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	const limit = 4 << 20
	if resp.StatusCode != http.StatusOK || resp.ContentLength > limit {
		return nil, fmt.Errorf("scenenumbering: invalid HTTP response %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if len(body) > limit {
		return nil, fmt.Errorf("scenenumbering: oversized mapping")
	}
	var result struct {
		Result  string       `json:"result"`
		Data    []mappingRow `json:"data"`
		Message string       `json:"message"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("scenenumbering: invalid mapping response")
	}
	if result.Result == "failure" && result.Data != nil && len(result.Data) == 0 &&
		strings.EqualFold(strings.TrimSpace(result.Message), "No mapping available") {
		return nil, nil
	}
	if result.Result != "success" || result.Data == nil {
		return nil, fmt.Errorf("scenenumbering: invalid mapping response")
	}
	if len(result.Data) == 0 {
		return nil, nil
	}
	return parseMapping(result.Data), nil
}

// LookupCached never performs network work.
func (s *Service) LookupCached(req core.SearchRequest, canonical func() (core.EpisodeLayout, error)) (core.ReleaseNumbering, error) {
	s.mu.Lock()
	var numbers *mapping
	var outcome error
	if e := s.shows[req.IDs.TVDB]; e != nil {
		numbers, outcome = e.numbers, e.err
	}
	s.mu.Unlock()
	if numbers == nil {
		return core.ReleaseNumbering{}, outcome
	}
	layout, err := canonical()
	if err != nil {
		return core.ReleaseNumbering{}, err
	}
	return numbers.lookup(req, layout), nil
}
