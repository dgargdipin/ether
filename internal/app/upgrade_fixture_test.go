//go:build upgradebench

package app

import (
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestUpgradeFixtureManual(t *testing.T) {
	dir := os.Getenv("ETHER_UPGRADE_FIXTURE")
	if dir == "" {
		t.Skip("manual")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, e := config.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	ctx := t.Context()
	db, e := store.Open(ctx, dir)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	const batchSize, titles = 10_000, 600_000
	const sequence = `WITH RECURSIVE n(i) AS (SELECT ? UNION ALL SELECT i+1 FROM n WHERE i<?) `
	queries := []struct {
		rows int
		sql  string
	}{
		{titles, `INSERT INTO catalog_titles(key,type,tmdb_id,title,original_title,summary) SELECT i,'movie',i,'Film '||i,'Original '||i,printf('%01000d',i) FROM n`},
		{1_000_000, `INSERT INTO state_watch(user_id,rating_key,updated_at,last_viewed_at) SELECT 1+i/600000,1+i%600000,100,90 FROM n`},
		{1_000_000, `INSERT INTO state_history(user_id,rating_key,viewed_at) SELECT 1+i/600000,1+i%600000,i FROM n`},
		{1_000_000, `INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended) SELECT 'play'||i,1,1+i%600000,'viewer','Film '||i,'Windows','PC','directplay',i,i,i FROM n`},
		{42_000, `INSERT INTO livetv_sources(id,data) SELECT 'source'||i,json_object('id','source'||i,'playlistUrl','https://iptv.example/list?token=fake-'||i,'guideUrl','https://iptv.example/guide?token=fake-'||i) FROM n`},
		{42_000, `INSERT INTO livetv_channels(id,data) SELECT 'channel'||i,json_object('id','channel'||i,'name','Channel '||i,'streamUrl','https://iptv.example/stream?token=fake-'||i) FROM n`},
		{42_000, `INSERT INTO trakt_tokens(user_id,access_token,refresh_token,expires_at,username,updated_at) SELECT i,'fake-access-'||i,'fake-refresh-'||i,0,'viewer',0 FROM n`},
		{42_000, `INSERT INTO availability_feed_items(id,source_id,generation,match_title,payload,seen_at) SELECT 'release'||i,'fake','1','film',json_object('title','Film '||i,'url','https://indexer.example/'||i),0 FROM n`},
	}
	for i, q := range queries {
		started := time.Now()
		for start := 1; start <= q.rows; start += batchSize {
			if _, err := db.ExecContext(ctx, sequence+q.sql, start, min(start+batchSize-1, q.rows)); err != nil {
				t.Fatal(err, q.sql)
			}
			if _, err := store.TruncateWAL(ctx, db, time.Second); err != nil {
				t.Fatal(err)
			}
		}
		t.Log(i, time.Since(started))
	}
	if _, err := db.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("ETHER_UPGRADE_MIXED") != "" {
		for start := 1; start <= titles; start += batchSize {
			if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET type=CASE WHEN key<=42000 THEN 'show' WHEN key<=142000 THEN 'movie' ELSE 'episode' END,show_key=CASE WHEN key>142000 THEN 1+key%42000 ELSE 0 END,released_ts=1600000000 WHERE key BETWEEN ? AND ?`, start, min(start+batchSize-1, titles)); err != nil {
				t.Fatal(err)
			}
			if _, err := store.TruncateWAL(ctx, db, time.Second); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.ExecContext(ctx, `ANALYZE`); err != nil {
			t.Fatal(err)
		}
	}
	if _, e = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); e != nil {
		t.Fatal(e)
	}
}
