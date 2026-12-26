package newznab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Cached search results must not keep the indexer's API key (or a
// built-in site's secret settings, such as a passkey), which download and
// magnet links embed. cachePut replaces every occurrence in the link
// fields with a token naming the secret; cacheGet puts the current value
// back. The cache key includes the secrets (searchIdentity), so a hit is
// always hydrated with the values the result was fetched with, and
// FetchNZB authenticates exactly as it would with a fresh result.
//
// Rows are stored as {"format":4,"releases":[...]}. Releases before this
// format read a row as a bare array; they treat the object as a cache miss
// instead of fetching a tokenized link. Legacy array rows are rejected and purged at startup.
// Format 3 adds privateHashes, the private copies the search saw (core.PrivateHashes);
// a format 2 row may have dropped one, so it is a miss.
// Format 4 marks tokens with cacheTokenMark. Format 3 marked them with NUL,
// which the store drops from every value it writes, so a format 3 row may
// hold a token it can no longer recognise: it is a miss.

const cacheFormat = 4

type cachedResults struct {
	Origins       map[string]*core.ReleaseOrigin `json:"origins,omitempty"`
	Identity      string                         `json:"identity,omitempty"`
	Format        int                            `json:"format"`
	Releases      []core.Release                 `json:"releases"`
	PrivateHashes []string                       `json:"privateHashes,omitempty"`
}

func cacheOriginKey(row int) string {
	return "row:" + strconv.Itoa(row)
}

func (doc cachedResults) releaseOrigin(row int) *core.ReleaseOrigin {
	if origin := doc.Origins[cacheOriginKey(row)]; origin != nil {
		return origin
	}
	return doc.Origins[doc.Releases[row].ID]
}

// minAddonSecret is the shortest addon path segment treated as a secret:
// shorter ones ("stream", "resolve") are route words, not settings.
const minAddonSecret = 12

// cacheSecret is one stored form of a secret and the token replacing it.
// Tokens are delimited by cacheTokenMark.
type cacheSecret struct{ token, text string }

// cacheTokenMark delimits a token in a stored link. It is U+FFFF, a Unicode
// noncharacter, reserved for a program's internal use: indexers do not send
// it, and both databases keep it, where the store drops NUL from every value
// it writes (store.storableText). A link holding either is not cached
// (cacheUnsafe), so a stored link never carries one that is not a token's.
const cacheTokenMark = '\uffff'

// cacheUnsafe reports whether v cannot be stored as a link: it holds a
// token mark, or NUL, which the store would drop.
func cacheUnsafe(v string) bool {
	return strings.ContainsRune(v, 0) || strings.ContainsRune(v, cacheTokenMark)
}

func cacheToken(name, form string) string {
	return string(cacheTokenMark) + name + "|" + form + string(cacheTokenMark)
}

// cacheSecrets lists the forms of this indexer's secrets a link may carry,
// longest first.
func (c *Client) cacheSecrets() []cacheSecret {
	return cacheSecretsFor(c.Config(), c.identityKeys()...)
}

// namedSecret is a secret the client sends that its indexer configuration
// does not hold.
type namedSecret struct{ name, value string }

// identityKeys are the API keys request identity rules may send to this
// indexer in place of its own (config.Identity.ApplyParams): every apikey
// override of a rule for this indexer or for no indexer in particular.
func (c *Client) identityKeys() []namedSecret {
	id := c.Config().ID
	c.idMu.RLock()
	rules := c.policy.Rules
	c.idMu.RUnlock()
	var out []namedSecret
	for i, rule := range rules {
		if rule.IndexerID != "" && rule.IndexerID != id {
			continue
		}
		for _, p := range rule.Params {
			if !p.Remove && strings.EqualFold(strings.TrimSpace(p.Name), "apikey") {
				out = append(out, namedSecret{fmt.Sprintf("apikey-rule:%d:%s", i, rule.ID), p.Value})
			}
		}
	}
	return out
}

func cacheSecretsFor(cfg config.Indexer, extra ...namedSecret) []cacheSecret {
	var out []cacheSecret
	seen := map[string]bool{}
	add := func(name, v string) {
		// A secret the store cannot keep in a link is never tokenized: a
		// link holding it is cacheUnsafe, so it is not cached at all.
		if v == "" || cacheUnsafe(v) {
			return
		}
		for _, f := range []struct{ form, text string }{{"raw", v}, {"query", url.QueryEscape(v)}, {"path", url.PathEscape(v)}} {
			if seen[f.text] {
				continue
			}
			seen[f.text] = true
			out = append(out, cacheSecret{token: cacheToken(name, f.form), text: f.text})
		}
	}
	add("apikey", cfg.APIKey)
	for _, s := range extra {
		add(s.name, s.value)
	}
	// A Stremio addon's settings, often including its debrid key, live in
	// its install path, and its stream and NZB links repeat them.
	if cfg.IsStremio() || cfg.IsAddon() {
		if u, err := url.Parse(strings.TrimSpace(cfg.URL)); err == nil {
			n := 0
			for _, seg := range strings.Split(u.EscapedPath(), "/") {
				raw, err := url.PathUnescape(seg)
				if err != nil || raw == "manifest.json" {
					continue
				}
				// "providers=x|realdebrid=KEY": the segment and each value.
				parts := append([]string{raw}, strings.FieldsFunc(raw, func(r rune) bool { return strings.ContainsRune("|=,;&", r) })...)
				for _, part := range parts {
					if len(part) >= minAddonSecret {
						add(fmt.Sprintf("addon:%d", n), part)
						n++
					}
				}
			}
		}
	}
	keys := make([]string, 0, len(cfg.SecretSettings))
	for k := range cfg.SecretSettings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		add("secret:"+k, cfg.SecretSettings[k])
	}
	sort.SliceStable(out, func(i, j int) bool { return len(out[i].text) > len(out[j].text) })
	return out
}

// redactLink replaces the secrets in v with their tokens; ok is false
// when v cannot be stored (cacheUnsafe).
func redactLink(v string, secrets []cacheSecret) (string, bool) {
	if cacheUnsafe(v) {
		return "", false
	}
	if v == "" || len(secrets) == 0 {
		return v, true
	}
	var b strings.Builder
	for i := 0; i < len(v); {
		matched := false
		for _, s := range secrets {
			if strings.HasPrefix(v[i:], s.text) {
				b.WriteString(s.token)
				i += len(s.text)
				matched = true
				break
			}
		}
		if !matched {
			b.WriteByte(v[i])
			i++
		}
	}
	return b.String(), true
}

// hydrateLink reverses redactLink; ok is false for an unknown token.
func hydrateLink(v string, secrets []cacheSecret) (string, bool) {
	if !strings.ContainsRune(v, cacheTokenMark) {
		return v, true
	}
	parts := strings.Split(v, string(cacheTokenMark))
	if len(parts)%2 == 0 {
		return "", false
	}
	for i := 1; i < len(parts); i += 2 {
		token, found := string(cacheTokenMark)+parts[i]+string(cacheTokenMark), false
		for _, s := range secrets {
			if s.token == token {
				parts[i], found = s.text, true
				break
			}
		}
		if !found {
			return "", false
		}
	}
	return strings.Join(parts, ""), true
}

func releaseLinks(r *core.Release) []*string {
	return []*string{&r.NZBURL, &r.GUID, &r.GUIDAttr, &r.MagnetURL, &r.StreamURL}
}

// mapHeaders applies fn to a copy of r's stream header values; ok is false
// when fn fails for one.
func mapHeaders(r *core.Release, fn func(string) (string, bool)) bool {
	if len(r.StreamHeaders) == 0 {
		return true
	}
	out := make(map[string]string, len(r.StreamHeaders))
	for k, v := range r.StreamHeaders {
		w, ok := fn(v)
		if !ok {
			return false
		}
		out[k] = w
	}
	r.StreamHeaders = out
	return true
}

// encodeCached is the stored form of results; ok is false when they
// cannot be stored without a secret.
func encodeCached(cfg config.Indexer, results []core.Release, private []string, extra ...namedSecret) ([]byte, bool) {
	secrets := cacheSecretsFor(cfg, extra...)
	out := make([]core.Release, 0, len(results))
	for _, r := range results {
		// Private magnet credentials may come from an indexer we cannot
		// rehydrate from configured secrets. Keep those results live.
		if r.Private && r.TorrentSource() != nil {
			return nil, false
		}
		for _, p := range releaseLinks(&r) {
			v, ok := redactLink(*p, secrets)
			if !ok {
				return nil, false
			}
			*p = v
		}
		if !mapHeaders(&r, func(v string) (string, bool) { return redactLink(v, secrets) }) {
			return nil, false
		}
		out = append(out, r)
	}
	raw, err := marshalSearchCache(cachedResults{Format: cacheFormat, Releases: out, Identity: searchIdentity(cfg), PrivateHashes: private})
	return raw, err == nil
}

// decodeCached verifies the client/configuration binding of a stored row.
func (c *Client) decodeCached(raw string) ([]core.Release, bool) {
	rels, _, ok := c.decodeCachedPrivate(raw)
	return rels, ok
}

// decodeCachedPrivate is decodeCached with the row's private hashes.
func (c *Client) decodeCachedPrivate(raw string) ([]core.Release, []string, bool) {
	var doc cachedResults
	cfg := c.Config()
	data, err := store.UnpackJSONText(raw, maxSearchCacheDecoded)
	if err != nil || json.Unmarshal(data, &doc) != nil || doc.Format != cacheFormat || doc.Identity != searchIdentity(cfg) {
		return nil, nil, false
	}
	secrets := cacheSecretsFor(cfg, c.identityKeys()...)
	for i := range doc.Releases {
		if id := doc.Releases[i].IndexerID; id != "" && id != indexerIDFor(cfg) {
			return nil, nil, false
		}
		for _, p := range releaseLinks(&doc.Releases[i]) {
			v, ok := hydrateLink(*p, secrets)
			if !ok {
				return nil, nil, false
			}
			*p = v
		}
		if !mapHeaders(&doc.Releases[i], func(v string) (string, bool) { return hydrateLink(v, secrets) }) {
			return nil, nil, false
		}
	}
	// An older row may lack the binding, but only this exact client-owned,
	// configuration-matching cache row can supply it; never use its URL/name.
	for i := range doc.Releases {
		if doc.Releases[i].IndexerID == "" && !cfg.UsesBackend() {
			doc.Releases[i].ID = releaseID(indexerIDFor(cfg), doc.Releases[i].GUID, doc.Releases[i].NZBURL+doc.Releases[i].Name)
		}
	}
	if len(doc.Origins) != 0 {
		for i := range doc.Releases {
			doc.Releases[i].Origin = doc.releaseOrigin(i)
		}
	}
	return c.bindReleases(doc.Releases), doc.PrivateHashes, true
}

// PurgeLegacyCache deletes search-cache rows written before cached links
// were tokenized (they contain indexer API keys) and returns how many it
// removed. A peer on an older release can add more rows between starts.
func (m *Manager) PurgeLegacyCache(ctx context.Context) (int64, error) {
	if m.db == nil {
		return 0, nil
	}
	const legacyRows = `FROM newznab_cache WHERE results NOT LIKE '{%' AND results NOT LIKE ? AND results<>?`
	compressed := store.CompressedJSONPrefix + "%"
	var pending bool
	if err := m.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 `+legacyRows+`)`, compressed, searchCachePartsMarker).Scan(&pending); err != nil || !pending {
		return 0, err
	}
	// Recheck the predicate in DELETE in case a peer refreshed a row after
	// the read. Each PostgreSQL startup still checks for newly written rows.
	res, err := m.db.ExecContext(ctx, `DELETE `+legacyRows, compressed, searchCachePartsMarker)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
