package vault

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

const ArrPendingSource = "import:arr-pending"
const arrRetryLifetime = 24 * time.Hour

func init() {
	store.RegisterAfter("vault_arr_retention", "vault")
	store.Register("vault_arr_retention", 1, `
CREATE INDEX vault_arr_pending_expiry ON vault_releases(last_used,key)
 WHERE source='import:arr-pending' AND dead=0 AND owner_match=0;
`)
}

// RetainArrStream promotes the payload in the transaction that publishes its
// immutable stream descriptor. Retention survives removal of the history row.
func RetainArrStream(ctx context.Context, tx *sql.Tx, k Key) error {
	res, err := tx.ExecContext(ctx, `UPDATE vault_releases
 SET source=CASE WHEN source='import:arr-pending' THEN 'import:arr' ELSE source END
 WHERE key=? AND dead=0`, k)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrNotFound
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO vault_aliases(indexer_id,release_id,key)
 VALUES('import:arr',?,?) ON CONFLICT(indexer_id,release_id) DO UPDATE SET key=excluded.key,added=0`, string(k), k)
	return err
}

func recordKey(r *Record) Key {
	if r.Torrent != nil {
		return TorrentKey(r.Torrent.InfoHash)
	}
	return ContentKey(r.NZB)
}
func (v *library) passwords(r *Record, seal bool) error {
	if r.NZB == nil {
		return nil
	}
	for _, field := range passwordFields {
		if seal && len(r.NZB.Meta[field]) > 0 {
			r.NZB.Meta[field] = slices.DeleteFunc(r.NZB.Meta[field], func(s string) bool { return s == "" })
		}
		for i, s := range r.NZB.Meta[field] {
			if v.Sealer == nil {
				return errors.New("vault: password requires credential sealer")
			}
			label := "vault/" + string(r.Key) + "/" + field
			if seal {
				x, e := v.Sealer.Seal(label, []byte(s))
				if e != nil {
					return e
				}
				r.NZB.Meta[field][i] = x
			} else {
				x, e := v.Sealer.Unseal(label, s)
				if e != nil {
					return e
				}
				r.NZB.Meta[field][i] = string(x)
			}
		}
	}
	return nil
}
func (v *library) Get(ctx context.Context, k Key) (*Record, error) {
	l, e := v.loc(ctx, v.DB, k)
	if e != nil {
		return nil, e
	}
	// Check the indexed frame even on a cache hit: a restore may leave
	// the index intact while removing or replacing its packs.
	b, e := v.read(l)
	if e != nil {
		if errors.Is(e, ErrPayloadMissing) {
			v.emitPayloadMissing(ctx, k, l.pack)
		}
		return nil, e
	}
	v.cacheMu.Lock()
	for i, c := range v.cache {
		if c.key == k && c.loc == l {
			copy(v.cache[1:i+1], v.cache[:i])
			v.cache[0] = c
			v.cacheMu.Unlock()
			return cloneRecord(c.r), nil
		}
	}
	v.cacheMu.Unlock()
	r, e := Decode(b[12:])
	if e != nil || r.Key != k {
		v.emitPayloadMissing(ctx, k, l.pack)
		return nil, ErrPayloadMissing
	}
	if e = v.passwords(r, false); e != nil {
		return nil, e
	}
	if r.NZB != nil {
		r.Password = r.NZB.Password()
		r.XML, _ = r.NZB.Subset(func(*nzb.File) bool { return true })
	}
	if len(b) < 1<<20 && len(r.XML) < 8<<20 {
		v.cacheMu.Lock()
		v.cache = append([]cached{{k, l, r}}, v.cache...)
		if len(v.cache) > 4 {
			v.cache = v.cache[:4]
		}
		v.cacheMu.Unlock()
		return cloneRecord(r), nil
	}
	return r, nil
}
func (v *library) RejectedRecord(ctx context.Context, k Key) (*Record, error) {
	l, e := v.locIn(ctx, v.DB, k, rejectedDead)
	if e != nil {
		return nil, e
	}
	b, e := v.read(l)
	if e != nil {
		return nil, e
	}
	r, e := Decode(b[12:])
	if e != nil || r.Key != k {
		return nil, ErrPayloadMissing
	}
	if e = v.passwords(r, false); e != nil {
		return nil, e
	}
	r.Password = r.NZB.Password()
	r.XML, _ = r.NZB.Subset(func(*nzb.File) bool { return true })
	return r, nil
}

func cloneRecord(r *Record) *Record {
	c := *r
	c.XML = slices.Clone(r.XML)
	c.Par2 = slices.Clone(r.Par2)
	if r.NZB != nil {
		d := *r.NZB
		d.Meta = map[string][]string{}
		for k, v := range r.NZB.Meta {
			d.Meta[k] = slices.Clone(v)
		}
		d.Files = slices.Clone(d.Files)
		for i, f := range d.Files {
			x := *f
			x.Groups = slices.Clone(f.Groups)
			x.Segments = slices.Clone(f.Segments)
			for j, s := range x.Segments {
				x.Segments[j].Alternates = slices.Clone(s.Alternates)
			}
			d.Files[i] = &x
		}
		c.NZB = &d
	}
	if r.Torrent != nil {
		t := *r.Torrent
		t.Files = slices.Clone(t.Files)
		t.Info = slices.Clone(t.Info)
		c.Torrent = &t
	}
	if r.Layout != nil {
		l := *r.Layout
		l.Members = slices.Clone(l.Members)
		for i, m := range l.Members {
			l.Members[i].Extents = slices.Clone(m.Extents)
		}
		l.Volumes = slices.Clone(l.Volumes)
		l.FirstArticles = map[int][]byte{}
		for i, b := range r.Layout.FirstArticles {
			l.FirstArticles[i] = slices.Clone(b)
		}
		c.Layout = &l
	}
	return &c
}
func first(a []int) int {
	if len(a) > 0 {
		return a[0]
	}
	return 0
}
func (v *library) Put(ctx context.Context, p PutRequest) (Key, error) {
	return v.put(ctx, p, true)
}

func (v *library) put(ctx context.Context, p PutRequest, enforceCap bool) (Key, error) {
	if p.PluginNZBID != "" && p.Release.IndexerID == "" {
		return "", invalid
	}
	r := Record{Name: p.Release.Name, Kind: KindUsenet}
	var size int64
	segments := 0
	if p.Torrent != nil {
		t := *p.Torrent
		t.InfoHash = strings.ToLower(t.InfoHash)
		if t.InfoHash == "" {
			return "", invalid
		}
		r.Kind = KindTorrent
		r.Torrent = &t
		for _, f := range t.Files {
			size += f.Size
		}
	} else {
		d, e := nzb.ParseMedia(p.NZB)
		if e != nil {
			if p.KeepRejected {
				return v.putRejected(ctx, p, e)
			}
			return "", e
		}
		r.NZB = d
		size = d.TotalBytes()
		for _, f := range d.Files {
			segments += len(f.Segments)
		}
		if r.Name == "" {
			for _, name := range d.Meta["name"] {
				if name != "" {
					r.Name = name
					break
				}
			}
			if r.Name == "" {
				r.Name = d.Files[0].Name
			}
		}
	}
	k := recordKey(&r)
	pluginDocument := p.PluginNZBID != "" && r.NZB != nil
	if pluginDocument {
		k = PluginNZBKey(p.Release.IndexerID, p.PluginNZBID, k)
	}
	r.Key = k
	if p.Release.Size > 0 {
		size = p.Release.Size
	}
	if e := v.passwords(&r, true); e != nil {
		return "", e
	}
	info := releaseparse.Parse(r.Name)
	ranking := p.Release.Info
	if ranking.Title == "" {
		ranking = info
	}
	metadata, err := json.Marshal(ranking)
	if err != nil {
		return "", err
	}
	source := p.Source
	if source == "" {
		source = p.Release.IndexerID
	}
	var written bool
	var writtenLoc location
	// Stores that bring new evidence clear a Dead seen on the current
	// providers; the same post from another indexer brings none.
	clears := r.Torrent != nil || p.OwnerMatch || strings.HasPrefix(source, "import:") || source == "legacy:nzb"
	var checkedCap *quotaCap
	var quotaUsed int64
	var quotaCount int
	titleKey := releaseparse.NormalizeTitle(info.Title)
	year := info.Year
	season, episode := first(info.Seasons), first(info.Episodes)
	binding := p.Binding
	if !p.OwnerMatch || binding == (TitleBinding{}) {
		binding.IDs = p.Release.TitleIDs
	}
	binding.IDs.IMDB = strings.ToLower(strings.TrimSpace(binding.IDs.IMDB))
	if p.OwnerMatch {
		if norm := releaseparse.NormalizeTitle(p.TitleKey); norm != "" {
			titleKey = norm
		} else if trimmed := strings.ToLower(strings.TrimSpace(p.TitleKey)); trimmed != "" {
			titleKey = trimmed
		}
		if p.Year > 0 || p.Binding != (TitleBinding{}) {
			year = p.Year
		}
		season, episode = p.Season, p.Episode
	}
	e := v.write(ctx, func(tx *sql.Tx) error {
		l, e := v.loc(ctx, tx, k)
		write := true
		var pendingPluginFrame []byte
		if e == nil {
			if b, readErr := v.read(l); readErr == nil {
				write = false
				if r.Torrent != nil && (len(r.Torrent.Files) > 0 || len(r.Torrent.Info) > 0) {
					old, e := Decode(b[12:])
					if e != nil {
						return e
					}
					if old.Torrent == nil {
						return invalid
					}
					if len(r.Torrent.Files) == 0 {
						r.Torrent.Files = old.Torrent.Files
					}
					if len(r.Torrent.Info) == 0 {
						r.Torrent.Info = old.Torrent.Info
					}
					if r.Torrent.Magnet == "" {
						r.Torrent.Magnet = old.Torrent.Magnet
					}
					r.Layout = old.Layout
					write = true
				}
				// A repeat of this record can supply a password the stored
				// copy lacks. Plugin records only merge within their own key.
				if r.NZB != nil {
					if merged, ok := v.mergePasswords(b[12:], r.NZB.Meta); ok {
						r = *merged
						r.Key = k
						write = true
						clears = true
					}
				}
			}
		} else if !errors.Is(e, ErrNotFound) && !errors.Is(e, ErrPayloadMissing) {
			return e
		}
		if write {
			b, e := Encode(&r)
			if e != nil {
				return e
			}
			if pluginDocument {
				// Stage the new size in this transaction so quota checks use the
				// final row and aliases before anything is appended to the pack.
				pendingPluginFrame = frame(b)
				l = location{length: len(pendingPluginFrame)}
			} else {
				l, e = v.appendFrame(frame(b))
				if e != nil {
					return e
				}
				written = true
				writtenLoc = l
			}
			now := v.Now().Unix()
			_, e = tx.ExecContext(ctx, `INSERT INTO vault_releases(key,name,name_sort,kind,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info,tvdb,imdb) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
				ON CONFLICT(key) DO UPDATE SET pack=excluded.pack,off=excluded.off,len=excluded.len,crc=excluded.crc,holders=excluded.holders,
					size=CASE WHEN excluded.size>0 THEN excluded.size ELSE vault_releases.size END,
					last_used=CASE WHEN vault_releases.dead<>0 THEN excluded.last_used ELSE vault_releases.last_used END`, k, r.Name, foldNameSort(r.Name), r.Kind, titleKey, binding.IDs.TMDB, year, season, episode, size, segments, l.pack, l.off, l.length, l.crc, v.node(), source, now, now, flag(p.Private || p.Release.Private), p.ProfileFP, string(metadata), binding.IDs.TVDB, binding.IDs.IMDB)
			if e != nil {
				return e
			}
			if r.Torrent != nil && r.Layout == nil {
				var m []Member
				for _, f := range r.Torrent.Files {
					m = append(m, Member{Name: f.Path, Size: f.Size, Season: f.Season, Episode: f.Episode})
				}
				if e = members(ctx, tx, k, m); e != nil {
					return e
				}
			}
		}
		// A Dead seen on the current providers outlives eviction and an
		// ordinary store; a removed record's tombstone does not.
		keep := `(?=0 AND dead IN (0,2) AND ` + stickyDead + `)`
		args := []any{flag(p.Private || p.Release.Private), p.ProfileFP, p.ProfileFP}
		stickyArgs := v.stickyArgs()
		for range 3 {
			args = append(append(append(args, flag(clears)), stickyArgs...), HealthDead)
		}
		// Recheck under the row lock so Keep cannot revive a dead release.
		keepGuard := ""
		args = append(args, k)
		if core.KeepWork(ctx) {
			keepGuard = " AND health<>?"
			args = append(args, HealthDead)
		}
		res, e := tx.ExecContext(ctx, `UPDATE vault_releases
			SET private=CASE WHEN ?=1 THEN 1 ELSE private END,
				profile_fp=CASE WHEN ?<>'' THEN ? ELSE profile_fp END,
				health=CASE WHEN `+keep+` THEN health WHEN dead<>0 OR health=? THEN 0 ELSE health END,
				health_at=CASE WHEN `+keep+` THEN health_at WHEN dead<>0 OR health=? THEN 0 ELSE health_at END,
				outcome_scope=CASE WHEN `+keep+` THEN outcome_scope WHEN dead<>0 OR health=? THEN '' ELSE outcome_scope END,
				dead=0
			WHERE key=?`+keepGuard, args...)
		if e != nil {
			return e
		}
		if keepGuard != "" {
			if n, e := res.RowsAffected(); e != nil {
				return e
			} else if n == 0 {
				return ErrDead
			}
		}
		if p.OwnerMatch {
			now := v.Now().Unix()
			_, e = tx.ExecContext(ctx, `UPDATE vault_releases SET owner_match=1,catalog_key=?,title_type=?,tmdb=?,tvdb=?,imdb=?,title_key=?,year=?,season=?,episode=?,name=CASE WHEN ?<>'' THEN ? ELSE name END,name_sort=CASE WHEN ?<>'' THEN ? ELSE name_sort END,info=?,last_used=? WHERE key=?`,
				binding.Key, binding.Type, binding.IDs.TMDB, binding.IDs.TVDB, binding.IDs.IMDB, titleKey, year, season, episode, p.Release.Name, p.Release.Name, p.Release.Name, foldNameSort(p.Release.Name), string(metadata), now, k)
			if e != nil {
				return e
			}
		} else if binding.IDs != (core.IDs{}) {
			// The write predicate protects intentional blanks, including when a
			// correction commits concurrently with a descriptor reimport.
			ids := binding.IDs
			_, e = tx.ExecContext(ctx, `UPDATE vault_releases
				SET tmdb=COALESCE(NULLIF(tmdb,0),?),tvdb=COALESCE(NULLIF(tvdb,0),?),imdb=COALESCE(NULLIF(imdb,''),?)
				WHERE key=? AND owner_match=0 AND (tmdb=0 OR ?=0 OR tmdb=?)
					AND (tvdb=0 OR ?=0 OR tvdb=?) AND (imdb='' OR ?='' OR imdb=?)`,
				ids.TMDB, ids.TVDB, ids.IMDB, k, ids.TMDB, ids.TMDB, ids.TVDB, ids.TVDB, ids.IMDB, ids.IMDB)
			if e != nil {
				return e
			}
		}
		if p.Release.ID != "" {
			ids := []string{p.Release.ID}
			cacheID := p.Release.ID
			if t := p.Release.Target; t != nil && t.PackID != "" && t.PackID != cacheID {
				cacheID = t.PackID
				ids = append(ids, cacheID)
			}
			for _, id := range append(ids, p.Aliases...) {
				_, e = tx.ExecContext(ctx, `INSERT INTO vault_aliases(indexer_id,release_id,key) VALUES(?,?,?) ON CONFLICT(indexer_id,release_id) DO UPDATE SET key=excluded.key,added=0`, p.Release.IndexerID, id, k)
				if e != nil {
					return e
				}
			}
			if r.Kind == KindUsenet && p.Release.IndexerID != LegacyAliasIndexer && p.Release.IndexerID != IndexerID && p.Release.IndexerID != "import:arr" && p.Release.IndexerID != ArrPendingSource {
				_, e = tx.ExecContext(ctx, `UPDATE vault_releases SET cache_id=? WHERE key=? AND cache_id=''`, cacheID, k)
				if e != nil {
					return e
				}
			}
		}
		if pluginDocument {
			_, e = tx.ExecContext(ctx, `INSERT INTO vault_aliases(indexer_id,release_id,key) VALUES(?,?,?)
				ON CONFLICT(indexer_id,release_id) DO UPDATE SET key=excluded.key,added=0`,
				p.Release.IndexerID, p.PluginNZBID, k)
			if e != nil {
				return e
			}
		}
		if r.Kind == KindUsenet && !pluginDocument {
			if err := publishVaultParts(ctx, tx, k, v.partsCatalogue); err != nil {
				return err
			}
		}

		if p.Source == ArrPendingSource {
			if _, err := tx.ExecContext(ctx, `UPDATE vault_releases SET last_used=?
 WHERE key=? AND source='import:arr-pending'`, v.Now().Unix(), k); err != nil {
				return err
			}
		}
		if pluginDocument {
			if err := v.evictPluginQuota(ctx, tx, true, k); err != nil || !write {
				return err
			}
			l, err := v.appendFrame(pendingPluginFrame)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE vault_releases SET pack=?,off=?,crc=? WHERE key=?`, l.pack, l.off, l.crc, k)
			written = true
			writtenLoc = l
			return err
		}
		cap := v.cap.Load()
		if enforceCap && cap != nil && (write || !cap.checked.Load()) {
			if err := v.evictAtCap(ctx, tx, cap.bytes, k); err != nil {
				return err
			}
			checkedCap = cap
		}
		if (write || checkedCap != nil) && v.Events != nil && cap != nil {
			_ = tx.QueryRowContext(ctx, `WITH `+vaultQuotaCTEs+`
				SELECT COALESCE(sum(bytes),0), count(*) FROM quota_entries`).Scan(&quotaUsed, &quotaCount)
		}
		return nil
	})
	if e == nil {
		v.invalidateSearchProbeCache()
	}
	if e == nil && checkedCap != nil {
		checkedCap.checked.Store(true)
	}
	if e == nil && written && v.Events != nil {
		v.publishEvent(events.EventVaultRecordStored, events.VaultRecordStoredPayload{
			VaultKey:        string(k),
			Kind:            string(r.Kind),
			TitleKey:        titleKey,
			ReleaseName:     r.Name,
			SizeBytes:       size,
			CompressedBytes: int64(writtenLoc.length),
			PackID:          writtenLoc.pack,
		}, events.WithCorrelation(events.Correlation{TitleID: titleKey}))
	}
	if e == nil && !pluginDocument && (written || checkedCap != nil) && v.Events != nil {
		v.checkQuotaWarning(quotaUsed, v.capBytes(), quotaCount)
	}
	return k, e
}

// rejectedDead marks a rejected record in the dead column: every reader
// that filters dead=0 skips it, and its payload is never served.
const rejectedDead = 3

// rejectedEvicted marks a rejected record whose payload the rejected cap
// dropped; the row and its aliases stay as its tombstone.
const rejectedEvicted = 4

// rejectedCapShare: with a vault cap, rejected payloads may use this
// fraction of it (a tenth), oldest dropped first.
const rejectedCapShare = 10

// rejectedDefaultBytes is the rejected payload allowance of a vault without
// a cap, as plugin NZBs have their own (pluginNZBCapBytes).
var rejectedDefaultBytes int64 = 2 << 30

// kindRejected keeps rejected rows out of every lookup that reads usenet
// tombstones, including those of older versions after a downgrade.
const kindRejected = "rejected"

// rejectedRowLimit bounds rejected records in both states, with or without
// their payload (a row and its aliases, under a kilobyte each). Past it the
// oldest are deleted, and such a release may be downloaded once more.
var rejectedRowLimit = 100_000

// rejectedAliasLimit bounds the release ids kept for one rejected document;
// past it the oldest go, and such an id may be downloaded once more.
const rejectedAliasLimit = 64

// The retention statements name the rejected states as literals, matching
// the predicate of the partial index vault_rejected_order (vault v23), so
// they read rejected rows only. A bound dead=? cannot use a partial index.
const (
	rejectedRowsWhere = `dead IN (3,4)`
	rejectedBytesSQL  = `SELECT COALESCE(sum(len),0) FROM vault_releases WHERE ` + rejectedRowsWhere + ` AND dead=3`
	rejectedEvictSQL  = `WITH candidates AS (
			SELECT key, sum(len) OVER (ORDER BY added,key) - len AS prior FROM vault_releases WHERE ` + rejectedRowsWhere + ` AND dead=3)
		UPDATE vault_releases SET dead=4 WHERE key IN (SELECT key FROM candidates WHERE prior<?)`
	rejectedRowsSQL   = `SELECT count(*) FROM vault_releases WHERE ` + rejectedRowsWhere
	rejectedOldestSQL = `SELECT key FROM vault_releases WHERE ` + rejectedRowsWhere + ` AND key<>? ORDER BY added,key LIMIT ?`
)

// rejectedBudget is the byte allowance for rejected payloads: a tenth of the
// vault cap, or rejectedDefaultBytes without one. A cap too small for any
// payload keeps none.
func (v *library) rejectedBudget() int64 {
	if c := v.capBytes(); c > 0 {
		return c / rejectedCapShare
	}
	return rejectedDefaultBytes
}

// retainRejected applies rejected retention: payloads beyond the byte
// allowance are dropped oldest first (the row stays as a tombstone), the
// record just written included when it alone no longer fits; then rows
// beyond rejectedRowLimit are deleted oldest first with their aliases,
// never keep's row.
func (v *library) retainRejected(ctx context.Context, tx *sql.Tx, keep Key) error {
	var total int64
	if e := tx.QueryRowContext(ctx, rejectedBytesSQL).Scan(&total); e != nil {
		return e
	}
	if limit := v.rejectedBudget(); total > limit {
		if _, e := tx.ExecContext(ctx, rejectedEvictSQL, total-limit); e != nil {
			return e
		}
	}
	var rows int
	if e := tx.QueryRowContext(ctx, rejectedRowsSQL).Scan(&rows); e != nil || rows <= rejectedRowLimit {
		return e
	}
	for _, table := range []string{"vault_aliases", "vault_releases"} {
		if _, e := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE key IN (`+rejectedOldestSQL+`)`, keep, rows-rejectedRowLimit); e != nil {
			return e
		}
	}
	return nil
}

// putRejected keeps an NZB that parse refused as executable or too sparse.
// It returns cause either way, so callers act exactly as on a refused put.
func (v *library) putRejected(ctx context.Context, p PutRequest, cause error) (Key, error) {
	var doc *nzb.NZB
	var reason string
	switch {
	case errors.Is(cause, core.ErrNotMediaFile):
		doc, _ = nzb.Parse(p.NZB)
		reason = RejectExecutable
	case errors.Is(cause, nzb.ErrTooManyMissingPieces):
		doc, _ = nzb.ParseKeepingSparse(p.NZB)
		reason = RejectSparse
	}
	if doc == nil || doc.ContentID() == "" {
		return "", cause
	}
	r := Record{Kind: KindUsenet, Name: p.Release.Name, NZB: doc}
	r.Key = Key(RejectedKeyPrefix+reason+":") + ContentKey(doc)
	if r.Name == "" {
		r.Name = doc.MetaValue("name")
	}
	if r.Name == "" {
		r.Name = doc.Files[0].Name
	}
	size, segments := doc.TotalBytes(), 0
	for _, f := range doc.Files {
		segments += len(f.Segments)
	}
	if p.Release.Size > 0 {
		size = p.Release.Size
	}
	if v.passwords(&r, true) != nil {
		return "", cause
	}
	ids := p.Release.TitleIDs
	// Keeping a rejected document is background work: it waits behind the
	// database's background writers, never ahead of a foreground write.
	release, err := store.BackgroundWrite(ctx, v.DB)
	if err != nil {
		return "", cause
	}
	defer release()
	err = v.write(ctx, func(tx *sql.Tx) error {
		if l, e := v.locIn(ctx, tx, r.Key, rejectedDead); e == nil {
			if _, e = v.read(l); e == nil {
				if e = v.rejectedAliases(ctx, tx, p, r.Key); e != nil {
					return e
				}
				return v.retainRejected(ctx, tx, r.Key)
			}
		} else if !errors.Is(e, ErrNotFound) && !errors.Is(e, ErrPayloadMissing) {
			return e
		}
		b, e := Encode(&r)
		if e != nil {
			return e
		}
		// A document larger than the whole rejected allowance keeps only
		// its tombstone.
		dead, l, f := rejectedDead, location{}, frame(b)
		if int64(len(f)) > v.rejectedBudget() {
			dead = rejectedEvicted
		} else if l, e = v.appendFrame(f); e != nil {
			return e
		}
		// The row carries no release name or metadata derived from it:
		// nothing lists or searches rejected rows. The stored document
		// keeps its own.
		now := v.Now().Unix()
		_, e = tx.ExecContext(ctx, `INSERT INTO vault_releases(key,name,name_sort,kind,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info,tvdb,imdb,dead,outcome_reason)
			VALUES(?,'','',?,'',?,0,0,0,?,?,?,?,?,?,?,?,?,?,?,?,'{}',?,?,?,?)
			ON CONFLICT(key) DO UPDATE SET pack=excluded.pack,off=excluded.off,len=excluded.len,crc=excluded.crc,holders=excluded.holders,dead=excluded.dead,
				name='',name_sort='',title_key='',year=0,season=0,episode=0,info='{}',
				added=CASE WHEN excluded.dead=3 THEN excluded.added ELSE vault_releases.added END`,
			r.Key, kindRejected, ids.TMDB,
			size, segments, l.pack, l.off, l.length, l.crc, v.node(), cmp.Or(p.Source, p.Release.IndexerID), now, now, flag(p.Private || p.Release.Private), "",
			ids.TVDB, strings.ToLower(strings.TrimSpace(ids.IMDB)), dead, reason)
		if e != nil {
			return e
		}
		if e = v.rejectedAliases(ctx, tx, p, r.Key); e != nil {
			return e
		}
		return v.retainRejected(ctx, tx, r.Key)
	})
	if err != nil {
		return "", cause
	}
	return r.Key, &RejectedError{Key: r.Key, Reason: reason, Err: cause}
}

// rejectedAliases never repoints an alias that already names a record.
func (v *library) rejectedAliases(ctx context.Context, tx *sql.Tx, p PutRequest, k Key) error {
	if p.Release.ID == "" {
		return nil
	}
	ids := []string{p.Release.ID}
	if t := p.Release.Target; t != nil && t.PackID != "" && t.PackID != p.Release.ID {
		ids = append(ids, t.PackID)
	}
	now := v.Now().UnixNano()
	for _, id := range append(ids, p.Aliases...) {
		if _, e := tx.ExecContext(ctx, `INSERT INTO vault_aliases(indexer_id,release_id,key,added) VALUES(?,?,?,?)
			ON CONFLICT(indexer_id,release_id) DO NOTHING`, p.Release.IndexerID, id, k, now); e != nil {
			return e
		}
	}
	return trimAddedAliases(ctx, tx, k)
}

// trimAddedAliases keeps a record's newest 64 aliases among those added
// with a time (a rejected record's, and those AddAliases names). Aliases an
// ordinary store wrote carry no time and are never trimmed.
func trimAddedAliases(ctx context.Context, tx *sql.Tx, k Key) error {
	_, e := tx.ExecContext(ctx, `DELETE FROM vault_aliases WHERE key=? AND (indexer_id,release_id) IN
		(SELECT indexer_id,release_id FROM vault_aliases WHERE key=? AND added>0 ORDER BY added DESC,indexer_id DESC,release_id DESC LIMIT 1000000000 OFFSET ?)`,
		k, k, rejectedAliasLimit)
	return e
}

func (v *library) emitPayloadMissing(ctx context.Context, k Key, packID string) {
	if v == nil || v.Events == nil {
		return
	}
	var titleKey string
	if v.DB != nil {
		_ = v.DB.QueryRowContext(ctx, `SELECT title_key FROM vault_releases WHERE key=?`, k).Scan(&titleKey)
	}
	v.publishEvent(events.EventVaultPayloadMissing, events.VaultPayloadMissingPayload{
		VaultKey: string(k),
		PackID:   packID,
		NodeID:   v.node(),
		TitleKey: titleKey,
	}, events.WithCorrelation(events.Correlation{TitleID: titleKey}))
}

// quotaEvicted distinguishes deliberate eviction from historical NZB
// tombstones, which still suppress repeat grabs.
const quotaEvicted = 2

func (v *library) evict(ctx context.Context, tx *sql.Tx, keep ...Key) error {
	if err := v.evictAtCap(ctx, tx, v.capBytes(), keep...); err != nil {
		return err
	}
	return v.evictPluginQuota(ctx, tx, false, keep...)
}

// Keep the old quota exemption for pre-namespace records with legacy aliases.
const vaultQuotaCTEs = `quota_entries AS (
	SELECT r.key,r.len AS bytes FROM vault_releases r
	WHERE r.dead=0 AND NOT (` + pluginNZBKeyPredicate + `)
	  AND NOT EXISTS (SELECT 1 FROM vault_aliases a WHERE a.key=r.key AND a.indexer_id='` + PluginNZBAliasIndexer + `')
)`

func (v *library) evictAtCap(ctx context.Context, tx *sql.Tx, limit int64, keep ...Key) error {
	if limit <= 0 {
		return nil
	}
	var total int64
	if err := tx.QueryRowContext(ctx, `WITH `+vaultQuotaCTEs+`
		SELECT COALESCE(sum(bytes),0) FROM quota_entries`).Scan(&total); err != nil {
		return err
	}
	if total <= limit {
		return nil
	}
	pinned, err := v.retainedIDs(ctx, tx, keep...)
	if err != nil {
		return err
	}
	return v.evictQuotaRecords(ctx, tx, vaultQuotaCTEs, "CASE WHEN r.uses<=1 THEN 0 ELSE 1 END,r.last_used,r.key", string(pinned), total-limit)
}

// pools defines quota_entries(key,bytes) for the pool being reclaimed.
func (v *library) evictQuotaRecords(ctx context.Context, tx *sql.Tx, pools, order, pinned string, excess int64) error {
	_, err := tx.ExecContext(ctx, `
		WITH `+pools+`,
		pin_ids(id) AS (`+v.retainedIDRows()+`),
		protected(key) AS (
			SELECT a.key FROM pin_ids p JOIN vault_aliases a ON a.release_id=p.id
		),
		candidates AS (
			SELECT r.key, sum(q.bytes) OVER (
				ORDER BY `+order+`
			) - q.bytes AS prior
			FROM quota_entries q JOIN vault_releases r ON r.key=q.key
			WHERE r.owner_match=0 AND r.source<>'import:arr'
			  AND NOT EXISTS (SELECT 1 FROM vault_aliases a WHERE a.key=r.key AND a.indexer_id='import:arr')
			  AND NOT EXISTS (SELECT 1 FROM protected p WHERE p.key=r.key)
			  AND NOT EXISTS (SELECT 1 FROM pin_ids p
			                  WHERE p.id IN (r.key,'vault-'||r.key,'vault-record:'||r.key,NULLIF(r.cache_id,'')))
		)
		UPDATE vault_releases SET dead=? WHERE key IN (SELECT key FROM candidates WHERE prior<?)`,
		pinned, quotaEvicted, excess)
	return err
}

// Retire expired retry payloads during scheduled vault compaction. Active
// validation, pins and other indexed identities can still need these records.
func (v *library) expireArrRetries(ctx context.Context, tx *sql.Tx) error {
	cutoff := v.Now().Add(-arrRetryLifetime).Unix()
	const candidates = `SELECT key FROM vault_releases
 WHERE source='import:arr-pending' AND dead=0 AND owner_match=0 AND last_used<=?
 `
	var expired bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (`+candidates+`)`, cutoff).Scan(&expired); err != nil || !expired {
		return err
	}
	ids, err := v.retainedIDs(ctx, tx)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
 WITH expired(key) AS (`+candidates+`), pin_ids(id) AS (`+v.retainedIDRows()+`)
 UPDATE vault_releases AS r SET dead=? WHERE r.key IN (SELECT key FROM expired)
 AND NOT EXISTS (SELECT 1 FROM pin_ids p
                 WHERE p.id IN (r.key,'vault-'||r.key,'vault-record:'||r.key,NULLIF(r.cache_id,'')))
 AND NOT EXISTS (SELECT 1 FROM vault_aliases a WHERE a.key=r.key
                 AND (a.indexer_id<>'import:arr-pending' OR a.release_id IN (SELECT id FROM pin_ids)))`,
		cutoff, string(ids), quotaEvicted)
	return err
}

func (v *library) retainedIDs(ctx context.Context, tx *sql.Tx, keep ...Key) ([]byte, error) {
	ids := []string{}
	for _, k := range keep {
		if k != "" {
			ids = append(ids, string(k))
		}
	}
	v.holdsMu.Lock()
	for id := range v.holds {
		ids = append(ids, id)
	}
	v.holdsMu.Unlock()
	if v.PinnedReleases != nil {
		pins, err := v.PinnedReleases(ctx, tx)
		if err != nil {
			return nil, err
		}
		for _, pin := range pins {
			ids = append(ids, releaseHoldIDs(pin)...)
		}
	}
	return json.Marshal(ids)
}

func (v *library) retainedIDRows() string {
	pinRows := `SELECT value FROM json_each(?)`
	if store.DialectOf(v.DB) == store.Postgres {
		pinRows = `SELECT jsonb_array_elements_text(CAST(? AS jsonb))`
	}
	// Some standalone vault users do not install the Keep schema.
	if v.keepTables {
		pinRows += ` UNION SELECT h.vault_key FROM keep_holds h JOIN keep_bindings b ON b.hold_id=h.id WHERE h.vault_key<>''`
	}
	return pinRows
}

func members(ctx context.Context, tx *sql.Tx, k Key, m []Member) error {
	if _, e := tx.ExecContext(ctx, "DELETE FROM vault_members WHERE key=?", k); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, "DELETE FROM vault_member_episodes WHERE key=?", k); e != nil {
		return e
	}
	for i, f := range m {
		primary := core.EpisodeNumber{Season: f.Season, Episode: f.Episode}
		info, episodes := releaseparse.ParseEpisodeMember(f.Name)
		if len(info.Seasons) == 0 {
			for j := range episodes {
				episodes[j].Season = f.Season
			}
		}
		if primary.Episode == 0 && len(episodes) > 0 {
			primary = episodes[0]
		}
		_, e := tx.ExecContext(ctx, "INSERT INTO vault_members(key,member,season,episode,size) VALUES(?,?,?,?,?)", k, i, primary.Season, primary.Episode, f.Size)
		if e != nil {
			return e
		}
		// Explicit coordinates may use a different numbering scheme. Only
		// add filename coordinates when they agree with the primary episode.
		if len(episodes) < 2 || !slices.Contains(episodes, primary) {
			continue
		}
		for _, episode := range episodes {
			if episode == primary {
				continue
			}
			_, e := tx.ExecContext(ctx, `INSERT INTO vault_member_episodes(key,member,season,episode) VALUES(?,?,?,?)
				ON CONFLICT(key,season,episode,member) DO NOTHING`, k, i, episode.Season, episode.Episode)
			if e != nil {
				return e
			}
		}
	}
	return nil
}

func (v *library) SetLayout(ctx context.Context, k Key, l Layout) error {
	first := map[int][]byte{}
	remaining := 2 << 20
	var ids []int
	for i := range l.FirstArticles {
		ids = append(ids, i)
	}
	slices.Sort(ids)
	for _, i := range ids {
		b := l.FirstArticles[i]
		if len(b) <= remaining {
			first[i] = b
			remaining -= len(b)
		}
	}
	l.FirstArticles = first
	err := v.write(ctx, func(tx *sql.Tx) error {
		loc, e := v.loc(ctx, tx, k)
		if e != nil {
			return e
		}
		b, e := v.read(loc)
		if e != nil {
			return e
		}
		r, e := Decode(b[12:])
		if e != nil {
			return e
		}
		r.Layout = &l
		b, e = Encode(r)
		if e != nil {
			return e
		}
		loc, e = v.appendFrame(frame(b))
		if e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, "UPDATE vault_releases SET pack=?,off=?,len=?,crc=?,holders=? WHERE key=?", loc.pack, loc.off, loc.length, loc.crc, v.node(), k)
		if e != nil {
			return e
		}
		if e = members(ctx, tx, k, l.Members); e != nil {
			return e
		}
		if err := publishVaultParts(ctx, tx, k, v.partsCatalogue); err != nil {
			return err
		}

		return v.evict(ctx, tx, k)
	})
	if err == nil {
		v.invalidateSearchProbeCache()
	}
	return err
}

var passwordFields = []string{"password", "pass", "pwd"}

// mergePasswords returns the stored record (payload) with the sealed
// password fields of incoming that it lacks, or false when nothing is
// missing. Both sides are sealed with the same labels.
func (v *library) mergePasswords(payload []byte, incoming map[string][]string) (*Record, bool) {
	var add map[string][]string
	for _, f := range passwordFields {
		if len(incoming[f]) > 0 && incoming[f][0] != "" {
			if add == nil {
				add = map[string][]string{}
			}
			add[f] = incoming[f]
		}
	}
	if add == nil {
		return nil, false
	}
	old, e := Decode(payload)
	if e != nil || old.NZB == nil {
		return nil, false
	}
	for _, f := range passwordFields {
		for _, sealed := range old.NZB.Meta[f] {
			if sealed == "" {
				continue
			}
			plain, err := v.Sealer.Unseal("vault/"+string(old.Key)+"/"+f, sealed)
			if err != nil || strings.TrimSpace(string(plain)) != "" {
				return nil, false // preserve existing passwords, even if unreadable
			}
		}
	}
	if old.NZB.Meta == nil {
		old.NZB.Meta = map[string][]string{}
	}
	for _, f := range passwordFields {
		delete(old.NZB.Meta, f)
	}
	for f, values := range add {
		old.NZB.Meta[f] = values
	}
	return old, true
}
