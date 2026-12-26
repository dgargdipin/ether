package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"

	"github.com/braedonsaunders/ether/internal/core"
)

type placedVODSearch struct {
	Search  core.SearchRequest
	Purpose string
}

type placedVODAnswer struct {
	Releases      []core.Release
	Done, Partial bool
	Failure       *liveTVWorkFailure
}

func (a *App) searchPlacedVOD(ctx context.Context, search core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	if !a.liveTVRemote() {
		return nil, core.ErrNotAvailable
	}
	endpoint, tr, err := a.liveTVTransport(ctx, false)
	if err != nil {
		core.NoteSearchIncomplete(ctx)
		return nil, err
	}
	defer tr.CloseIdleConnections()
	payload, err := json.Marshal(placedVODSearch{search, core.IndexerPurpose(ctx)})
	if err != nil {
		return nil, core.ErrNotAvailable
	}
	endpoint.Path = liveTVWorkerPath + "vod/search"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, core.ErrNotAvailable
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		core.NoteSearchIncomplete(ctx)
		return nil, core.ErrNotAvailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		core.NoteSearchIncomplete(ctx)
		return nil, core.ErrNotAvailable
	}
	var releases []core.Release
	decoder := json.NewDecoder(resp.Body)
	for {
		var batch placedVODAnswer
		if err := decoder.Decode(&batch); err != nil {
			core.NoteSearchIncomplete(ctx)
			return releases, core.ErrNotAvailable
		}
		if batch.Done {
			if batch.Partial {
				core.NoteSearchIncomplete(ctx)
			}
			return releases, batch.Failure.err()
		}
		releases = append(releases, batch.Releases...)
		if arrived != nil {
			arrived(batch.Releases)
		}
	}
}

func (a *App) servePlacedVODSearch(w http.ResponseWriter, r *http.Request) {
	var in placedVODSearch
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&in) != nil {
		http.Error(w, "Invalid Live TV request", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithCancel(core.WithIndexerPurpose(r.Context(), in.Purpose))
	defer cancel()
	ctx, coverage := core.WithSearchCoverage(ctx)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	flush := http.NewResponseController(w)
	_, err := a.livetv.SearchVODLocal(ctx, in.Search, func(releases []core.Release) {
		if enc.Encode(placedVODAnswer{Releases: releases}) != nil || flush.Flush() != nil {
			cancel()
		}
	})
	_ = enc.Encode(placedVODAnswer{Done: true, Partial: coverage.Incomplete(), Failure: liveTVFailure(err)})
}

type placedVODMedia struct {
	Provider, URL, Purpose string
}

func (a *App) openPlacedVOD(r *http.Request, provider string) (*http.Response, bool, error) {
	if !a.liveTVRemote() {
		return nil, false, nil
	}
	endpoint, tr, err := a.liveTVTransport(r.Context(), true)
	if err != nil {
		return nil, true, err
	}
	raw, err := json.Marshal(placedVODMedia{provider, r.URL.String(), core.IndexerPurpose(r.Context())})
	if err != nil || len(raw) > 16<<10 {
		return nil, true, core.ErrNotAvailable
	}
	endpoint.Path = liveTVWorkerPath + "vod/media"
	req, err := http.NewRequestWithContext(r.Context(), r.Method, endpoint.String(), nil)
	if err != nil {
		return nil, true, core.ErrNotAvailable
	}
	copyVODHeaders(req.Header, r.Header, "Range", "If-Range", "If-Match", "If-None-Match", "If-Modified-Since")
	req.Header.Set(liveTVRequestHeader, base64.RawURLEncoding.EncodeToString(raw))
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return nil, true, core.ErrNotAvailable
	}
	return resp, true, nil
}

func (a *App) servePlacedVOD(w http.ResponseWriter, r *http.Request) {
	raw, err := base64.RawURLEncoding.DecodeString(r.Header.Get(liveTVRequestHeader))
	var in placedVODMedia
	if err != nil || len(raw) > 16<<10 || json.Unmarshal(raw, &in) != nil {
		http.Error(w, "Invalid Live TV request", http.StatusBadRequest)
		return
	}
	resp, err := a.livetv.OpenPlacedVOD(r.WithContext(core.WithIndexerPurpose(r.Context(), in.Purpose)), in.Provider, in.URL)
	if err != nil {
		http.Error(w, "Live TV is unavailable", http.StatusServiceUnavailable)
		return
	}
	defer resp.Body.Close()
	copyVODHeaders(w.Header(), resp.Header, "Content-Range", "Content-Length", "Content-Type", "Accept-Ranges", "ETag", "Last-Modified")
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, resp.Body)
	}
}

func copyVODHeaders(dst, src http.Header, keys ...string) {
	for _, key := range keys {
		for _, value := range src.Values(key) {
			dst.Add(key, value)
		}
	}
}
