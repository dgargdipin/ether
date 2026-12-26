package lifecycle

import (
	"context"
	"testing"
)

// A panicking background job ends that job only; the group still drains
// and later jobs still run (#1566: a nil dereference in one plugin list
// refresh restarted the whole server).
func TestGroupStartRecoversPanickingJob(t *testing.T) {
	var g Group
	if !g.Start(func(context.Context) {
		writeJobEntry(nil)
	}) {
		t.Fatal("Start refused the job")
	}
	// Start's deferred recovery runs before the job is marked done.
	if idle := g.Idle(); idle != nil {
		<-idle
	}
	ran := make(chan struct{})
	if !g.Start(func(context.Context) { close(ran) }) {
		t.Fatal("Start refused the second job")
	}
	<-ran
	if idle := g.Stop(); idle != nil {
		<-idle
	}
}

// A nil destination panics on assignment without causing a memory fault.
func writeJobEntry(entries map[string]int) {
	entries["job"] = 1
}
