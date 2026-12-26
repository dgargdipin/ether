package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/lru"
)

type browseEvidenceScope struct {
	mu         sync.Mutex
	generation uint64
	at, until  int64
	digest     string
}

func directBrowseEvidence(f core.Filter) bool {
	return f.Playable != "" || f.DebridCached != "" || len(f.Qualities)+len(f.EvidenceResolutions)+len(f.EvidenceHDR)+len(f.EvidenceAudioLanguages) != 0
}

func otherBrowseEvidence(f core.Filter) bool {
	if len(f.PlayableResolutions)+len(f.ExcludePlayableResolutions) != 0 {
		_, local := parseLocalLibrarySource(localLibrarySource(f))
		if !local {
			return true
		}
	}
	return groupBrowseEvidence(f.Group)
}

func groupBrowseEvidence(g *core.FilterGroup) bool {
	if g == nil {
		return false
	}
	if g.Filter != nil && (directBrowseEvidence(*g.Filter) || otherBrowseEvidence(*g.Filter)) {
		return true
	}
	for i := range g.Children {
		if groupBrowseEvidence(&g.Children[i]) {
			return true
		}
	}
	return false
}

type consoleEvidenceRevisionKey struct{}

// WithConsoleEvidenceRevision invalidates console caches at the next indexed
// expiry or evidence write without hashing every title that has evidence.
func WithConsoleEvidenceRevision(ctx context.Context) context.Context {
	return context.WithValue(ctx, consoleEvidenceRevisionKey{}, true)
}

// browseEvidenceRevision shares a membership check between wire and SQL
// caches. Nested selectors check the full predicate because an episode can
// change the membership of its parent title.
func (c *Catalog) browseEvidenceRevision(ctx context.Context, f core.Filter, now int64) (string, error) {
	expiry := responseexpiry.From(ctx)
	if !directBrowseEvidence(f) && !otherBrowseEvidence(f) {
		return "", nil
	}
	if console, _ := ctx.Value(consoleEvidenceRevisionKey{}).(bool); console {
		gen := c.evidenceGen.Load()
		until, err := c.anyEvidenceBoundary(ctx, now)
		if err != nil {
			return "", err
		}
		expiry.Depend(responseexpiry.Checks{func(context.Context) bool { return c.evidenceGen.Load() == gen }})
		noteTitleUnionExpiry(ctx, until)
		return fmt.Sprintf("|evidence:%d:%d", gen, until), nil
	}
	complex := otherBrowseEvidence(f)
	config := c.config()
	content, policy := c.ContentGeneration(), c.evidencePolicy()
	key := fmt.Sprintf("%d|%d|%t|%g|%d|%s|%d|%s", content, now, config.ShowUpcomingMovies,
		config.MinPopularity, config.MinVotes, config.ReleaseMode, config.HomeReleaseOffsetDays, c.titleUnionFilterKey(f, now))
	c.cacheMu.Lock()
	if c.browseEvidence == nil {
		c.browseEvidence = lru.New(lru.Options[string, *browseEvidenceScope]{MaxEntries: 512})
	}
	scope, ok := c.browseEvidence.Get(key)
	if !ok {
		scope = &browseEvidenceScope{}
		c.browseEvidence.Add(key, scope)
	}
	c.cacheMu.Unlock()

	read := func(ctx context.Context, at int64) (string, error) {
		scope.mu.Lock()
		defer scope.mu.Unlock()
		gen := c.evidenceGen.Load()
		if scope.digest != "" && scope.generation == gen && scope.at <= at && (scope.until == 0 || at < scope.until) {
			return scope.digest, nil
		}
		var digest string
		var until int64
		var err error
		if complex {
			digest, until, err = c.readComplexEvidenceMembership(ctx, f, now, at)
		} else {
			digest, until, err = c.readEvidenceMembership(ctx, f, now, at)
		}
		if err == nil {
			scope.generation, scope.at, scope.until, scope.digest = gen, at, until, digest
		}
		return digest, err
	}

	digest, err := read(ctx, now)
	if err != nil {
		return "", err
	}
	expiry.Depend(responseexpiry.Checks{func(ctx context.Context) bool {
		if c.ContentGeneration() != content || c.evidencePolicy() != policy {
			return false
		}
		current, err := read(ctx, c.now().Unix())
		return err == nil && current == digest
	}})
	return "|evidence:" + digest, nil
}

// Only keys with active evidence can differ from the same predicate with
// no evidence at all. Hash those exceptions in key order. This also handles
// unknown filters without reading the usually large set of unverified titles.
func (c *Catalog) readEvidenceMembership(ctx context.Context, f core.Filter, scopeAt, now int64) (string, int64, error) {
	policy := c.evidencePolicy()
	active, activeArgs := consoleAvailabilityConditionsAt(f, policy, now)
	absent, absentArgs := consoleAvailabilityConditionsAt(f, policy, math.MaxInt64)
	scope := f
	scope.Playable, scope.DebridCached = "", ""
	scope.Qualities, scope.EvidenceResolutions, scope.EvidenceHDR, scope.EvidenceAudioLanguages = nil, nil, nil, nil
	cfg := c.config()
	where, args, err := c.browseWhereTier(ctx, scope, false, browseAllTiers, cfg, scopeAt)
	if err != nil {
		return "", 0, err
	}
	var b titleUnionBoundaries
	if err := c.addBrowseEvidenceBoundaries(ctx, &b, f, cfg, scopeAt, now); err != nil {
		return "", 0, err
	}
	if len(b.parts) == 0 {
		return "-", 0, nil
	}
	until, err := c.readBrowseBoundaries(ctx, b)
	if err != nil {
		return "", 0, err
	}
	query := `SELECT t.key FROM catalog_titles t JOIN (
		SELECT rating_key FROM catalog_release_evidence WHERE policy=? AND verified_until>?
		UNION SELECT rating_key FROM catalog_release_evidence WHERE policy=? AND cached>=0 AND cache_until>?
	) candidates ON candidates.rating_key=t.key WHERE (` + where + ") AND (" +
		strings.Join(active, " AND ") + ") <> (" + strings.Join(absent, " AND ") + ") ORDER BY t.key"
	bind := append([]any{policy, now, policy, now}, args...)
	bind = append(bind, activeArgs...)
	bind = append(bind, absentArgs...)
	digest, err := c.hashEvidenceKeys(ctx, query, bind)
	return digest, until, err
}

func (c *Catalog) readComplexEvidenceMembership(ctx context.Context, f core.Filter, scopeAt, now int64) (string, int64, error) {
	until, err := c.anyEvidenceBoundary(ctx, now)
	if err != nil {
		return "", 0, err
	}
	where, args, err := c.browseWhereTier(ctx, f, false, browseAllTiers, c.config(), scopeAt)
	if err != nil {
		return "", 0, err
	}
	digest, err := c.hashEvidenceKeys(ctx, "SELECT t.key FROM catalog_titles t WHERE "+where+" ORDER BY t.key", args)
	return digest, until, err
}

func (c *Catalog) hashEvidenceKeys(ctx context.Context, query string, bind []any) (string, error) {
	rows, err := c.db.QueryContext(ctx, query, bind...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	hash := sha256.New()
	var buf [8]byte
	for rows.Next() {
		var key int64
		if err := rows.Scan(&key); err != nil {
			return "", err
		}
		binary.BigEndian.PutUint64(buf[:], uint64(key))
		hash.Write(buf[:])
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), rows.Err()
}

func (c *Catalog) conservativeEvidenceRevision(ctx context.Context, now int64) (string, error) {
	expiry := responseexpiry.From(ctx)
	gen := c.evidenceGen.Load()
	if expiry != nil {
		expiry.Depend(responseexpiry.Checks{func(context.Context) bool { return c.evidenceGen.Load() == gen }})
		// Nested and projected selectors can read evidence on child keys.
		until, err := c.anyEvidenceBoundary(ctx, now)
		if err != nil {
			return "", err
		}
		noteTitleUnionExpiry(ctx, until)
		return fmt.Sprintf("|evidence:%d:%d", gen, until), nil
	}
	return "|evidence:" + strconv.FormatUint(gen, 10), nil
}

func (c *Catalog) anyEvidenceBoundary(ctx context.Context, now int64) (int64, error) {
	policy := c.evidencePolicy()
	var boundaries titleUnionBoundaries
	boundaries.add("SELECT MIN(verified_until) AS boundary FROM catalog_release_evidence WHERE policy=? AND verified_until>?", policy, now)
	boundaries.add("SELECT MIN(cache_until) AS boundary FROM catalog_release_evidence WHERE policy=? AND cached>=0 AND cache_until>?", policy, now)
	return c.readBrowseBoundaries(ctx, boundaries)
}
