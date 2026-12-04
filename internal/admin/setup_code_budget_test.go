package admin

import (
	"testing"
	"time"
)

func TestSetupCodeFailureBudgetWindow(t *testing.T) {
	var budget setupFailureBudget
	now := time.Unix(0, 0)
	for i := range setupFailureLimit {
		retry, exhausted := budget.recordAttempt(now, true)
		if retry != 0 || exhausted != (i == setupFailureLimit-1) {
			t.Fatalf("attempt %d: retry %v, exhausted %t", i+1, retry, exhausted)
		}
	}
	if retry, exhausted := budget.recordAttempt(now.Add(45*time.Minute), false); retry != 15*time.Minute || exhausted {
		t.Fatalf("locked window: retry %v, exhausted %t", retry, exhausted)
	}
	if retry, exhausted := budget.recordAttempt(now.Add(time.Hour), false); retry != 0 || exhausted {
		t.Fatalf("expired window: retry %v, exhausted %t", retry, exhausted)
	}
}
