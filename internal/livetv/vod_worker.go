package livetv

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// OpenPlacedVOD uses the worker's provider pool for the full range request.
// Only a URL reconstructed from the saved source credentials is accepted.
func (s *Service) OpenPlacedVOD(r *http.Request, provider, raw string) (*http.Response, error) {
	if !s.WorkAllowed() || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return nil, core.ErrSourceUnavailable
	}
	src, err := s.storedSourceByID(r.Context(), provider)
	if err != nil || src.Disabled || !src.VOD || src.Auth == nil || src.Auth.Type != "xtream" {
		return nil, core.ErrSourceUnavailable
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, core.ErrSourceUnavailable
	}
	file := path.Base(u.Path)
	ext := path.Ext(file)
	id := strings.TrimSuffix(file, ext)
	client := s.vodClient(src, core.SpeculativeIndexerWork(r.Context()))
	movie, _ := client.StreamURL("movie", id, strings.TrimPrefix(ext, "."))
	series, _ := client.StreamURL("series", id, strings.TrimPrefix(ext, "."))
	if raw == "" || (raw != movie && raw != series) {
		return nil, core.ErrSourceUnavailable
	}

	ctx, cancel := context.WithCancel(r.Context())
	ctx = core.WithProviderLeaseCancel(ctx, cancel)
	release, err := s.AcquireProvider(ctx, provider)
	if err != nil {
		cancel()
		return nil, err
	}
	closeLease := func() { release(); cancel() }
	req, err := http.NewRequestWithContext(ctx, r.Method, raw, nil)
	if err != nil {
		closeLease()
		return nil, core.ErrSourceUnavailable
	}
	req.Header = src.Auth.header()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	for _, key := range []string{"Range", "If-Range", "If-Match", "If-None-Match", "If-Modified-Since"} {
		if value := r.Header.Get(key); value != "" {
			req.Header.Set(key, value)
		}
	}
	resp, err := s.documentClient().Do(req)
	if err != nil {
		closeLease()
		return nil, core.ErrSourceUnavailable
	}
	resp.Body = &placedVODBody{ReadCloser: resp.Body, release: closeLease}
	return resp, nil
}

type placedVODBody struct {
	io.ReadCloser
	release func()
}

func (b *placedVODBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}
