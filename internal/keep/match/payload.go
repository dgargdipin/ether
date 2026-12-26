package match

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Choose from the actual list before testing selection. Filtering first
// could turn a pack into a misleading single-file match or shift an index.
func choose(t *core.Title, r core.Release, files []debrid.KeepFile) (debrid.File, keep.Selection, bool) {
	var selection keep.Selection
	var list []debrid.File
	var target core.ReleaseTarget
	if r.Target != nil {
		target = *r.Target
	}
	if t.Type == core.TypeEpisode && target.Episode == 0 {
		target.Season, target.Episode = t.Season, t.Episode
		target.AbsoluteEpisode = t.AbsoluteEpisode
	}
	seen := map[string]bool{}
	for _, f := range files {
		if f.Path == "" || strings.Contains(f.Path, "://") || seen[f.Path] {
			return debrid.File{}, selection, false
		}
		seen[f.Path] = true
		list = append(list, debrid.File{Path: f.Path, Size: f.Size})
		if f.Selected {
			selection.Paths = append(selection.Paths, f.Path)
		}
	}
	chosen, err := debrid.ChooseKeepFile(list, &target)
	if err != nil || chosen.Size <= 0 || !selection.Covers(chosen.Path) {
		return chosen, selection, false
	}
	// A ranked target identifies the requested season, not the season
	// of an unqualified E02 inside a multi-season pack.
	if t.Type == core.TypeEpisode && t.Season > 0 {
		normalized := strings.ReplaceAll(chosen.Path, "\\", "/")
		info := releaseparse.Parse(path.Base(normalized))
		if len(info.Episodes) > 0 && len(info.Seasons) == 0 {
			seasons := releaseparse.FolderSeasons(normalized)
			if len(seasons) == 0 {
				seasons = r.Info.Seasons
			}
			if len(seasons) == 0 {
				seasons = releaseparse.Parse(r.Name).Seasons
			}
			if len(seasons) != 1 || seasons[0] != target.Season {
				return chosen, selection, false
			}
		}
	}
	// A second independently resolvable copy is ambiguous. Keep all the
	// other files together so the chooser retains pack context.
	if t.Type == core.TypeEpisode && target.ExactFile == "" && target.FileIndex == nil && target.FileSelector == nil {
		rest := slices.DeleteFunc(list, func(f debrid.File) bool { return f.Path == chosen.Path })
		if _, err := debrid.ChooseKeepFile(rest, &target); err == nil {
			return chosen, selection, false
		}
	}
	return chosen, selection, true
}

func covers(rec *vault.Record, key vault.Key, b keep.Binding) bool {
	return rec != nil && rec.Kind == vault.KindTorrent && rec.Torrent != nil && vault.TorrentKey(rec.Torrent.InfoHash) == key && slices.ContainsFunc(rec.Torrent.Files, func(f vault.TorrentFile) bool { return f.Path == b.FilePath && f.Size == b.FileSize })
}

// A missing payload is recoverable from the item itself. Preserve richer
// metadata whenever the existing record already describes the chosen file.
// The vault entry is read first: a dead copy is never bound or revived. The
// record is private when the release, the entry or the hash record says so,
// one step stricter than Play's per-copy rule, because an unattended job
// must not bind a public twin of a private torrent as public. A private
// record is written with a bare hash; tracker data is never carried over.
func (p *pass) descriptor(ctx context.Context, r core.Release, files []debrid.KeepFile, b keep.Binding) (vault.Key, bool, error) {
	key := vault.TorrentKey(r.InfoHash)
	entry, err := p.Vault.Entry(ctx, key)
	switch {
	case errors.Is(err, vault.ErrNotFound):
	case err != nil:
		return "", false, err
	case entry.Health == vault.HealthDead:
		return "", false, vault.ErrDead
	}
	private := r.Private || err == nil && entry.Private || core.PrivateHashSeen(r.InfoHash)
	old, err := p.Vault.Get(ctx, key)
	if err == nil && covers(old, key, b) && (!private || entry.Private) {
		return key, private, nil
	}
	if err != nil && !errors.Is(err, vault.ErrNotFound) && !errors.Is(err, vault.ErrPayloadMissing) {
		return "", false, err
	}
	var vs []vault.TorrentFile
	known := map[string]int{}
	if old != nil && old.Torrent != nil {
		if old.Torrent.InfoHash != r.InfoHash {
			return "", false, vault.ErrPayloadMissing
		}
		vs = slices.Clone(old.Torrent.Files)
		for i, f := range vs {
			known[f.Path] = i
		}
	}
	for _, f := range files {
		if i, ok := known[f.Path]; ok {
			if vs[i].Size > 0 && vs[i].Size != f.Size {
				return "", false, vault.ErrPayloadMissing
			}
			vs[i].Size = f.Size
			continue
		}
		vs = append(vs, vault.TorrentFile{Path: f.Path, Size: f.Size})
	}
	r.Private = private
	r.SetTorrentSource("", nil)
	r.MagnetURL = ""
	req := vault.TorrentRecord(r, vs, nil)
	if !private && old != nil && old.Torrent != nil {
		req.Torrent.Magnet = old.Torrent.Magnet
	}
	stored, err := p.Vault.Put(ctx, req)
	if err != nil {
		return "", false, err
	}
	rec, err := p.Vault.Get(ctx, key)
	if err != nil || stored != key || !covers(rec, key, b) {
		return "", false, vault.ErrPayloadMissing
	}
	return key, private, nil
}

// Match the resolver vault freshness window, but require member evidence.
const memberFreshness = time.Hour

func (p *pass) usenet(ctx context.Context, t *core.Title, r core.Release, now time.Time) (decision, string, error) {
	key := vault.KeyOf(r)
	if key == "" && strings.HasPrefix(r.ContentID, "nzb:") {
		key = vault.Key(r.ContentID)
	}
	if key == "" {
		id := r.ID
		if r.Target != nil && r.Target.PackID != "" {
			id = r.Target.PackID
		}
		source := r.IndexerID
		if source == "" {
			source = vault.LegacyAliasIndexer
		}
		k, ok, err := p.Vault.ByAlias(ctx, source, id)
		if err != nil {
			return decision{}, "missing", err
		}
		if !ok {
			return decision{}, "not-held", nil
		}
		key = k
	}
	entry, err := p.Vault.Entry(ctx, key)
	if errors.Is(err, vault.ErrNotFound) {
		return decision{}, "not-held", nil
	}
	if err == nil && (entry.Private || entry.Health == vault.HealthDead) {
		return decision{}, "not-held", nil
	}
	if err != nil || entry.Kind != vault.KindUsenet {
		return decision{}, "missing", err
	}
	rec, err := p.Vault.Get(ctx, key)
	if err != nil || rec == nil || rec.NZB == nil || vault.ContentKey(rec.NZB) != key || rec.Layout == nil {
		return decision{}, "missing", err
	}
	var files []debrid.KeepFile
	for _, m := range rec.Layout.Members {
		files = append(files, debrid.KeepFile{Path: m.Name, Size: m.Size, Selected: true})
	}
	f, _, ok := choose(t, r, files)
	if !ok {
		return decision{}, "wrong-file", nil
	}
	idx := slices.IndexFunc(rec.Layout.Members, func(m vault.Member) bool { return m.Name == f.Path })
	// The layout records the first number parsed from the filename. The
	// chooser has already resolved the catalogue numbering and aliases.
	member := rec.Layout.Members[idx]
	if p.MemberHealth == nil || p.UsenetFingerprint == "" {
		return decision{}, "health-unverified", nil
	}
	health, at := p.MemberHealth(ctx, key, member)
	if health != vault.HealthOK || at.After(now) || now.Sub(at) >= memberFreshness {
		return decision{}, "health-unverified", nil
	}
	// A served pack has no provider item ID. Use a stable per-member
	// identity so another episode cannot overwrite this route's coverage.
	itemID := fmt.Sprintf("member:%x", sha256.Sum256([]byte(member.Name)))
	return decision{
		hold:    keep.Hold{ReleaseID: r.ID, Protocol: core.ProtocolUsenet, ContentKey: string(key), VaultKey: string(key), Name: r.Name, Size: r.Size, VerifiedAt: at},
		binding: keep.Binding{FilePath: f.Path, FileSize: f.Size, BoundBy: keep.BoundByMatch},
		routes:  []keep.Route{{ProviderID: "usenet", ItemID: itemID, AccountFP: p.UsenetFingerprint, Origin: keep.OriginServed, Status: keep.RoutePresent, Selection: keep.Selection{Paths: []string{f.Path}}, SeenAt: at}},
	}, "matched", nil
}
