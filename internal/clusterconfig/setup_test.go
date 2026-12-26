package clusterconfig

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestSetupValidationAndSecretSafeErrors(t *testing.T) {
	for _, req := range []SetupRequest{{}, {Mode: "create", DatabaseURL: "sqlite://file"}, {Mode: "join", Token: "wrong"}} {
		if err := req.Validate(); err == nil {
			t.Fatalf("accepted invalid request: mode %q", req.Mode)
		}
	}
	tok := JoinToken{DatabaseURL: "postgres://owner:secret@db/ether", ID: "id", Secret: "private", Key: make([]byte, 32)}
	req := SetupRequest{Mode: "join", Token: tok.String()}
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	if req.URL() != tok.DatabaseURL {
		t.Fatal("did not use token database")
	}
	req.DatabaseURL = "postgres://other/db"
	if req.URL() != req.DatabaseURL {
		t.Fatal("override ignored")
	}
	for _, err := range []error{errors.New("password=private postgres://owner:secret@db/ether"), ErrTokenExpired, ErrTokenUsed} {
		msg := SetupError(err)
		if msg == "" || strings.Contains(msg, "private") || strings.Contains(msg, "secret@") {
			t.Fatal("unsafe setup error")
		}
	}
}

func TestJoinPreflightDoesNotConsumeToken(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	cfg, _ := node(t, "")
	if err := Attach(ctx, cfg, db, config.SharedOptions{PollInterval: -1}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tok, _, err := CreateJoinToken(ctx, db, "postgres://db/ether", cfg.CredentialKey(), time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := checkJoin(ctx, db, tok, now); err != nil {
			t.Fatal(err)
		}
	}
	bad := tok
	bad.Secret = "different"
	if !errors.Is(checkJoin(ctx, db, bad, now), ErrTokenInvalid) {
		t.Fatal("accepted wrong secret")
	}
	if !errors.Is(checkJoin(ctx, db, tok, now.Add(2*time.Hour)), ErrTokenExpired) {
		t.Fatal("accepted expired token")
	}
	if err := ConsumeJoinToken(ctx, db, tok, "node", now); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(checkJoin(ctx, db, tok, now), ErrTokenUsed) {
		t.Fatal("accepted used token")
	}
}

func TestSetupErrorNamesTheValueACopyCouldNotStore(t *testing.T) {
	cause := &store.CopyValueError{Table: "problem_playback_attempts", Column: "id", Row: `id="a1"`,
		Err: &pgconn.PgError{Code: "22021", Message: "invalid byte sequence"}}
	err, ok := copyValueError(fmt.Errorf("restore problem_playback_attempts: %w", cause))
	if !ok {
		t.Fatal("a rejected value was not reported as one")
	}
	if msg := SetupError(err); msg != setupValueMessage || strings.Contains(msg, "logs") {
		t.Fatalf("message = %q", msg)
	}
	if params := SetupErrorParams(err); params["table"] != "problem_playback_attempts" || params["column"] != "id" || params["row"] != `id="a1"` {
		t.Fatalf("params = %v", params)
	}
	cause.Column = ""
	if err, _ := copyValueError(cause); SetupError(err) != setupValueRowMessage {
		t.Fatalf("message without a column = %q", SetupError(err))
	}
	// A value the move would have to change is named the same way.
	if err, ok := copyValueError(&store.CopyValueError{Table: "local_files", Column: "season", Row: "id=4", Err: errors.New("3000000000 does not fit a 32-bit whole-number column")}); !ok || SetupErrorParams(err)["column"] != "season" {
		t.Fatalf("lossy value: %v", err)
	}
	// A lock timeout is not the value's fault.
	cause.Err = &pgconn.PgError{Code: "55P03"}
	if _, ok := copyValueError(cause); ok {
		t.Fatal("lock timeout reported as a rejected value")
	}
}

func TestTransferConflictNoticeUsesOnlyTheOffendingName(t *testing.T) {
	const message = "Another program uses or is linked to {name} in this database. Remove that link or choose a separate database."
	for _, name := range []string{`"target"."schema_migrations"`, `"other"."linked_table"`, "catalog_titles"} {
		err := errors.Join(&store.PostgresTransferConflict{Name: name},
			&pgconn.PgError{Message: "raw test message", Detail: "raw test detail"})
		for _, path := range []struct {
			message func(error) string
			params  func(error) map[string]string
		}{
			{MoveError, MoveErrorParams},
			{SetupError, SetupErrorParams},
		} {
			if got := path.message(err); got != message {
				t.Fatalf("message = %q", got)
			}
			if params := path.params(err); len(params) != 1 || params["name"] != name {
				t.Fatalf("params = %v, want only name %q", params, name)
			}
		}
	}
}

func TestMoveErrorExplainsPausedStagingAndLostCapture(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{store.ErrMoveTierStaged, "An earlier database change is still paused. Let it finish first, then start the move."},
		{store.ErrMoveCaptureLost, "Ether stopped recording changes during the move, so it stopped the copy. Your server still runs on SQLite. Start the move again."},
		{store.ErrMoveUpgradePending, errMoveUpgrade.Error()},
		{store.ErrMoveSchemaChanged, errMoveUpdated.Error()},
		{store.ErrRestoreSchemaChanged, errMoveUpdated.Error()},
	} {
		err := fmt.Errorf("private database diagnostic: %w", tc.cause)
		if got := MoveError(err); got != tc.want {
			t.Errorf("MoveError(%v) = %q, want %q", tc.cause, got, tc.want)
		}
		if params := MoveErrorParams(err); params != nil {
			t.Errorf("MoveErrorParams(%v) = %v, want nil", tc.cause, params)
		}
	}
}
