package app

import (
	"context"
	"io"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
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

func (a *App) prepareArrFile(ctx context.Context, release core.Release) ([]byte, error) {
	row, raw, err := a.arrFileByGUID(ctx, release.GUID)
	if err != nil {
		return nil, err
	}
	f, err := a.checkArrFile(row, raw)
	if err != nil {
		return nil, core.ErrSourceUnavailable
	}
	defer f.Close()
	if !arrStreamLink(raw) && !arrStreamLink(f.Name()) {
		return (adapters.LocalPayload{ArrRef: release.GUID, ReleaseID: release.ID}).Encode(), nil
	}
	if core.IsBackgroundCheck(ctx) || core.SpeculativeIndexerWork(ctx) {
		return nil, core.ErrForegroundOnly
	}
	data, err := a.prepareArrSTRM(ctx, row.ID, f, release)
	failure := unreachableArrFile{}
	if err != nil {
		failure.path = f.Name()
		if a.log != nil {
			a.log.Debug("Arr STRM could not open a playable source", "connection", row.ID, "path", f.Name())
		}
	}
	a.arrFileChecks.record(row, raw, failure)
	if err != nil {
		return nil, core.ErrSourceUnavailable
	}
	return data, nil
}

func (a *App) prepareArrSTRM(ctx context.Context, connection string, r io.Reader, candidate core.Release) ([]byte, error) {
	link, err := readArrSTRM(r)
	if err != nil {
		return nil, err
	}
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
