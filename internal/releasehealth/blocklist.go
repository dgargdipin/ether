package releasehealth

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/egress"
)

const maxBlocklistBytes = 8 << 20
const maxScopedEntriesPerKey = 32

type listEntry struct {
	scopes []string
}

type subscriptions map[string]subscription

type subscription struct {
	etag, modified string
	entries        map[string][]listEntry
	hasContentKeys bool
}

func validKey(key, prefix string, bytes int) bool {
	hash, ok := strings.CutPrefix(key, prefix+":")
	if !ok || len(hash) != 2*bytes || strings.ToLower(hash) != hash {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

func parseList(r io.Reader) (map[string][]listEntry, error) {
	// Gzip exports may arrive as either HTTP content encoding or a
	// standalone artifact. Limit the wire and decoded streams separately.
	wire := &io.LimitedReader{R: r, N: maxBlocklistBytes + 1}
	buffered := bufio.NewReader(wire)
	r = buffered
	if magic, err := buffered.Peek(2); err == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		decoded, err := gzip.NewReader(buffered)
		if err != nil {
			return nil, err
		}
		defer decoded.Close()
		r = decoded
	}
	limited := &io.LimitedReader{R: r, N: maxBlocklistBytes + 1}
	scanner := bufio.NewScanner(limited)
	out := make(map[string][]listEntry)
	overflow := make(map[string]struct{})
	valid := false
	header := false
	invalid := 0
	for scanner.Scan() {
		var row struct {
			Blocklist   int      `json:"blocklist"`
			Warden      int      `json:"warden"`
			Key         string   `json:"k"`
			Fingerprint string   `json:"fp"`
			Verdict     string   `json:"v"`
			Scopes      []string `json:"bk"`
		}
		if len(strings.TrimSpace(scanner.Text())) == 0 {
			continue
		}
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			var syntax *json.SyntaxError
			if errors.As(err, &syntax) {
				return nil, err
			}
			invalid++
			continue
		}
		switch {
		case row.Key == placeholderWD1 || row.Fingerprint == placeholderWD1:
			valid = true
			continue
		case validKey(row.Fingerprint, "wd1", 16):
			row.Key, row.Verdict = row.Fingerprint, "dead"
		case releaseKey(row.Key):
		case row.Blocklist == 1 || row.Warden == 1:
			header = true
			continue
		case validKey(row.Key, "btih", 20), validKey(row.Key, "btih", 32):
			valid = true
			continue
		default:
			invalid++
			continue
		}
		switch row.Verdict {
		case "dead", "defective", "unplayable", "fake", "mislabeled":
			valid = true
			entry := listEntry{}
			if row.Verdict == "dead" {
				entry.scopes = canonicalScopes(row.Scopes)
			}
			entries := out[row.Key]
			switch {
			case len(entry.scopes) == 0:
				// An unconditional verdict covers every provider set.
				out[row.Key] = []listEntry{entry}
				delete(overflow, row.Key)
			case slices.ContainsFunc(entries, func(prev listEntry) bool {
				return len(prev.scopes) == 0 || slices.Equal(prev.scopes, entry.scopes)
			}):
			case len(entries) == maxScopedEntriesPerKey:
				overflow[row.Key] = struct{}{}
			default:
				out[row.Key] = append(entries, entry)
			}
		default:
			invalid++
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if (!valid && (!header || invalid > 0)) || limited.N == 0 || wire.N == 0 {
		return nil, errors.New("invalid or oversized release blocklist")
	}
	if len(overflow) > 0 {
		return nil, errors.New("too many distinct scoped verdicts for a release key")
	}
	return out, nil
}

func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

var backboneRegionSuffix = regexp.MustCompile(`:[a-z]{2}(?:_[a-z]{2})*$`)

// Punctuation-only variants (such as "Uzo Reto" and "uzo-reto") already
// converge when normalized. These aliases account for differences in names.
var backboneAliases = map[string]string{
	"eweka":     "ewekainternetservices",
	"highwinds": "omicron",
}

func canonicalBackbone(name string) string {
	name = backboneRegionSuffix.ReplaceAllString(normalizeHost(name), "")
	name = strings.Map(func(r rune) rune {
		if ('a' <= r && r <= 'z') || ('0' <= r && r <= '9') {
			return r
		}
		return -1
	}, name)
	if alias, ok := backboneAliases[name]; ok {
		return alias
	}
	return name
}

func canonicalScopes(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	var scopes []string
	for _, scope := range raw {
		host, hostOnly := strings.CutPrefix(normalizeHost(scope), "host:")
		// Legacy bare scopes can match either a host or a backbone.
		if host != "" {
			scopes = append(scopes, "host:"+host)
		}
		if !hostOnly {
			if backbone := canonicalBackbone(scope); backbone != "" {
				scopes = append(scopes, "backbone:"+backbone)
			}
		}
	}
	if len(scopes) == 0 {
		// A scoped row with no usable scopes covers no providers.
		return []string{""}
	}
	slices.Sort(scopes)
	return slices.Compact(scopes)
}

// These mappings are only for interpreting blocklist scopes. List only
// providers whose backbone is well established: a wrong entry would let a
// scoped dead verdict skip a release the provider still serves.
var blocklistBackbonesByDomain = map[string]string{
	"newshosting.com":   "omicron",
	"easynews.com":      "omicron",
	"usenetserver.com":  "omicron",
	"eweka.nl":          "ewekainternetservices",
	"tweaknews.eu":      "baseip",
	"usenetexpress.com": "usenetexpress",
	"newsdemon.com":     "usenetexpress",
	"giganews.com":      "giganews",
	"xsnews.nl":         "abavia",
	"usenet.farm":       "usenetfarm",
}

func inferredBlocklistBackbone(host string) string {
	for domain := host; domain != ""; {
		if backbone, ok := blocklistBackbonesByDomain[domain]; ok {
			return backbone
		}
		_, domain, _ = strings.Cut(domain, ".")
	}
	return ""
}

func (e listEntry) covers(providers []config.UsenetProvider) bool {
	if len(e.scopes) == 0 {
		return true
	}
	covered := false
	for _, p := range providers {
		if !p.Enabled {
			continue
		}
		host := normalizeHost(p.Host)
		backbone := canonicalBackbone(p.Backbone)
		if strings.TrimSpace(p.Backbone) == "" {
			backbone = inferredBlocklistBackbone(host)
		}
		if !slices.ContainsFunc(e.scopes, func(scope string) bool {
			if hostScope, ok := strings.CutPrefix(scope, "host:"); ok {
				return host == hostScope || strings.HasSuffix(host, "."+hostScope)
			}
			return backbone != "" && scope == "backbone:"+backbone
		}) {
			return false
		}
		covered = true
	}
	return covered
}

func listURLs(raw []string) []string {
	var urls []string
	for _, value := range raw {
		if len(urls) == config.MaxReleaseBlocklistURLs {
			break
		}
		if value = strings.TrimSpace(value); config.ReleaseHealthURL(value) {
			urls = append(urls, value)
		}
	}
	return urls
}

func (s *Service) refresh(ctx context.Context) {
	cfg, _ := s.config()
	current := s.lists.Load()
	next := make(subscriptions)
	for _, url := range listURLs(cfg.BlocklistURLs) {
		if _, done := next[url]; done {
			continue
		}
		prev := (*current)[url]
		next[url] = s.fetchList(ctx, url, prev)
	}
	s.lists.Store(&next)
}

func (s *Service) fetchList(ctx context.Context, url string, prev subscription) subscription {
	if slices.Contains(config.OperatorReleaseBlocklistURLs(), url) {
		ctx = egress.WithOperatorCredential(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return prev
	}
	// An explicit value leaves gzip decoding to parseList, so the compressed
	// response is subject to the wire size limit as well.
	req.Header.Set("Accept-Encoding", "gzip")
	if prev.etag != "" {
		req.Header.Set("If-None-Match", prev.etag)
	}
	if prev.modified != "" {
		req.Header.Set("If-Modified-Since", prev.modified)
	}
	res, err := s.client.Do(req)
	if err != nil {
		return prev
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return prev
	}
	entries, err := parseList(res.Body)
	if err != nil {
		return prev
	}
	next := subscription{etag: res.Header.Get("ETag"), modified: res.Header.Get("Last-Modified"), entries: entries}
	for key := range entries {
		if strings.HasPrefix(key, "nh1:") {
			next.hasContentKeys = true
			break
		}
	}
	return next
}

func (lists subscriptions) hasContentKeys(cfg config.EffectiveReleaseHealth) bool {
	for _, url := range listURLs(cfg.BlocklistURLs) {
		if lists[url].hasContentKeys {
			return true
		}
	}
	return false
}
