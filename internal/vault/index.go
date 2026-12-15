package vault

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("vault", 1, `
CREATE TABLE vault_releases(key TEXT PRIMARY KEY,kind TEXT NOT NULL,name TEXT NOT NULL,title_key TEXT NOT NULL,tmdb BIGINT NOT NULL,year INTEGER NOT NULL,season INTEGER NOT NULL,episode INTEGER NOT NULL,size BIGINT NOT NULL,segments INTEGER NOT NULL,pack TEXT NOT NULL,off BIGINT NOT NULL,len INTEGER NOT NULL,crc BIGINT NOT NULL,holders TEXT NOT NULL,source TEXT NOT NULL,added BIGINT NOT NULL,last_used BIGINT NOT NULL,uses INTEGER NOT NULL DEFAULT 1,health INTEGER NOT NULL DEFAULT 0,health_at BIGINT NOT NULL DEFAULT 0,dead INTEGER NOT NULL DEFAULT 0,private INTEGER NOT NULL,profile_fp TEXT NOT NULL,avoided BIGINT NOT NULL DEFAULT 0,searches_avoided BIGINT NOT NULL DEFAULT 0,info TEXT NOT NULL);
CREATE TABLE vault_aliases(indexer_id TEXT NOT NULL,release_id TEXT NOT NULL,key TEXT NOT NULL,PRIMARY KEY(indexer_id,release_id));
CREATE TABLE vault_members(key TEXT NOT NULL,member INTEGER NOT NULL,season INTEGER NOT NULL,episode INTEGER NOT NULL,size BIGINT NOT NULL,PRIMARY KEY(key,member));
CREATE TABLE vault_copies(key TEXT NOT NULL,node TEXT NOT NULL,pack TEXT NOT NULL,off BIGINT NOT NULL,len INTEGER NOT NULL,crc BIGINT NOT NULL,PRIMARY KEY(key,node));
CREATE INDEX vault_title ON vault_releases(title_key,season,episode);
CREATE INDEX vault_tmdb ON vault_releases(tmdb);
CREATE INDEX vault_members_ep ON vault_members(season,episode);
`)
	store.Register("vault", 2, `
ALTER TABLE vault_releases ADD COLUMN cache_id TEXT NOT NULL DEFAULT '';
CREATE INDEX vault_cache_id ON vault_releases(cache_id);
CREATE INDEX vault_alias_key ON vault_aliases(key,indexer_id,release_id);
UPDATE vault_releases SET cache_id=COALESCE((SELECT MIN(a.release_id) FROM vault_aliases a WHERE a.key=vault_releases.key AND a.indexer_id=vault_releases.source AND a.indexer_id<>'legacy:nzb'),'') WHERE kind='usenet' AND info NOT LIKE '%"fullSeason":true%';
`)
	store.Register("vault", 3, `
CREATE TABLE vault_tracks(
	key TEXT NOT NULL,
	season INTEGER NOT NULL DEFAULT 0,
	episode INTEGER NOT NULL DEFAULT 0,
	info_json TEXT NOT NULL,
	updated_at BIGINT NOT NULL,
	PRIMARY KEY(key,season,episode)
);
CREATE INDEX vault_tracks_updated ON vault_tracks(updated_at);
`)
	store.Register("vault", 4, `
CREATE INDEX vault_nzb_name_size ON vault_releases(name,size) WHERE kind='usenet';
`)
	store.Register("vault", 5, `
CREATE INDEX vault_speed_sample ON vault_releases(added DESC, key) WHERE kind='usenet' AND dead=0 AND segments>0;
`)
	store.Register("vault", 6, `ALTER TABLE vault_releases ADD COLUMN owner_match INTEGER NOT NULL DEFAULT 0;`)
	store.Register("vault", 7, `
CREATE TABLE vault_member_episodes(key TEXT NOT NULL, member INTEGER NOT NULL, season INTEGER NOT NULL, episode INTEGER NOT NULL, PRIMARY KEY(key,season,episode,member));
`)
	store.Register("vault", 8, `
ALTER TABLE vault_releases ADD COLUMN catalog_key BIGINT NOT NULL DEFAULT 0;
ALTER TABLE vault_releases ADD COLUMN title_type TEXT NOT NULL DEFAULT '';
ALTER TABLE vault_releases ADD COLUMN tvdb BIGINT NOT NULL DEFAULT 0;
ALTER TABLE vault_releases ADD COLUMN imdb TEXT NOT NULL DEFAULT '';
CREATE INDEX vault_catalog_key ON vault_releases(catalog_key);
CREATE INDEX vault_tvdb ON vault_releases(tvdb);
CREATE INDEX vault_imdb ON vault_releases(imdb);
`)
}

const columns = "key,kind,name,title_key,tmdb,year,season,episode,size,segments,source,added,last_used,uses,health,health_at,private,profile_fp,info,cache_id,owner_match,catalog_key,title_type,tvdb,imdb"

func scan(row interface{ Scan(...any) error }) (Entry, error) {
	var x Entry
	var added, used, health int64
	var raw string
	var private, ownerMatch int
	e := row.Scan(&x.Key, &x.Kind, &x.Name, &x.TitleKey, &x.Binding.IDs.TMDB, &x.Year, &x.Season, &x.Episode, &x.Size, &x.Segments, &x.Source, &added, &used, &x.Uses, &x.Health, &health, &private, &x.ProfileFP, &raw, &x.CacheID, &ownerMatch, &x.Binding.Key, &x.Binding.Type, &x.Binding.IDs.TVDB, &x.Binding.IDs.IMDB)
	x.OwnerMatch = ownerMatch != 0
	if errors.Is(e, sql.ErrNoRows) {
		return x, ErrNotFound
	}
	if e != nil {
		return x, e
	}
	x.Private = private != 0
	x.Added = time.Unix(added, 0)
	x.LastUsed = time.Unix(used, 0)
	if health != 0 {
		x.HealthAt = time.Unix(health, 0)
	}
	e = json.Unmarshal([]byte(raw), &x.Info)
	return x, e
}

// SpeedSampleKeys returns a bounded window of recent NZBs, largest first.
func (v *library) SpeedSampleKeys(ctx context.Context) ([]Key, error) {
	rows, err := v.DB.QueryContext(ctx, `SELECT key FROM (
        SELECT key,size,added FROM vault_releases
        WHERE kind='usenet' AND dead=0 AND segments>0
        ORDER BY added DESC,key LIMIT 32
    ) recent ORDER BY size DESC,added DESC,key LIMIT 4`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []Key
	for rows.Next() {
		var k Key
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

func (v *library) Entry(ctx context.Context, k Key) (Entry, error) {
	return scan(v.DB.QueryRowContext(ctx, "SELECT "+columns+" FROM vault_releases WHERE key=? AND dead=0", k))
}
func (v *library) entries(ctx context.Context, where string, args ...any) ([]Entry, error) {
	rows, e := v.DB.QueryContext(ctx, "SELECT "+columns+" FROM vault_releases WHERE dead=0 AND "+where, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		x, e := scan(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
func (v *library) Search(ctx context.Context, r core.SearchRequest) ([]Entry, error) {
	q, a := matchBinding(BindingForSearch(r), releaseparse.NormalizeTitle(r.Title), r.Year, false)
	if r.Episode > 0 {
		q += ` AND (
			(season=? AND episode=?)
			OR EXISTS(SELECT 1 FROM vault_members m WHERE m.key=vault_releases.key AND m.season=? AND m.episode=?)
			OR EXISTS(SELECT 1 FROM vault_member_episodes m WHERE m.key=vault_releases.key AND m.season=? AND m.episode=?)
		)`
		a = append(a, r.Season, r.Episode, r.Season, r.Episode, r.Season, r.Episode)
	}
	return v.entries(ctx, q+" ORDER BY last_used DESC,key", a...)
}
func (v *library) List(ctx context.Context, q string, k Kind, h *Health, limit int, cursor string) ([]Entry, error) {
	where := "key>?"
	a := []any{cursor}
	if q != "" {
		where += " AND lower(name) LIKE ?"
		a = append(a, "%"+strings.ToLower(q)+"%")
	}
	if k != "" {
		where += " AND kind=?"
		a = append(a, k)
	}
	if h != nil {
		where += " AND health=?"
		a = append(a, *h)
	}
	if limit <= 0 {
		limit = 100
	}
	return v.entries(ctx, where+" ORDER BY key LIMIT ?", append(a, limit)...)
}
func (v *library) ByAlias(ctx context.Context, i, id string) (Key, bool, error) {
	var k Key
	e := v.DB.QueryRowContext(ctx, `SELECT a.key FROM vault_aliases a JOIN vault_releases r ON a.key=r.key WHERE a.indexer_id=? AND a.release_id=? AND (r.dead=0 OR (r.kind='usenet' AND r.dead<>?))`, i, id, quotaEvicted).Scan(&k)
	if errors.Is(e, sql.ErrNoRows) {
		return "", false, nil
	}
	return k, e == nil, e
}

// Include historical tombstones so a missing pack cannot trigger another grab.
func (v *library) ByNZBName(ctx context.Context, name string, size int64) (Key, bool, error) {
	var key Key
	var matches int
	err := v.DB.QueryRowContext(ctx, `SELECT COALESCE(min(key),''),count(*) FROM
		(SELECT key FROM vault_releases WHERE kind='usenet' AND dead<>? AND name=? AND size=? LIMIT 2) matches`, quotaEvicted, name, size).Scan(&key, &matches)
	return key, err == nil && matches == 1, err
}

func (v *library) Kept(ctx context.Context, rels []core.Release) ([]bool, error) {
	keys, err := v.keysByPosition(ctx, rels)
	if err != nil {
		return nil, err
	}
	out := make([]bool, len(keys))
	for i, key := range keys {
		out[i] = key != ""
	}
	return out, nil
}

func (v *library) KeysFor(ctx context.Context, rels []core.Release) (map[string]Key, error) {
	keys, err := v.keysByPosition(ctx, rels)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Key)
	for i, key := range keys {
		if key != "" {
			out[rels[i].ID] = key
		}
	}
	return out, nil
}

func (v *library) keysByPosition(ctx context.Context, rels []core.Release) ([]Key, error) {
	out := make([]Key, len(rels))
	if len(rels) == 0 {
		return out, nil
	}
	var vals []string
	var a []any
	for pos, r := range rels {
		i := r.IndexerID
		if i == "" {
			i = LegacyAliasIndexer
		}
		base := r.ID
		if r.Target != nil && r.Target.PackID != "" {
			base = r.Target.PackID
		}
		k := KeyOf(r)
		if k == "" && strings.HasPrefix(r.ContentID, "nzb:") {
			k = Key(r.ContentID)
		}
		if k == "" && r.Protocol == core.ProtocolTorrent && strings.TrimSpace(r.InfoHash) != "" {
			k = TorrentKey(r.InfoHash)
		}
		vals = append(vals, "(CAST(? AS INTEGER),CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS TEXT))")
		a = append(a, pos, r.ID, i, k, base)
	}
	rows, e := v.DB.QueryContext(ctx, "WITH candidates(pos,id,idx,k,base) AS (VALUES "+strings.Join(vals, ",")+`) SELECT c.pos, r.key FROM candidates c LEFT JOIN vault_aliases a ON a.indexer_id=c.idx AND (a.release_id=c.id OR (c.base<>'' AND a.release_id=c.base)) JOIN vault_releases r ON r.key=CASE WHEN c.k<>'' THEN c.k ELSE a.key END OR (c.idx='vault' AND c.k='' AND c.base<>'' AND r.cache_id=c.base) WHERE r.dead=0`, a...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var pos int
		var k Key
		if e = rows.Scan(&pos, &k); e != nil {
			return nil, e
		}
		if k != "" {
			out[pos] = k
		}
	}
	return out, rows.Err()
}

type vaultTracksRecord struct {
	FactsVersion int            `json:"factsVersion"`
	Info         core.MediaInfo `json:"info"`
}

func sanitizeVaultMedia(info core.MediaInfo) core.MediaInfo {
	c := core.CloneMediaInfo(info)
	c.Estimated = false
	c.Keyframes, c.KeyframesSource = nil, ""
	if len(c.Streams) > 0 {
		embedded := make([]core.StreamInfo, 0, len(c.Streams))
		for _, st := range c.Streams {
			if st.External {
				continue
			}
			embedded = append(embedded, st)
		}
		c.Streams = embedded
	}
	return c
}

func decodeVaultMedia(raw string) (core.MediaInfo, bool) {
	if raw == "" {
		return core.MediaInfo{}, false
	}
	var rec vaultTracksRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return core.MediaInfo{}, false
	}
	if rec.FactsVersion != core.ProbeFactsVersion || rec.Info.Estimated || rec.Info.Video() == nil {
		return core.MediaInfo{}, false
	}
	return rec.Info, true
}

func (v *library) Tracks(ctx context.Context, key Key, season, episode int) (core.MediaInfo, bool, error) {
	if key == "" {
		return core.MediaInfo{}, false, nil
	}
	// The database is shared by vault instances. Read the indexed row so
	// another instance's inserts, updates and deletes are visible here.
	var raw string
	err := v.DB.QueryRowContext(ctx, `SELECT info_json FROM vault_tracks WHERE key=? AND season=? AND episode=?`, key, season, episode).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return core.MediaInfo{}, false, nil
	}
	if err != nil {
		return core.MediaInfo{}, false, err
	}
	info, ok := decodeVaultMedia(raw)
	return info, ok, nil
}

func (v *library) SetTracks(ctx context.Context, key Key, season, episode int, info core.MediaInfo) error {
	if key == "" || info.Estimated || info.Video() == nil {
		return nil
	}
	clean := sanitizeVaultMedia(info)
	raw, err := json.Marshal(vaultTracksRecord{FactsVersion: core.ProbeFactsVersion, Info: clean})
	if err != nil {
		return err
	}
	_, err = v.DB.ExecContext(ctx, `INSERT INTO vault_tracks(key,season,episode,info_json,updated_at) VALUES(?,?,?,?,?)
		ON CONFLICT(key,season,episode) DO UPDATE SET info_json=excluded.info_json,updated_at=excluded.updated_at`,
		key, season, episode, string(raw), v.Now().Unix())
	return err
}

func (v *library) update(ctx context.Context, k Key, set string, a ...any) error {
	r, e := v.DB.ExecContext(ctx, "UPDATE vault_releases SET "+set+" WHERE key=? AND dead=0", append(a, k)...)
	if e != nil {
		return e
	}
	n, e := r.RowsAffected()
	if n == 0 && e == nil {
		return ErrNotFound
	}
	return e
}
func (v *library) MarkHealth(ctx context.Context, k Key, h Health) error {
	if err := v.update(ctx, k, "health=?,health_at=?", h, v.Now().Unix()); err != nil {
		return err
	}
	if h == HealthDead && v.Events != nil {
		var kind, titleKey, releaseName string
		if v.DB != nil {
			_ = v.DB.QueryRowContext(ctx, `SELECT kind, title_key, name FROM vault_releases WHERE key=?`, k).Scan(&kind, &titleKey, &releaseName)
		}
		v.publishEvent(events.EventVaultRecordDead, events.VaultRecordDeadPayload{
			VaultKey:    string(k),
			Kind:        kind,
			TitleKey:    titleKey,
			ReleaseName: releaseName,
			Reason:      "health_check_failed",
		}, events.WithCorrelation(events.Correlation{TitleID: titleKey}))
	}
	return nil
}
func (v *library) MarkChosen(ctx context.Context, k Key, fp string) error {
	return v.update(ctx, k, "profile_fp=?", fp)
}
func flag(b bool) int {
	if b {
		return 1
	}
	return 0
}
func (v *library) Touch(ctx context.Context, k Key, avoided bool) error {
	return v.update(ctx, k, "uses=uses+1,last_used=?,avoided=avoided+?", v.Now().Unix(), flag(avoided))
}
func (v *library) Purge(ctx context.Context, k Key) error {
	entry, err := v.Entry(ctx, k)
	if err != nil {
		return err
	}
	if entry.Kind == KindUsenet {
		return ErrNZBRetained
	}
	if err := v.update(ctx, k, "dead=1"); err != nil {
		return err
	}
	_, _ = v.DB.ExecContext(ctx, `DELETE FROM vault_tracks WHERE key=?`, k)
	return nil
}
func (v *library) Stats(ctx context.Context) (Stats, error) {
	s := Stats{CapBytes: v.capBytes()}
	e := v.DB.QueryRowContext(ctx, `SELECT count(CASE WHEN dead=0 THEN 1 END),COALESCE(sum(CASE WHEN dead=0 THEN len ELSE 0 END),0),COALESCE(sum(avoided),0),COALESCE(sum(searches_avoided),0) FROM vault_releases`).Scan(&s.Releases, &s.Bytes, &s.GrabsAvoided, &s.SearchesAvoided)
	return s, e
}

func (v *library) SearchAvoided(ctx context.Context, k Key) error {
	return v.update(ctx, k, "searches_avoided=searches_avoided+1")
}
