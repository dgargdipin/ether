package extras

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/httprange"
)

// CinemaReady checks a completed cache file or reads the first source byte.
// Intro selection never starts a cache fill and has a bounded network budget.
func (s *Service) CinemaReady(ctx context.Context, e Extra) bool {
	cfg := s.cfg()
	if !cfg.Enabled || !e.IsTrailer() || e.Source == SourceClientYouTube {
		return false
	}
	if s.cacheDir != "" && cfg.TrailerCacheMaxBytes >= 0 {
		cap := int64(cfg.TrailerCacheMaxBytes)
		if cap == 0 {
			cap = defaultTrailerCacheMaxBytes
		}
		file, err := s.openTrailerFile(filepath.Join(s.cacheDir, s.trailerGeneration(e)+".mp4"), cap)
		if err == nil {
			file.Close()
			return true
		}
	}

	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	return s.tryTrailerSources(ctx, e, false, func(source Resolved) error {
		if source.AudioURL != "" {
			if !s.CanStreamExtra(e) || (s.themeFFmpeg != nil && s.themeFFmpeg() == "") {
				return core.ErrNotAvailable
			}
			audio := source
			audio.URL = source.AudioURL
			audio.Container = ""
			if !s.probeTrailer(ctx, audio) {
				return core.ErrNotAvailable
			}
		}
		if !s.probeTrailer(ctx, source) {
			return core.ErrNotAvailable
		}
		return nil
	}) == nil
}

// tryTrailerSources tries variants of the same Discover extra in cache order.
// A signed URL resolving successfully does not mean its media GET will work.
func (s *Service) tryTrailerSources(ctx context.Context, e Extra, fresh bool, try func(Resolved) error) error {
	if e.Source != SourcePlexDiscover {
		var source Resolved
		var err error
		if fresh && e.Source == SourceCommand {
			source, err = s.resolveCommandURL(ctx, e, true)
		} else {
			source, err = s.Resolve(ctx, e)
		}
		if err != nil {
			return err
		}
		return try(source)
	}
	variants, err := s.resolveDiscoverVariants(ctx, e)
	if err != nil {
		return err
	}
	lastErr := core.ErrNotAvailable
	seen := make(map[string]bool, len(variants))
	for _, variant := range variants {
		source, err := variant.resolve(ctx)
		if err == nil {
			if seen[source.URL] {
				continue
			}
			seen[source.URL] = true
			err = try(source)
		}
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return lastErr
}

// DirectTrailer relays a fresh source on each media request. The returned
// handler keeps neither signed URLs nor media bytes between requests.
func (s *Service) DirectTrailer(e Extra, allowURL func(string) bool) (string, func(http.ResponseWriter, *http.Request) error) {
	return s.trailerGeneration(e), func(w http.ResponseWriter, r *http.Request) error {
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		return s.tryTrailerSources(ctx, e, true, func(source Resolved) error {
			if source.AudioURL != "" {
				return s.serveDirectSplit(w, r, source)
			}
			request := httprange.Classify(r.Header)
			method := r.Method
			resp, err := s.openTrailerHTTP(r.Context(), source, method, request, allowURL)
			var status trailerHTTPStatus
			if method == http.MethodHead && errors.As(err, &status) &&
				(status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented) {
				method = http.MethodGet
				resp, err = s.openTrailerHTTP(r.Context(), source, method, request, allowURL)
			}
			if r.Context().Err() == nil && request.FromStart() && request.Range != "" &&
				(err != nil || resp.StatusCode == http.StatusRequestedRangeNotSatisfiable) {
				// A full response also satisfies playback from the beginning.
				// Keep the original 416 if the full request fails.
				request.Range = ""
				full, fullErr := s.openTrailerHTTP(r.Context(), source, method, request, allowURL)
				if fullErr == nil {
					if resp != nil {
						resp.Body.Close()
					}
					resp, err = full, nil
				}
			}
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			w.Header().Set("Cache-Control", "private, no-store, no-transform")
			if v := resp.Header.Get("Content-Range"); v != "" {
				w.Header().Set("Content-Range", v)
			}
			if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
				for _, name := range []string{"Content-Type", "Content-Length", "Accept-Ranges"} {
					if v := resp.Header.Get(name); v != "" {
						w.Header().Set(name, v)
					}
				}
				if w.Header().Get("Content-Type") == "" && source.Container == "mp4" {
					w.Header().Set("Content-Type", "video/mp4")
				}
			}
			for _, name := range []string{"ETag", "Last-Modified", "Vary"} {
				for _, value := range resp.Header.Values(name) {
					w.Header().Add(name, value)
				}
			}
			w.WriteHeader(resp.StatusCode)
			if r.Method == http.MethodGet && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent) {
				if _, err := io.Copy(w, resp.Body); err != nil {
					panic(http.ErrAbortHandler)
				}
			}
			return nil
		})
	}
}

func (s *Service) probeTrailer(ctx context.Context, source Resolved) bool {
	resp, err := s.openTrailerHTTP(ctx, source, http.MethodGet, httprange.Request{}, nil)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var prefix [512]byte
	n, err := io.ReadFull(resp.Body, prefix[:])
	if n == 0 || (err != nil && err != io.ErrUnexpectedEOF) {
		return false
	}
	if source.Container == "mp4" {
		if err == io.ErrUnexpectedEOF {
			return validateTrailerMP4(bytes.NewReader(prefix[:n]), int64(n)) == nil
		}
		return string(prefix[4:8]) == "ftyp"
	}
	sniffed := http.DetectContentType(prefix[:n])
	return !strings.HasPrefix(sniffed, "text/") && !nonMediaTrailerType(sniffed)
}

type trailerHTTPStatus int

func (s trailerHTTPStatus) Error() string {
	return fmt.Sprintf("trailer source returned HTTP %d", s)
}

// openTrailerHTTP opens the source through the extras egress policy without
// filling the cache. Upstream failure bodies are kept away from clients.
func (s *Service) openTrailerHTTP(ctx context.Context, source Resolved, method string, request httprange.Request, allowURL func(string) bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, source.URL, nil)
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return nil, core.ErrNotAvailable
	}
	for name, value := range source.Headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Accept-Encoding", "identity")
	request.Apply(req.Header)
	client := s.httpClient(trailerTransferTimeout)
	if allowURL != nil {
		if !allowURL(source.URL) {
			return nil, core.ErrNotAvailable
		}
		guarded := *client
		checkRedirect := client.CheckRedirect
		guarded.CheckRedirect = func(next *http.Request, via []*http.Request) error {
			if len(via) >= 3 || !allowURL(next.URL.String()) {
				return core.ErrNotAvailable
			}
			if checkRedirect != nil {
				return checkRedirect(next, via)
			}
			return nil
		}
		client = &guarded
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
		if (method == http.MethodHead || resp.ContentLength != 0) && !nonMediaTrailerType(resp.Header.Get("Content-Type")) {
			return resp, nil
		}
	case http.StatusNotModified, http.StatusPreconditionFailed:
		return resp, nil
	case http.StatusRequestedRangeNotSatisfiable:
		if request.Range != "" {
			return resp, nil
		}
	}
	resp.Body.Close()
	return nil, trailerHTTPStatus(resp.StatusCode)
}

func nonMediaTrailerType(value string) bool {
	mediaType, _, _ := mime.ParseMediaType(value)
	return (strings.HasPrefix(mediaType, "text/") && mediaType != "text/plain") || mediaType == "application/json" ||
		mediaType == "application/xml" || mediaType == "application/xhtml+xml" ||
		strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml")
}
