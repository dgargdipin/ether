package auth

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

func TestAccountLanguageInheritance(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	// Recreate the schema boundary immediately before auth/14.
	for _, statement := range []string{
		`DROP VIEW auth_language_defaults`,
		`DROP TABLE auth_language_fallback`,
		`ALTER TABLE auth_users DROP COLUMN inherits_languages`,
		`DELETE FROM schema_migrations WHERE component='auth' AND version=14`,
		`INSERT INTO auth_users(id, username, origin, created_at, updated_at, audio_languages) VALUES
			(101, 'inherits', 'local', 1, 1, '[]'),
			(102, 'saved-empty', 'local', 1, 1, '[]'),
			(103, 'legacy-list', 'local', 1, 1, '["it"]')`,
		`INSERT INTO trackprefs_rules(user_id,rules) VALUES
			(0,'{"audioLanguages":["ja","en"],"subtitleLanguages":[]}'),
			(102,'{"audioLanguages":[],"subtitleLanguages":[]}')`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Migrate(WithAccountLanguage(ctx, "fr-CA"), db); err != nil {
		t.Fatal(err)
	}
	users, err := New(ctx, db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(users.Close)
	preferences := trackprefs.New(db, trackprefs.Options{
		SyncLanguages: func(ctx context.Context, user int64, _, _ []string) error {
			return users.SyncTrackLanguages(ctx, user)
		},
		SharedRulesCommitted: users.TrackLanguagesCommitted,
	})

	assertLists := func(user int64, audio, subtitles []string) {
		t.Helper()
		u, err := users.ActiveUser(ctx, user)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(u.AudioLanguages, audio) || !slices.Equal(u.SubtitleLanguages, subtitles) {
			t.Fatalf("viewer %d has audio %v and subtitles %v, want %v and %v",
				user, u.AudioLanguages, u.SubtitleLanguages, audio, subtitles)
		}
	}
	assertStoredLists := func(user int64, wantAudio, wantSubtitles string) {
		t.Helper()
		var audio, subtitles string
		if err := db.QueryRowContext(ctx, `SELECT audio_languages, subtitle_languages FROM auth_users WHERE id=?`, user).Scan(&audio, &subtitles); err != nil {
			t.Fatal(err)
		}
		if audio != wantAudio || subtitles != wantSubtitles {
			t.Fatalf("viewer %d stores audio %s and subtitles %s, want %s and %s",
				user, audio, subtitles, wantAudio, wantSubtitles)
		}
	}
	assertStoredLists(101, "[]", "[]")
	assertStoredLists(102, "[]", "[]")
	assertStoredLists(103, `["it"]`, "[]")
	assertLists(101, []string{"ja", "en"}, []string{"fr"})
	assertLists(102, nil, nil)
	assertLists(103, []string{"it"}, nil)

	if err := users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "server-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertStoredLists(owner.ID, "[]", "[]")
	assertLists(owner.ID, []string{"ja", "en"}, []string{"fr"})

	personal := trackprefs.Default()
	personal.AudioLanguages = []string{"de"}
	if err := preferences.PutRules(ctx, owner.ID, personal); err != nil {
		t.Fatal(err)
	}
	shared := trackprefs.Default()
	shared.AudioLanguages = []string{"es"}
	shared.SubtitleLanguages = []string{"pt"}
	if err := preferences.PutRules(ctx, 0, shared); err != nil {
		t.Fatal(err)
	}
	assertStoredLists(101, "[]", "[]")
	assertLists(101, []string{"es"}, []string{"pt"})
	assertLists(102, nil, nil)
	assertLists(103, []string{"it"}, nil)
	assertLists(owner.ID, []string{"de"}, nil)

	if err := preferences.DeleteRules(ctx, owner.ID); err != nil {
		t.Fatal(err)
	}
	assertStoredLists(owner.ID, "[]", "[]")
	assertLists(owner.ID, []string{"es"}, []string{"pt"})

	if err := preferences.DeleteRules(ctx, 102); err != nil {
		t.Fatal(err)
	}
	assertStoredLists(102, "[]", "[]")
	assertLists(102, []string{"es"}, []string{"pt"})
}
