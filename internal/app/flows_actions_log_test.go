package app

import "testing"

func TestFlowActionDepsHandlesNilLogger(t *testing.T) {
	a := &App{}
	deps := a.flowActionDeps()
	if deps.Log == nil {
		t.Fatal("expected non-nil default logger when App.log is nil")
	}
}
