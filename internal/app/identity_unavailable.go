package app

import (
	"database/sql"
	"errors"
	"fmt"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// identityLookupErr marks a credential lookup that failed because the
// identity store was unreachable, busy or closed. Frontends answer that with
// a retry instead of a sign-out: the saved login was never judged. The
// original error stays in the chain for logs.
func identityLookupErr(err error) error {
	if err == nil || errors.Is(err, frontend.ErrIdentityUnavailable) || !temporaryIdentityStoreFailure(err) {
		return err
	}
	return fmt.Errorf("%w: %w", frontend.ErrIdentityUnavailable, err)
}

func temporaryIdentityStoreFailure(err error) bool {
	if errors.Is(err, core.ErrUnauthorized) || errors.Is(err, core.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if errors.Is(err, sql.ErrConnDone) || store.IsUnavailable(err) {
		return true
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		code := sqliteErr.Code() & 0xff
		return code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED
	}
	// database/sql does not export its closed-DB error.
	for current := err; current != nil; current = errors.Unwrap(current) {
		if current.Error() == "sql: database is closed" {
			return true
		}
	}
	return false
}
