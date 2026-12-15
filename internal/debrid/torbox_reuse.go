package debrid

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// The normal per-ID readiness request validates both local hints and fresh inventory.
func (p *torBox) findKnown(hash string) string {
	if hash == "" {
		return ""
	}
	p.knownMu.Lock()
	id := p.known[strings.ToLower(hash)]
	p.knownMu.Unlock()
	if id != "" {
		return id
	}
	return p.list.known(p.opts.Now(), hash)
}

func (p *torBox) rememberKnown(hash, id string) {
	if hash == "" || id == "" {
		return
	}
	p.knownMu.Lock()
	if p.known == nil {
		p.known = make(map[string]string)
	}
	hash = strings.ToLower(hash)
	if _, ok := p.known[hash]; !ok && len(p.known) >= 4096 {
		for k := range p.known {
			delete(p.known, k)
			break
		}
	}
	p.known[hash] = id
	p.knownMu.Unlock()
	p.list.remember(hash, id)
}

func (p *torBox) forgetKnown(id string) {
	p.list.forget(id)
	p.knownMu.Lock()
	defer p.knownMu.Unlock()
	for hash, known := range p.known {
		if known == id {
			delete(p.known, hash)
		}
	}
}

// findDuplicate is the recovery path for a documented DUPLICATE_ITEM.
// Matching by hash preserves episode/series identity and avoids duplicate
// account entries without an unconditional account-wide request on Play.
func (p *torBox) findDuplicate(ctx context.Context, hash string) (string, int, error) {
	// D: a positive fresh/in-flight background snapshot already identifies
	// this duplicate. A miss still needs the provider's fresh recovery read.
	if id, err := p.list.reuse(ctx, p.opts.Now(), hash); id != "" || err != nil {
		return id, 0, err
	}
	return p.findInMyList(ctx, hash)
}

func (p *torBox) findInMyList(ctx context.Context, hashes ...string) (string, int, error) {
	at := p.opts.Now()
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/torrents/mylist", query: url.Values{"bypass_cache": {"true"}, "files": {"false"}}})
	if err != nil {
		return "", 0, err
	}
	items, err := decodeTorBoxTorrents(data)
	if err != nil {
		return "", 0, err
	}
	held := make([]string, 0, len(items))
	for _, it := range items {
		held = append(held, it.Hash)
	}
	p.list.noteListing(at, held)
	var foundID string
	active := 0
	for _, it := range items {
		if it.Active {
			active++
		}
		id := tbID(it.ID)
		if id == "" || !matchesQueuedHash(it.Hash, hashes...) {
			continue
		}
		if it.DownloadPresent || it.DownloadFinished {
			return id, active, nil
		}
		if foundID == "" {
			foundID = id
		}
	}
	return foundID, active, nil
}
