// Package admins lets the owner share the console. A role is a named set of
// permissions; each administrator holds one role. A full-access role holds every
// permission, including ones added later, but never the owner's own account
// and sign-in routes. The owner stays the only owner.
package admins

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/identity/grantsurface"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("admins", "identity_grants")
	store.Register("admins", 1, `
CREATE TABLE admin_roles (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	name TEXT NOT NULL,
	color TEXT NOT NULL DEFAULT '',
	full_access INTEGER NOT NULL DEFAULT 0,
	permissions TEXT NOT NULL DEFAULT '[]',
	created_at INTEGER NOT NULL
);
CREATE TABLE admin_members (
	user_id INTEGER PRIMARY KEY,
	role_id INTEGER NOT NULL,
	added_at INTEGER NOT NULL
);
CREATE INDEX admin_members_role ON admin_members(role_id);
`)
	// Remove membership with the viewer. Merging accounts requires a new
	// assignment for the surviving viewer.
	store.RegisterViewerTable("admins", "admin_members", "user_id", store.ViewerMergeDrop)
}

// Errors safe to show the console.
var (
	ErrNotFound   = errors.New("admins: not found")
	ErrInvalid    = errors.New("admins: invalid role")
	ErrNotAllowed = errors.New("admins: not allowed")
)

// MaxRoles bounds how many roles a server keeps.
const MaxRoles = 50

// Surface is the identity grant namespace for delegated console sessions.
const Surface = grantsurface.AdminsConsole

// Role is a named set of permissions.
type Role struct {
	ID          int64    `json:"id"`
	Name        string   `json:"name"`
	Color       string   `json:"color,omitempty"`
	FullAccess  bool     `json:"fullAccess,omitempty"`
	Permissions []string `json:"permissions"`
	Members     int      `json:"members"`
}

// Member is one admins account.
type Member struct {
	UserID  int64     `json:"userId"`
	RoleID  int64     `json:"roleId"`
	AddedAt time.Time `json:"addedAt"`
}

// Store reads and writes roles and members.
type Store struct {
	db  *sql.DB
	now func() time.Time
	mu  sync.Mutex
}

// NewStore returns a Store on db.
func NewStore(db *sql.DB) *Store { return &Store{db: db, now: time.Now} }

// Lock serializes role changes and login across nodes sharing the database.
func (s *Store) Lock(ctx context.Context) (func(), error) {
	if store.DialectOf(s.db) == store.Postgres {
		return store.SessionLock(ctx, s.db, "administrator-roles")
	}
	s.mu.Lock()
	return s.mu.Unlock, nil
}

func revoke(ctx context.Context, tx *sql.Tx, members string, id int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE identity_grants SET revoked=1
		WHERE surface=? AND revoked=0 AND viewer_id IN (`+members+`)`, Surface, id)
	return err
}

var colorRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// Normalize trims r and checks it. Unknown permissions are dropped; a
// full-access role stores no list because it holds everything.
func Normalize(r Role) (Role, error) {
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" || utf8.RuneCountInString(r.Name) > 40 {
		return r, ErrInvalid
	}
	r.Color = strings.TrimSpace(r.Color)
	if r.Color != "" && !colorRe.MatchString(r.Color) {
		return r, ErrInvalid
	}
	if r.FullAccess {
		r.Permissions = []string{}
		return r, nil
	}
	r.Permissions = normalizePermissions(r.Permissions)
	return r, nil
}

func normalizePermissions(permissions []string) []string {
	seen := map[string]bool{}
	perms := make([]string, 0, len(permissions))
	for _, p := range permissions {
		if Known(p) && !seen[p] {
			seen[p] = true
			perms = append(perms, p)
		}
	}
	for view, change := range changeForView {
		if seen[change] && !seen[view] {
			perms = append(perms, view)
		}
	}
	slices.Sort(perms)
	return perms
}

// Roles lists every role with its member count.
func (s *Store) Roles(ctx context.Context) ([]Role, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.id, r.name, r.color, r.full_access, r.permissions,
		(SELECT COUNT(*) FROM admin_members m WHERE m.role_id = r.id)
		FROM admin_roles r ORDER BY r.full_access DESC, r.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Role{}
	for rows.Next() {
		r, err := scanRole(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Role returns one role.
func (s *Store) Role(ctx context.Context, id int64) (Role, error) {
	r, err := scanRole(s.db.QueryRowContext(ctx, `SELECT r.id, r.name, r.color, r.full_access, r.permissions,
		(SELECT COUNT(*) FROM admin_members m WHERE m.role_id = r.id)
		FROM admin_roles r WHERE r.id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Role{}, ErrNotFound
	}
	return r, err
}

func scanRole(scan func(...any) error) (Role, error) {
	var r Role
	var co int
	var perms string
	if err := scan(&r.ID, &r.Name, &r.Color, &co, &perms, &r.Members); err != nil {
		return r, err
	}
	r.FullAccess = co != 0
	r.Permissions = []string{}
	_ = json.Unmarshal([]byte(perms), &r.Permissions)
	r.Permissions = normalizePermissions(r.Permissions)
	return r, nil
}

// SaveRole creates r (ID 0) or replaces it.
func (s *Store) SaveRole(ctx context.Context, r Role) (Role, error) {
	r, err := Normalize(r)
	if err != nil {
		return r, err
	}
	perms, _ := json.Marshal(r.Permissions)
	co := 0
	if r.FullAccess {
		co = 1
	}
	if r.ID == 0 {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM admin_roles`).Scan(&n); err != nil {
			return r, err
		}
		if n >= MaxRoles {
			return r, ErrInvalid
		}
		if err := s.db.QueryRowContext(ctx, `INSERT INTO admin_roles(name, color, full_access, permissions, created_at) VALUES(?, ?, ?, ?, ?) RETURNING id`,
			r.Name, r.Color, co, string(perms), s.now().Unix()).Scan(&r.ID); err != nil {
			return r, err
		}
		return s.Role(ctx, r.ID)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return r, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE admin_roles SET name=?, color=?, full_access=?, permissions=? WHERE id=?`,
		r.Name, r.Color, co, string(perms), r.ID)
	if err != nil {
		return r, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return r, ErrNotFound
	}
	if err := revoke(ctx, tx, "SELECT user_id FROM admin_members WHERE role_id=?", r.ID); err != nil {
		return r, err
	}
	if err := tx.Commit(); err != nil {
		return r, err
	}
	return s.Role(ctx, r.ID)
}

// DeleteRole removes a role and takes it from its members.
func (s *Store) DeleteRole(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM admin_roles WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := revoke(ctx, tx, "SELECT user_id FROM admin_members WHERE role_id=?", id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM admin_members WHERE role_id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// Members lists every administrator.
func (s *Store) Members(ctx context.Context) ([]Member, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user_id, role_id, added_at FROM admin_members ORDER BY added_at, user_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Member{}
	for rows.Next() {
		var m Member
		var at int64
		if err := rows.Scan(&m.UserID, &m.RoleID, &at); err != nil {
			return nil, err
		}
		m.AddedAt = time.Unix(at, 0).UTC()
		out = append(out, m)
	}
	return out, rows.Err()
}

// SetMember gives userID the role roleID, adding them to admins if needed.
func (s *Store) SetMember(ctx context.Context, userID, roleID int64) error {
	if userID <= 0 {
		return ErrInvalid
	}
	if _, err := s.Role(ctx, roleID); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO admin_members(user_id, role_id, added_at) VALUES(?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET role_id=excluded.role_id WHERE admin_members.role_id<>excluded.role_id`, userID, roleID, s.now().Unix())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 0 {
		if err := revoke(ctx, tx, "SELECT user_id FROM admin_members WHERE user_id=?", userID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RemoveMember removes the member and revokes their console grants.
func (s *Store) RemoveMember(ctx context.Context, userID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := revoke(ctx, tx, "SELECT user_id FROM admin_members WHERE user_id=?", userID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM admin_members WHERE user_id=?`, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// RoleOf returns userID's role, or ErrNotFound when they are not admins.
func (s *Store) RoleOf(ctx context.Context, userID int64) (Role, error) {
	if s == nil || s.db == nil || userID <= 0 {
		return Role{}, ErrNotFound
	}
	r, err := scanRole(s.db.QueryRowContext(ctx, `SELECT r.id, r.name, r.color, r.full_access, r.permissions, 0
		FROM admin_members m JOIN admin_roles r ON r.id = m.role_id WHERE m.user_id = ?`, userID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return Role{}, ErrNotFound
	}
	return r, err
}
