package clusterconfig

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/dburl"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/jackc/pgx/v5/pgconn"
)

// SetupRequest carries secrets only in memory until the stopped server applies it.
type SetupRequest struct {
	Mode        string `json:"mode"`
	DatabaseURL string `json:"databaseUrl"`
	Token       string `json:"token"`
	Replace     bool   `json:"replace"`
}

func (s SetupRequest) URL() string {
	if s.DatabaseURL != "" {
		return s.DatabaseURL
	}
	t, _ := ParseJoinToken(s.Token)
	return t.DatabaseURL
}

func (s SetupRequest) Validate() error {
	if s.Mode != "create" && s.Mode != "join" {
		return errors.New("choose create or join")
	}
	if s.Mode == "join" {
		if _, err := ParseJoinToken(s.Token); err != nil {
			return err
		}
	}
	if !dburl.IsPostgres(s.URL()) {
		return errors.New("enter a PostgreSQL connection URL")
	}
	return nil
}

type setupNotice string

func (notice setupNotice) Error() string { return string(notice) }

var (
	errSetupCopyData         = setupNotice(extend.T("PostgreSQL rejected a value from the SQLite database. Your server is still running on SQLite and nothing was changed. Report this on GitHub so the next update can move it, then try again with a fresh empty database.").Source)
	errSetupCopyConnection   = setupNotice(extend.T("The connection to PostgreSQL dropped while copying. Check the connection and use a fresh empty database to try again.").Source)
	errSetupVerify           = setupNotice(extend.T("Ether could not verify the copied data. Check the Ether logs and use a fresh empty database to try again.").Source)
	errSetupExistingCluster  = setupNotice(extend.T("This database already contains cluster settings. Join that cluster with a token.").Source)
	errSetupBusy             = setupNotice(extend.T("Another move is already using this PostgreSQL database.").Source)
	errSetupConnect          = setupNotice(extend.T("Ether could not reach PostgreSQL. Check the host, port, and database encryption settings from the machine running Ether.").Source)
	errSetupAuth             = setupNotice(extend.T("PostgreSQL rejected the login. Check the database user and password.").Source)
	errSetupDatabase         = setupNotice(extend.T("PostgreSQL could not find that database. Check the database name.").Source)
	errSetupReadOnly         = setupNotice(extend.T("This PostgreSQL connection is read-only. Use the database server that accepts writes.").Source)
	errSetupSchema           = setupNotice(extend.T("The PostgreSQL user cannot create tables in the selected schema. Give the database user permission to use and create in that schema.").Source)
	errSetupExtension        = setupNotice(extend.T("Ether needs the pg_trgm extension. Ask your PostgreSQL administrator to install it in this database and make it visible to the database user.").Source)
	errSetupMigration        = setupNotice(extend.T("Ether could not prepare the PostgreSQL database. Check the PostgreSQL logs for the failed update before trying again.").Source)
	errSetupMigrationTimeout = setupNotice(extend.T("Preparing PostgreSQL took too long. Close other connections that are blocking changes to the database, then try again.").Source)
	errSetupSource           = setupNotice(extend.T("Ether could not open its SQLite database to copy your data. Check the data folder and the Ether logs.").Source)
	errSetupCopyUpdated      = setupNotice(extend.T("Ether was updated after an earlier copy into this database stopped. Choose a new, empty database.").Source)
	errSetupCopy             = setupNotice(extend.T("Ether could not copy your data to PostgreSQL. Check the Ether logs, then use a fresh empty database to try again.").Source)
	errSetupCopyTimeout      = setupNotice(extend.T("Copying data to PostgreSQL took too long. Check for slow storage or another connection blocking writes, then try with a fresh empty database.").Source)
	errSetupSettings         = setupNotice(extend.T("Ether could not save the cluster settings. Check the Ether logs and the database connection before trying again.").Source)
	errSetupSave             = setupNotice(extend.T("Ether could not save the PostgreSQL connection in its data folder. Check that the folder is writable and has free space.").Source)
	errMoveUpgrade           = setupNotice(extend.T("Ether could not finish a database update on SQLite, so the move could not start. Check the Ether logs before trying again.").Source)
	errMoveTierStaged        = setupNotice(extend.T("An earlier database change is still paused. Let it finish first, then start the move.").Source)
	errMoveCaptureLost       = setupNotice(extend.T("Ether stopped recording changes during the move, so it stopped the copy. Your server still runs on SQLite. Start the move again.").Source)
	errMoveUpdated           = setupNotice(extend.T("Ether was updated during the move. Start the move again. It copies everything again.").Source)
	errMoveDiverged          = setupNotice(extend.T("The copy did not match SQLite when Ether checked it. Check the Ether logs before trying again.").Source)
	errMoveNoKey             = setupNotice(extend.T("A table in this database cannot be copied while Ether runs. Check the Ether logs before trying again.").Source)
	errMoveConnection        = setupNotice(extend.T("The connection to PostgreSQL dropped during the move. Check the connection and try again.").Source)
	errMoveCopy              = setupNotice(extend.T("Ether could not copy your data to PostgreSQL. Check the Ether logs before trying again.").Source)
	errTransferConflict      = setupNotice(extend.T("Another program uses or is linked to {name} in this database. Remove that link or choose a separate database.").Source)
	// ErrSetupLocalRead reports unreadable settings or credentials before setup.
	ErrSetupLocalRead = setupNotice(extend.T("Ether could not read the settings or credential key in its data folder. Check that both files are readable.").Source)
)

func transferConflictName(err error) string {
	var conflict *store.PostgresTransferConflict
	if errors.As(err, &conflict) {
		return conflict.Name
	}
	return ""
}

// setupValueNotice names the table, column and row PostgreSQL would not
// store, so the owner can report exactly that. The message is a template;
// SetupErrorParams fills it.
type setupValueNotice struct{ table, column, row string }

var (
	setupValueMessage    = extend.T("PostgreSQL could not store a value from the {table} table ({column} column, {row}). Your server is still running on SQLite and nothing was changed. Report this message on GitHub so the next update can move it, then try again with a fresh empty database.").Source
	setupValueRowMessage = extend.T("PostgreSQL could not store a row of the {table} table ({row}). Your server is still running on SQLite and nothing was changed. Report this message on GitHub so the next update can move it, then try again with a fresh empty database.").Source
)

func (n setupValueNotice) Error() string {
	if n.column == "" {
		return setupValueRowMessage
	}
	return setupValueMessage
}

func (n setupValueNotice) params() map[string]string {
	row := n.row
	if row == "" {
		row = "?"
	}
	return map[string]string{"table": n.table, "column": n.column, "row": row}
}

// copyValueError reports a row the copy could not store, unless the cause
// was the connection or the database rather than the value.
func copyValueError(err error) (error, bool) {
	var value *store.CopyValueError
	if !errors.As(err, &value) {
		return nil, false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && !strings.HasPrefix(pgErr.Code, "22") && !strings.HasPrefix(pgErr.Code, "23") {
		return nil, false
	}
	return fmt.Errorf("%w: %w", setupValueNotice{table: value.Table, column: value.Column, row: value.Row}, err), true
}

// setupStage keeps the diagnostic for logs and a safe, actionable message for the console.
func setupStage(stage, cause error) error {
	return fmt.Errorf("%w: %w", stage, cause)
}

func setupPostgresError(err, fallback error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "28000", "28P01":
			return setupStage(errSetupAuth, err)
		case "3D000":
			return setupStage(errSetupDatabase, err)
		case "42501":
			if fallback == errSetupMigration && strings.Contains(pgErr.Message, "permission denied for schema") {
				return setupStage(errSetupSchema, err)
			}
		case "55P03", "57014":
			if fallback == errSetupMigration {
				return setupStage(errSetupMigrationTimeout, err)
			}
		case "25006":
			return setupStage(errSetupReadOnly, err)
		case "22021", "22P05":
			if fallback == errSetupCopy || fallback == errMoveCopy {
				return setupStage(errSetupCopyData, err)
			}
		}
	}
	if fallback == errSetupMigration && errors.Is(err, context.DeadlineExceeded) {
		fallback = errSetupMigrationTimeout
	}
	var connectionError *pgconn.ConnectError
	if errors.As(err, &connectionError) {
		fallback = errSetupConnect
	}
	return setupStage(fallback, err)
}

// CheckSetup checks connectivity and eligibility without migrations, writes or
// consuming a join token. Apply repeats the authoritative checks after shutdown.
func CheckSetup(ctx context.Context, s SetupRequest) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if s.Mode == "create" {
		return CheckDestination(ctx, s.URL())
	}
	db, err := sql.Open(store.PostgresDriverName, s.URL())
	if err != nil {
		return setupNotice(extend.T("Check the PostgreSQL connection details and try again.").Source)
	}
	defer db.Close()
	tables, err := inspectDestination(ctx, db)
	if err != nil {
		return err
	}
	if tables == 0 {
		return setupNotice(extend.T("This database has no Ether cluster. Create the cluster on the first server.").Source)
	}
	tok, _ := ParseJoinToken(s.Token)
	return checkJoin(ctx, db, tok, time.Now())
}

// CheckDestination tests an empty PostgreSQL destination without writing.
func CheckDestination(ctx context.Context, url string) error {
	if !dburl.IsPostgres(url) {
		return setupNotice(extend.T("Enter a PostgreSQL connection URL.").Source)
	}
	db, err := sql.Open(store.PostgresDriverName, url)
	if err != nil {
		return setupNotice(extend.T("Check the PostgreSQL connection details and try again.").Source)
	}
	defer db.Close()
	return checkDestination(ctx, db)
}

func checkDestination(ctx context.Context, db *sql.DB) error {
	tables, err := inspectDestination(ctx, db)
	if err != nil {
		return err
	}
	if err := store.CheckPostgresTransferDestination(ctx, db); err != nil {
		return err
	}
	if tables != 0 {
		// An earlier move or setup that failed leaves Ether's empty tables
		// behind; copying into them again is safe.
		if empty, err := store.EmptyEtherSchema(ctx, db); err != nil || !empty {
			return setupNotice(extend.T("This database schema already contains data. Choose an empty database or join its existing cluster.").Source)
		}
	}
	return checkCreatePermissions(ctx, db)
}

func inspectDestination(ctx context.Context, db *sql.DB) (int, error) {
	if err := db.PingContext(ctx); err != nil {
		return 0, setupNotice(SetupError(setupPostgresError(err, errSetupConnect)))
	}
	var version string
	if err := db.QueryRowContext(ctx, `SHOW server_version_num`).Scan(&version); err != nil {
		return 0, setupNotice(extend.T("Ether could not read the PostgreSQL version. Check the connection and try again.").Source)
	}
	v, _ := strconv.Atoi(version)
	if v < 140000 {
		return 0, setupNotice(extend.T("Use PostgreSQL 14 or newer.").Source)
	}
	tables, err := store.CountPostgresTransferTables(ctx, db)
	if err != nil {
		return 0, setupNotice(extend.T("Ether could not inspect the PostgreSQL schema. Check the connection and permissions.").Source)
	}
	return tables, nil
}

func checkCreatePermissions(ctx context.Context, db *sql.DB) error {
	var writable, schema, extensionVisible, extensionInstallable bool
	if err := db.QueryRowContext(ctx, `SELECT
		current_setting('transaction_read_only') = 'off',
		EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = current_schema()
			AND has_schema_privilege(oid, 'USAGE') AND has_schema_privilege(oid, 'CREATE')),
		EXISTS (SELECT 1 FROM pg_opclass WHERE opcname = 'gin_trgm_ops' AND pg_opclass_is_visible(oid)),
		EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = 'pg_trgm' AND installed_version IS NULL)
			AND has_database_privilege(current_database(), 'CREATE')`).Scan(
		&writable, &schema, &extensionVisible, &extensionInstallable); err != nil {
		return setupNotice(extend.T("Ether could not check PostgreSQL permissions. Check the connection and try again.").Source)
	}
	switch {
	case !writable:
		return errSetupReadOnly
	case !schema:
		return errSetupSchema
	case !extensionVisible && !extensionInstallable:
		return errSetupExtension
	default:
		return nil
	}
}

func checkJoin(ctx context.Context, db *sql.DB, tok JoinToken, now time.Time) error {
	doc, found, err := NewShared(db).LoadShared(ctx)
	if err != nil || !found {
		return errors.New("could not read the cluster settings from this database")
	}
	if config.KeyFingerprint(tok.Key) != doc.KeyFingerprint {
		return ErrTokenInvalid
	}
	var hash string
	var expires, used int64
	if err := db.QueryRowContext(ctx, `SELECT secret_hash, expires_at, used_at FROM clusterconfig_join_tokens WHERE id=?`, tok.ID).Scan(&hash, &expires, &used); err != nil {
		return ErrTokenInvalid
	}
	if subtle.ConstantTimeCompare([]byte(hash), []byte(secretHash(tok.ID, tok.Secret))) != 1 {
		return ErrTokenInvalid
	}
	if used != 0 {
		return ErrTokenUsed
	}
	if now.Unix() >= expires {
		return ErrTokenExpired
	}
	return nil
}

// MoveError is the console's message for an online move that stopped.
func MoveError(err error) string {
	switch {
	case err == nil:
		return ""
	}
	if transferConflictName(err) != "" {
		return errTransferConflict.Error()
	}
	if value, ok := copyValueError(err); ok {
		return SetupError(value)
	}
	switch {
	case errors.Is(err, store.ErrMoveTierStaged):
		return errMoveTierStaged.Error()
	case errors.Is(err, store.ErrMoveUpgradePending):
		return errMoveUpgrade.Error()
	case errors.Is(err, store.ErrMoveCaptureLost):
		return errMoveCaptureLost.Error()
	case errors.Is(err, store.ErrMoveSchemaChanged), errors.Is(err, store.ErrRestoreSchemaChanged):
		return errMoveUpdated.Error()
	case errors.Is(err, store.ErrMoveDiverged):
		return errMoveDiverged.Error()
	case errors.Is(err, store.ErrMoveNoKey):
		return errMoveNoKey.Error()
	case errors.Is(err, store.ErrNotEmpty), errors.Is(err, errSetupBusy), errors.Is(err, errSetupSave):
		return SetupError(err)
	}
	var notice setupNotice
	if errors.As(err, &notice) {
		return notice.Error()
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) && store.IsUnavailable(err) {
		return errMoveConnection.Error()
	}
	return SetupError(setupPostgresError(err, errMoveCopy))
}

// MoveErrorParams fills the placeholders of MoveError's message, or is nil
// when it has none.
func MoveErrorParams(err error) map[string]string {
	if params := SetupErrorParams(err); params != nil {
		return params
	}
	if value, ok := copyValueError(err); ok {
		return SetupErrorParams(value)
	}
	return nil
}

// SwitchToPostgres points a stopped standalone server's settings at the
// PostgreSQL database an online move cut over to. beforeSwitch runs first
// (the move saves the settings it replaces).
func SwitchToPostgres(dir, databaseURL string, beforeSwitch func() error) error {
	cfg, err := config.Open(dir)
	if err != nil {
		return setupStage(ErrSetupLocalRead, err)
	}
	defer cfg.Close()
	if err := beforeSwitch(); err != nil {
		return setupStage(errSetupSave, err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Database = config.Database{Driver: config.DatabasePostgres, URL: databaseURL, Mode: config.DatabaseModeStandalone}
		return nil
	}); err != nil {
		return setupStage(errSetupSave, err)
	}
	return nil
}

// SetupErrorParams fills the placeholders of SetupError's message, or is
// nil when it has none.
func SetupErrorParams(err error) map[string]string {
	if name := transferConflictName(err); name != "" {
		return map[string]string{"name": name}
	}
	var value setupValueNotice
	if errors.As(err, &value) {
		return value.params()
	}
	return nil
}

// SetupError never includes connection strings or join-token material.
func SetupError(err error) string {
	if err == nil {
		return ""
	}
	if transferConflictName(err) != "" {
		return errTransferConflict.Error()
	}
	var value setupValueNotice
	if errors.As(err, &value) {
		return value.Error()
	}
	var notice setupNotice
	if errors.As(err, &notice) {
		return notice.Error()
	}
	for _, known := range []error{ErrTokenInvalid, ErrTokenUsed, ErrTokenExpired, config.ErrKeyMismatch} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	if errors.Is(err, store.ErrNotEmpty) {
		return extend.T("This database already has data. Use a new, empty database for the cluster.").Source
	}
	if strings.Contains(err.Error(), "already holds an Ether cluster") {
		return extend.T("This database already contains a cluster. Join it using a new token.").Source
	}
	return extend.T("Cluster setup could not finish. Check the Ether logs before trying again.").Source
}
