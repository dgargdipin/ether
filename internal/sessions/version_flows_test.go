package sessions

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVersionFlowReadsSafeLabelFromLegacyMediaFacts(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Now()
	key := VersionFlowKey{UserID: 1, ClientID: "client", Key: core.MovieKey(42)}
	const legacy = `[{"i":"release-1","l":"Auto · 1080p WEB-DL · GroupName","a":true,"m":{"streams":[{"type":"video","width":1920,"height":1080}]}}]`
	_, err := db.ExecContext(t.Context(), "INSERT INTO plex_version_flows (user_id, client_id, title_key, data, frozen, expires) VALUES (?, ?, ?, ?, ?, ?)", key.UserID, key.ClientID, int64(key.Key), legacy, 1, now.Add(time.Minute).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	snapshot, err := versionFlowSQL(t.Context(), tx, versionFlowCommand{key: key, mode: VersionRead, now: now})
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Variants) != 1 || !snapshot.Frozen {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if v := snapshot.Variants[0]; v.Release.ID != "release-1" || !v.Auto || v.Label != "Auto · 1080p" {
		t.Fatalf("restored version = %+v", v)
	}
}
