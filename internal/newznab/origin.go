package newznab

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
)

// originKey hashes each component independently before combining them so
// arbitrary feed text cannot change the boundary between identity fields.
func originKey(scope, value string) string {
	a, b := sha256.Sum256([]byte(scope)), sha256.Sum256([]byte(value))
	key := sha256.Sum256(append(a[:], b[:]...))
	return hex.EncodeToString(key[:])
}

func originLabel(raw string) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsPrint(r) || r == '<' || r == '>':
			return -1
		default:
			return r
		}
	}, raw)
	label := []rune(strings.Join(strings.Fields(clean), " "))
	return strings.TrimSpace(string(label[:min(len(label), 80)]))
}

func validOriginID(id string) bool {
	return id != "" && len(id) <= 128 && strings.IndexFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '.' || r == ':')
	}) == -1
}

func (r rawItem) releaseOrigin() *core.ReleaseOrigin {
	pairs := []struct{ kind, label, id string }{
		{"prowlarr", r.prowlarrLabel, r.prowlarrID},
		{"hydra", r.hydraLabel, ""},
		{"newznab", r.originLabel, r.originID},
	}
	for _, pair := range pairs {
		label := originLabel(pair.label)
		if label == "" {
			continue
		}
		id := strings.TrimSpace(pair.id)
		if pair.kind == "hydra" {
			// Hydra sends a name and host, but no indexer ID. The host
			// is ignored. Use the name as its feed-local identity.
			id = strings.TrimSpace(pair.label)
		} else if !validOriginID(id) {
			continue
		}
		return &core.ReleaseOrigin{ID: originKey(pair.kind, id), Label: label}
	}
	return nil
}

// bindReleases records the client that produced these results. Feed/backend
// fields and display names cannot select a different configured trust context.
func (c *Client) bindReleases(results []core.Release) []core.Release {
	if len(results) == 0 {
		return results
	}
	out := append([]core.Release(nil), results...)
	id := c.indexerID()
	// The owner's per-indexer Release language is evidence for a bare
	// DUAL/MULTI whose name names no dub (core.Release.SourceLanguage). Unset,
	// it leaves a built-in site's definition language (stamped by its
	// backend) in place.
	srcLang := langtag.CanonicalBCP47(c.Config().Language)
	for i := range out {
		out[i].IndexerID = id
		if srcLang != "" {
			out[i].SourceLanguage = srcLang
		}
	}
	c.markOnDemand(out)
	c.stampSourceOrder(out)
	c.dropSecretGUIDs(out)
	return out
}

// dropSecretGUIDs clears a refetch id (core.Release.GUIDAttr) that is not
// plain, that equals a secret configured for this client, or that contains
// one of minAddonSecret bytes or more, in any of the forms the search cache
// tokenizes. A shorter secret inside an id is likely chance, not the secret. Every path results leave a client by
// (fresh, memory, pending and hydrated cache reads) binds them here, so none
// hands a secret back in the field.
func (c *Client) dropSecretGUIDs(results []core.Release) {
	var secrets []cacheSecret
	listed := false
	for i := range results {
		guid := results[i].GUIDAttr
		if guid == "" {
			continue
		}
		if !plainGUIDBytes(guid) {
			results[i].GUIDAttr = ""
			continue
		}
		if !listed {
			secrets, listed = c.cacheSecrets(), true
		}
		for _, s := range secrets {
			if guid == s.text || len(s.text) >= minAddonSecret && strings.Contains(guid, s.text) {
				results[i].GUIDAttr = ""
				break
			}
		}
	}
}

// stampSourceOrder records each Stremio add-on result's 1-based position in
// the add-on's response so later cache sorting or asynchronous batching cannot
// lose it. Existing positive positions survive re-binding.
func (c *Client) stampSourceOrder(results []core.Release) {
	if cfg := c.Config(); !cfg.IsStremio() && !cfg.IsAddon() {
		return
	}
	for i := range results {
		if results[i].SourceOrder <= 0 {
			results[i].SourceOrder = i + 1
		}
	}
}

// markOnDemand marks a Stremio add-on's stream links on demand
// (core.Release.StreamOnDemand). Such a link asks the add-on to resolve,
// download or import that release; it is not a plain file, so every open
// costs the add-on (and often its Usenet or debrid account) real work.
func (c *Client) markOnDemand(results []core.Release) {
	if cfg := c.Config(); !cfg.IsStremio() && !cfg.IsAddon() {
		return
	}
	for i := range results {
		if results[i].StreamURL != "" {
			results[i].StreamOnDemand = true
		}
	}
}

// feedReleases also namespaces feed GUIDs: different indexers may use the same
// GUID and display name, including when their NZB disk directory is shared.
func (c *Client) feedReleases(results []core.Release) []core.Release {
	return c.bindFeedBatch(results, make(map[string]string))
}

// firstOrigins belongs to a single response and survives across its streamed
// batches. Only a second, known origin for the same GUID needs a different ID.
func (c *Client) bindFeedBatch(results []core.Release, firstOrigins map[string]string) []core.Release {
	out := c.bindReleases(results)
	for i := range out {
		r := &out[i]
		r.ID = releaseID(r.IndexerID, r.GUID, r.NZBURL+r.Name)
		if r.Origin == nil {
			continue
		}
		if results[i].IndexerID == "" {
			r.Origin = &core.ReleaseOrigin{ID: originKey(r.IndexerID, r.Origin.ID), Label: r.Origin.Label}
		}
		if r.GUID == "" {
			continue
		}
		first, seen := firstOrigins[r.GUID]
		if !seen {
			firstOrigins[r.GUID] = r.Origin.ID
		} else if first != r.Origin.ID {
			scope := "\x00origin:" + originKey(r.IndexerID, r.Origin.ID)
			r.ID = releaseID(scope, r.GUID, "")
		}
	}
	return out
}

// releaseClient never infers private trust from a feed URL. An unbound
// record must identify one unique configured name; duplicate names fail closed.
func (m *Manager) releaseClient(r core.Release) (*Client, error) {
	var found *Client
	for _, c := range m.Clients() {
		matches := c.indexerID() == r.IndexerID
		if r.IndexerID == "" {
			matches = c.Name() == r.Indexer
		}
		if !matches {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("newznab: ambiguous originating indexer for release %q", r.Name)
		}
		found = c
	}
	if found == nil {
		return nil, fmt.Errorf("newznab: originating indexer for release %q is no longer configured", r.Name)
	}
	if !found.Config().Enabled {
		return nil, fmt.Errorf("newznab: originating indexer is disabled")
	}
	return found, nil
}
