package vault

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// PlaybackScopePrefix marks a Dead health seen mid-play (a missing article)
// rather than by a definitive check.
const PlaybackScopePrefix = "p:"

// HealthScope ties a Dead health to the Usenet provider set it was seen on:
// outcome_scope holds that set's scope (ProviderScope). A Dead seen on the
// current set stays Dead when the same content is stored again; one seen on
// another set, or with no scope, is cleared by the next store as before.
type HealthScope interface {
	SetProviderScope(scope string)
	// MarkCheckedHealth stores a definitive article check's result made
	// under scope ("" when the check proves nothing about the set). A result
	// whose scope is no longer the current one is discarded (false).
	MarkCheckedHealth(ctx context.Context, k Key, h Health, scope string) (bool, error)
	MarkCheckedHealthIfUnchanged(ctx context.Context, observed Entry, h Health, scope string) (bool, error)
	// MarkHealthyRead stores a stream's genuine healthy read: it replaces a
	// Dead seen mid-play but not one an article check proved on the current
	// providers.
	MarkHealthyRead(ctx context.Context, k Key) (bool, error)
}

// MarkHealthyRead stores a stream's healthy read through HealthScope when the
// store has it, else as plain health.
func MarkHealthyRead(ctx context.Context, s Store, k Key) error {
	if hs, ok := s.(HealthScope); ok {
		_, err := hs.MarkHealthyRead(ctx, k)
		return err
	}
	return s.MarkHealth(ctx, k, HealthOK)
}

// MarkChecked stores a check's result through HealthScope when the store
// has it, else as plain health.
func MarkChecked(ctx context.Context, s Store, k Key, h Health, scope string) error {
	if hs, ok := s.(HealthScope); ok {
		_, err := hs.MarkCheckedHealth(ctx, k, h, scope)
		return err
	}
	return s.MarkHealth(ctx, k, h)
}

func (v *library) SetProviderScope(scope string) { v.scope.Store(&scope) }

func (v *library) providerScope() string {
	if s := v.scope.Load(); s != nil {
		return *s
	}
	return ""
}

// scopeCurrent reports whether a result made under scope may be stored.
func (v *library) scopeCurrent(scope string) bool {
	scope = strings.TrimPrefix(scope, PlaybackScopePrefix)
	return scope == "" || scope == v.providerScope()
}

// stickyDead matches a Dead seen on the current provider set, by a check
// or mid-play; stickyArgs are its arguments.
const stickyDead = `(health=? AND ?<>'' AND outcome_scope IN (?,?))`

func (v *library) stickyArgs() []any {
	cur := v.providerScope()
	return []any{HealthDead, cur, cur, PlaybackScopePrefix + cur}
}

// provenDead matches a Dead an article check proved on the current provider
// set; provenArgs are its arguments.
const provenDead = `(health=? AND ?<>'' AND outcome_scope=?)`

func (v *library) provenArgs() []any {
	cur := v.providerScope()
	return []any{HealthDead, cur, cur}
}

// markScoped writes h with scope unless the row's state matches guard.
func (v *library) markScoped(ctx context.Context, k Key, h Health, scope, guard string, args ...any) (bool, error) {
	if h != HealthDead {
		scope = ""
	}
	r, err := v.DB.ExecContext(ctx, `UPDATE vault_releases SET health=?,health_at=?,outcome_scope=? WHERE key=? AND dead=0 AND NOT `+guard,
		append([]any{h, v.Now().Unix(), scope, k}, args...)...)
	if err != nil {
		return false, err
	}
	if n, err := r.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	v.healthChanged(ctx, k, h)
	return true, nil
}

func (v *library) MarkCheckedHealth(ctx context.Context, k Key, h Health, scope string) (bool, error) {
	if !v.scopeCurrent(scope) {
		return false, nil
	}
	guard, args := `(1=0)`, []any(nil)
	if strings.HasPrefix(scope, PlaybackScopePrefix) || scope == "" && h == HealthDead {
		guard, args = provenDead, v.provenArgs() // unproven evidence does not replace a proved Dead
	}
	return v.markGuarded(ctx, k, h, scope, guard, args...)
}

func (v *library) MarkHealthyRead(ctx context.Context, k Key) (bool, error) {
	return v.markUnscoped(ctx, k, HealthOK, provenDead, v.provenArgs()...)
}

// markUnscoped writes h with no scope unless the row matches guard.
func (v *library) markUnscoped(ctx context.Context, k Key, h Health, guard string, args ...any) (bool, error) {
	return v.markGuarded(ctx, k, h, "", guard, args...)
}

// markGuarded is markScoped, with ErrNotFound for a record that is not live;
// a guarded row is left alone without an error.
func (v *library) markGuarded(ctx context.Context, k Key, h Health, scope, guard string, args ...any) (bool, error) {
	stored, err := v.markScoped(ctx, k, h, scope, guard, args...)
	if err != nil || stored {
		return stored, err
	}
	var one int
	if err = v.DB.QueryRowContext(ctx, `SELECT 1 FROM vault_releases WHERE key=? AND dead=0`, k).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return false, err
}

func (v *library) MarkCheckedHealthIfUnchanged(ctx context.Context, observed Entry, h Health, scope string) (bool, error) {
	if !v.scopeCurrent(scope) {
		return false, nil
	}
	var healthAt int64
	if !observed.HealthAt.IsZero() {
		healthAt = observed.HealthAt.Unix()
	}
	return v.markScoped(ctx, observed.Key, h, scope, `(health<>? OR health_at<>? OR outcome_scope<>?)`, observed.Health, healthAt, observed.Scope)
}

// MarkPlaybackMissing records a missing article seen mid-play: Dead with
// the playback prefix on the current scope, or no scope while a provider is
// locked out. It is excluded as before and not refused by the lookup; the
// same set's article sample does not clear it.
func MarkPlaybackMissing(ctx context.Context, s Store, k Key, scope string, locked bool) error {
	if locked || scope == "" { // no providers to tie it to
		scope = ""
	} else {
		scope = PlaybackScopePrefix + scope
	}
	return MarkChecked(ctx, s, k, HealthDead, scope)
}
