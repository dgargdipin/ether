package store

import (
	"database/sql/driver"
	"strings"
	"testing"
	"time"
)

// bindArgs is a 20-argument write as the store sees it: names, paths, a
// JSON document, numbers, a blob, a time and a NULL.
func bindArgs() []driver.NamedValue {
	values := []any{
		"tt0111161", "The Shawshank Redemption", "/media/movies/The Shawshank Redemption (1994)/movie.mkv",
		`{"genres":["Drama"],"cast":[{"name":"Tim Robbins"},{"name":"Morgan Freeman"}],"overview":"` + strings.Repeat("Two imprisoned men bond. ", 40) + `"}`,
		"en", "movie", "Café déjà vu — 東京", "release.group-NAME", "h264", "eac3",
		int64(1994), int64(142), int64(278), int64(1700000000), int64(0),
		1.5, 8.7, []byte{0, 1, 2, 255}, time.Unix(1700000000, 0), nil,
	}
	out := make([]driver.NamedValue, len(values))
	for i, v := range values {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}

func guardCheckers() map[string]func(*driver.NamedValue) error {
	return map[string]func(*driver.NamedValue) error{
		"postgres": (&pgConn{}).CheckNamedValue,
		"sqlite":   (&stmtConn{}).CheckNamedValue,
	}
}

// Text that needs no cleaning costs a scan and nothing else.
func TestWriteGuardDoesNotAllocateForCleanText(t *testing.T) {
	for name, check := range guardCheckers() {
		args := bindArgs()
		allocs := testing.AllocsPerRun(200, func() {
			for i := range args {
				if err := check(&args[i]); err != nil {
					t.Fatal(err)
				}
			}
		})
		if allocs != 0 {
			t.Errorf("%s: %v allocations per 20-argument bind, want 0", name, allocs)
		}
	}
}

func BenchmarkWriteGuardBind20(b *testing.B) {
	for name, check := range guardCheckers() {
		b.Run(name, func(b *testing.B) {
			args := bindArgs()
			b.ReportAllocs()
			for b.Loop() {
				for i := range args {
					_ = check(&args[i])
				}
			}
		})
	}
}
