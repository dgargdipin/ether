// Package perfbudget reports measured work limits from tests that exercise
// independent functional assertions.
package perfbudget

import (
	"fmt"
	"os"
	"testing"
)

// Exceeded records one breached work budget. Ordinary CI supplies a report
// directory so the evidence survives even when go test hides passing logs.
// Without that directory the assertion remains strict.
func Exceeded(t testing.TB, format string, args ...any) {
	t.Helper()
	message := fmt.Sprintf(format, args...)
	dir := os.Getenv("ETHER_TEST_WORK_REPORT_DIR")
	if dir == "" {
		t.Error(message)
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Errorf("create work budget report directory: %v", err)
		return
	}
	f, err := os.CreateTemp(dir, "work-*.txt")
	if err != nil {
		t.Errorf("create work budget report: %v", err)
		return
	}
	_, err = fmt.Fprintf(f, "%s: %s\n", t.Name(), message)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Errorf("write work budget report: write %v, close %v", err, closeErr)
	}
	t.Logf("work budget diagnostic: %s", message)
}
