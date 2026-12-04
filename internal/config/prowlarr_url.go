package config

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// ProwlarrBaseURL preserves the URL spelling used by existing imported
// IDs. Canonicalizing host case, ports or escaped paths here would change the
// persisted identity and make additive imports create duplicate indexers.
func ProwlarrBaseURL(raw string) (*url.URL, error) {
	base, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, fmt.Errorf("prowlarr: URL must be an HTTP(S) base URL")
	}
	return base, nil
}

// IndexerWithProwlarrKey resolves a linked import's credentials for use by
// the indexer client. An edited URL cannot inherit the connection credential.
func (c Config) IndexerWithProwlarrKey(ix Indexer) Indexer {
	if ix.ProwlarrImport == nil || !ix.ProwlarrImport.ConnectionKey || c.Prowlarr.APIKey == "" {
		return ix
	}
	base, err := ProwlarrBaseURL(c.Prowlarr.URL)
	if err != nil {
		return ix
	}
	tail, ok := strings.CutPrefix(ix.URL, base.String()+"/")
	if id, err := strconv.Atoi(tail); ok && err == nil && id > 0 && strconv.Itoa(id) == tail {
		ix.APIKey = c.Prowlarr.APIKey
	}
	return ix
}
