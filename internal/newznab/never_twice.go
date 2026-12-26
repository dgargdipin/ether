package newznab

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// evictedRefetch marks a download made again because the size cap evicted
// the stored copy; the download record shows it.
type evictedRefetchKey struct{}

func withEvictedRefetchNote(ctx context.Context) context.Context {
	return context.WithValue(ctx, evictedRefetchKey{}, new(atomic.Bool))
}

func evictedRefetch(ctx context.Context) bool {
	note, _ := ctx.Value(evictedRefetchKey{}).(*atomic.Bool)
	return note != nil && note.Load()
}

func (c *Client) legacyNZBIDs(baseIDs []string) []string {
	ids := make([]string, len(baseIDs))
	for i, rid := range baseIDs {
		hash := sha256.Sum256([]byte(c.indexerID() + "\x00" + searchIdentity(c.Config()) + "\x00" + rid))
		ids[i] = hex.EncodeToString(hash[:])
	}
	return ids
}

// keptByAliases answers an indexer release from what the vault knows under
// any of its identities, in one statement: a stored copy is served; a
// rejected release gives the same answer its download gave, without
// downloading it again; a removed one stays refused; an evicted good one is
// downloaded again, and its download record says so. nil, nil means
// download. A hit on a playable record through one identity names it under
// the release's other identities too, written in the background; a
// rejection is never extended that way.
func (c *Client) keptByAliases(ctx context.Context, known vault.AliasOutcomes, r core.Release, baseIDs []string, read func(vault.Key) ([]byte, error)) ([]byte, error) {
	legacy := c.legacyNZBIDs(baseIDs)
	aliases := c.releaseAliases(r, legacy)
	for range 2 {
		k, found, err := known.ByAliases(ctx, aliases)
		if err != nil || !found {
			if err != nil {
				return nil, err
			}
			break
		}
		switch k.State {
		case vault.OutcomeLive:
			if k.DeadHere {
				return nil, fmt.Errorf("newznab: release failed its article check on the current providers: %w", core.ErrReleaseRejected)
			}
			body, err := read(k.Key)
			if errors.Is(err, vault.ErrNotFound) {
				continue // evicted or removed since the lookup: look again
			}
			if err == nil { // learn identities only from a copy actually read
				c.nameUnder(known, k, aliases)
			}
			return body, err
		case vault.OutcomeRemoved:
			return nil, vault.ErrNotFound
		case vault.OutcomeRejected, vault.OutcomeRejectedEvicted:
			// Only the identities the rejection recorded answer for it.
			return c.rejectedAnswer(ctx, known, k)
		default: // evicted by the size cap: downloaded again, and the record says so
			if note, _ := ctx.Value(evictedRefetchKey{}).(*atomic.Bool); note != nil {
				note.Store(true)
			}
			return nil, nil
		}
	}
	if c.legacyDir != nil {
		if dir := c.legacyDir(); dir != "" {
			for _, id := range legacy {
				if body, err := os.ReadFile(filepath.Join(dir, id+".nzb")); err == nil && len(body) > 0 {
					if err := c.keepNZB(ctx, r, body); errors.Is(err, core.ErrNotMediaFile) {
						return nil, err
					}
					return body, nil
				}
			}
		}
	}
	return nil, nil
}

// releaseAliases lists every identity the vault may know an indexer release
// by, its legacy file names included, in the lookup's order of precedence.
func (c *Client) releaseAliases(r core.Release, legacy []string) []vault.Alias {
	aliases := make([]vault.Alias, 0, 8)
	for _, id := range c.nzbIdentities(r) {
		if id != "" {
			aliases = append(aliases, vault.Alias{Indexer: c.indexerID(), ID: id})
		}
	}
	for _, id := range legacy {
		aliases = append(aliases, vault.Alias{Indexer: vault.LegacyAliasIndexer, ID: id})
	}
	return aliases
}

// DeadHereKey names the stored record an indexer release resolves to when an
// article check proved that record dead on the current providers, so the
// owner's explicit check can test the stored copy again and record the result
// there. It only reads the vault: nothing is downloaded and Play keeps
// refusing the release until a check finds it whole. "" for every other
// release.
func (c *Client) DeadHereKey(ctx context.Context, r core.Release) (vault.Key, error) {
	known, ok := c.vault.(vault.AliasOutcomes)
	if !ok || isPluginNZB(ctx) || isPluginSearchNZB(r) {
		return "", nil
	}
	k, found, err := known.ByAliases(ctx, c.releaseAliases(r, c.legacyNZBIDs(nzbReleaseIDs(r))))
	if err != nil || !found || k.State != vault.OutcomeLive || !k.DeadHere {
		return "", err
	}
	return k.Key, nil
}

// rejectedAnswer repeats a rejected download's answer: an executable is
// refused; a sparse document is served from the stored copy while it is
// kept, and is missing once the rejected cap dropped it.
func (c *Client) rejectedAnswer(ctx context.Context, known vault.AliasOutcomes, k vault.Known) ([]byte, error) {
	if k.Reason == vault.RejectExecutable {
		return nil, core.ErrNotMediaFile
	}
	if k.State == vault.OutcomeRejected {
		if rec, err := known.RejectedRecord(ctx, k.Key); err == nil && len(rec.XML) > 0 {
			return bytes.Clone(rec.XML), nil
		}
	}
	return nil, vault.ErrPayloadMissing
}

// nameUnder queues the request's own identities that do not name k yet.
// The queue is bounded and drops its oldest work when full.
func (c *Client) nameUnder(known vault.AliasOutcomes, k vault.Known, aliases []vault.Alias) {
	var missing []vault.Alias
	for _, a := range aliases {
		if a.Indexer == c.indexerID() && !slices.Contains(k.Matched, a) {
			missing = append(missing, a)
		}
	}
	if len(missing) > 0 {
		c.queueUsageJob(func(ctx context.Context) error { return known.AddAliases(ctx, k.Key, missing) })
	}
}
