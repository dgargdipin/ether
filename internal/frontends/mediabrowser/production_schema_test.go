package mediabrowser_test

// The server registers its schema by linking every component into one
// binary. Link the same set into this test binary, so store.OpenTest builds
// the production schema on PostgreSQL as well as SQLite. Otherwise a read of
// a table another component owns (such as availability's policy fence
// behind RecordConsoleReleaseEvidence) fails only in this package's tests.
import _ "github.com/braedonsaunders/ether/internal/app"
