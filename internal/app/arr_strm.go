package app

import (
	"context"
	"io"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const maxArrSTRMBytes = 8 << 10

type arrDownloadSTRMResolver interface {
	ResolveArrDownloadSTRM(context.Context, string, *url.URL) (core.Release, error)
}

func readArrSTRM(r io.Reader) (*url.URL, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxArrSTRMBytes+1))
	if err != nil || len(data) > maxArrSTRMBytes {
		return nil, core.ErrSourceUnavailable
	}
	text := strings.TrimPrefix(string(data), "\ufeff")
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		u, err := url.Parse(line)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
			u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return nil, core.ErrSourceUnavailable
		}
		return u, nil
	}
	return nil, core.ErrSourceUnavailable
}

// Release URLs created by Ether are reserved. Only the download client that
// wrote the link may interpret it, even when authentication fails.
func resolveArrSTRM(ctx context.Context, resolver any, id string, link *url.URL) (core.Release, bool, error) {
	if !strings.Contains(path.Clean(link.Path), "/arr-download/") {
		return core.Release{Protocol: core.ProtocolHTTP, StreamURL: link.String()}, false, nil
	}
	app, ok := resolver.(arrDownloadSTRMResolver)
	if !ok {
		return core.Release{}, true, core.ErrSourceUnavailable
	}
	release, err := app.ResolveArrDownloadSTRM(ctx, id, link)
	return release, true, err
}

func (a *App) prepareArrSTRM(ctx context.Context, connection string, link *url.URL, candidate core.Release) ([]byte, error) {
	resolved, owned, err := resolveArrSTRM(ctx, a, connection, link)
	if err != nil {
		return nil, err
	}
	if owned {
		if a.sources == nil {
			return nil, core.ErrSourceUnavailable
		}
		return a.sources.FetchNZB(ctx, resolved)
	}
	if a.debrid == nil {
		return nil, core.ErrSourceUnavailable
	}
	// The URL remains inside the media payload. Catalogued offers only
	// contain the opaque file reference and never disclose the STRM URL.
	candidate.StreamURL, candidate.Protocol = resolved.StreamURL, resolved.Protocol
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return a.debrid.MediaLinkPayload(ctx, candidate)
}

// strmConnectionID returns the Arr connection a link Ether wrote as a
// download client names ("…/arr-download/<connection>/stream/…"), or ""
// for any other link. ResolveSTRM still checks host, path and token.
func strmConnectionID(link *url.URL) string {
	if link == nil {
		return ""
	}
	_, rest, ok := strings.Cut(path.Clean(link.Path), "/arr-download/")
	if !ok {
		return ""
	}
	id, _, _ := strings.Cut(rest, "/")
	return id
}
