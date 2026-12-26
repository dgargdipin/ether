package auth

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestViewerTimestampsReflectStoredValues(t *testing.T) {
	db := store.OpenTest(t)
	if _, err := db.Exec(`INSERT INTO auth_users(id,plex_id,created_at,updated_at) VALUES(9,9,10000,11000)`); err != nil {
		t.Fatal(err)
	}
	s, err := New(context.Background(), db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	v, err := s.ActiveUser(context.Background(), 9)
	if err != nil || v.CreatedAt.Unix() != 10000 || v.UpdatedAt.Unix() != 11000 {
		t.Fatalf("viewer %+v %v", v, err)
	}
	b, err := json.Marshal(v)
	if err != nil || strings.Contains(string(b), "CreatedAt") || strings.Contains(string(b), "createdAt") {
		t.Fatal("timestamp changed existing JSON", string(b), err)
	}
}

// Until auth_legacy_created/1 has filled an old account's creation time, reads
// derive it, and a visit stores the earliest earlier event, not its own time.
func TestLegacyCreatedAtBeforeTheFillFinishes(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	for _, q := range []string{
		`DELETE FROM schema_migrations WHERE component='auth_legacy_created' AND version=1`,
		`INSERT INTO auth_users(id,plex_id,created_at,updated_at,last_seen_at) VALUES(9,9,0,0,8000)`,
		`INSERT INTO auth_tokens(token_hash,user_id,source,created_at) VALUES('legacy',9,'plex',5000)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New(ctx, db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v, err := s.PolicyUser(ctx, 9); err != nil || v.CreatedAt.Unix() != 5000 {
		t.Fatalf("derived before the fill: %+v %v", v, err)
	}
	s.touch(9, time.Unix(9000, 0))
	if err := s.FlushSeen(ctx); err != nil {
		t.Fatal(err)
	}
	var stored int64
	if err := db.QueryRowContext(ctx, `SELECT created_at FROM auth_users WHERE id=9`).Scan(&stored); err != nil || stored != 5000 {
		t.Fatalf("a visit stored created_at %d, %v; want the token's 5000", stored, err)
	}
}
