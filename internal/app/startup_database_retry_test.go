package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDatabaseOpenRetryReporting(t *testing.T) {
	starting := &pgconn.PgError{Code: "57P03", Message: "the database system is starting up"}
	for _, tc := range []struct {
		name  string
		err   error
		level string
		text  string
	}{
		{"starting", errors.Join(starting), "WARN", "PostgreSQL is still starting"},
		{"refused", syscall.ECONNREFUSED, "ERROR", "PostgreSQL is unreachable"},
		{"mixed", errors.Join(starting, syscall.ECONNREFUSED), "ERROR", "PostgreSQL is unreachable"},
		{"shutting down", &pgconn.PgError{Code: "57P03", Message: "the database system is shutting down"}, "ERROR", "PostgreSQL is unreachable"},
		{"untyped", errors.New(starting.Message), "ERROR", "PostgreSQL is unreachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := admin.NewLogBuffer(4)
			now := time.Now().UTC()
			a := &App{log: slog.New(logredact.Handler(logs.Handler())), tracker: startup.NewTracker("test", func() time.Time { return now })}
			const secret = "database-test-secret"
			db := config.Database{URL: "postgres://ether:" + secret + "@database.example/ether"}
			const attempt, wait = 2, 4 * time.Second
			a.reportDatabaseOpenRetry(db, attempt, wait, fmt.Errorf("connect to %s: %w", db.URL, tc.err))

			entries := logs.Entries(4, "", "")
			if len(entries) != 1 || entries[0].Level != tc.level || !strings.Contains(entries[0].Message, tc.text) {
				t.Fatalf("retry log = %+v, want %s with %q", entries, tc.level, tc.text)
			}
			attrs := entries[0].Attrs
			if attrs["attempt"] != "2" || attrs["retry"] != "4s" || !strings.Contains(attrs["err"], tc.err.Error()) || attrs["url"] == "" {
				t.Fatalf("retry log lost diagnostics: %+v", attrs)
			}
			if strings.Contains(attrs["url"], secret) || strings.Contains(attrs["err"], secret) {
				t.Fatal("retry log exposed the database password")
			}
			status := a.tracker.Snapshot()
			if status.Phase != startup.PhaseWaitingDatabase || status.Attempt != attempt || status.RetryAt == nil || !status.RetryAt.Equal(now.Add(wait)) {
				t.Fatalf("retry status = %+v", status)
			}
			if status.Failure == nil || status.Failure.Code != startup.FailDatabaseUnreachable ||
				!strings.Contains(status.Failure.Detail, tc.err.Error()) || strings.Contains(status.Failure.Detail, secret) {
				t.Fatal("waiting status lost the safe database failure detail")
			}
		})
	}
}

func TestDatabaseOpenRetryReportingPreservesPGXStartupError(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serverErr := make(chan error, 1)
	t.Cleanup(func() {
		_ = listener.Close()
		if err := <-serverErr; err != nil {
			t.Errorf("PostgreSQL startup reply: %v", err)
		}
	})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			serverErr <- err
			return
		}
		backend := pgproto3.NewBackend(conn, conn)
		message, err := backend.ReceiveStartupMessage()
		if err != nil {
			serverErr <- err
			return
		}
		if _, ok := message.(*pgproto3.StartupMessage); !ok {
			serverErr <- fmt.Errorf("unexpected startup message %T", message)
			return
		}
		backend.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: "57P03", Message: "the database system is starting up"})
		serverErr <- backend.Flush()
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	url := "postgres://ether@" + listener.Addr().String() + "/ether?sslmode=disable"
	var retry error
	db, dialect, err := store.OpenWithRetry(ctx, store.Options{URL: url}, store.RetryOptions{
		OnRetry: func(_ int, _ time.Duration, cause error) {
			retry = cause
			cancel()
		},
	})
	if db != nil {
		_ = db.Close()
		t.Fatal("database opened despite the server's startup error")
	}
	var connect *pgconn.ConnectError
	if dialect != store.Postgres || !errors.As(retry, &connect) || !postgresStillStarting(retry) {
		t.Fatalf("retry did not retain the pgx startup error: %v", retry)
	}
	if !errors.Is(err, retry) || openFailure(err, true) != startup.FailDatabaseUnreachable {
		t.Fatalf("exhausted retry did not retain the startup failure: %v", err)
	}
}
