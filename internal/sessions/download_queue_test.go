package sessions

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestDownloadQueueRestartIgnoresCancelledRun(t *testing.T) {
	st := NewDownloadQueueStore()
	u := &core.User{ID: 1}
	q := st.QueueFor(u.ID, "client", true)
	it := st.Add(q, u, core.Title{Key: core.MovieKey(1)}, core.ClientCaps{}, false, func() (core.DownloadBooking, string) {
		return core.DownloadBooking{ID: "fixture"}, ""
	})
	start := func() DownloadStart {
		t.Helper()
		jobs := st.StartReady(context.Background(), 1, func(*core.User) bool { return true })
		if len(jobs) != 1 || jobs[0].Item != it {
			t.Fatalf("started jobs = %v, want one run of item %d", jobs, it.ID)
		}
		return jobs[0]
	}
	old := start()
	t.Cleanup(st.StopForRestart)
	assertBusy := func() {
		t.Helper()
		if jobs := st.StartReady(context.Background(), 2, func(*core.User) bool { return true }); len(jobs) != 0 {
			t.Fatal("a replacement started while the cancelled worker was still cleaning up")
		}
	}
	st.StopForRestart()
	assertBusy()
	st.FinishRun(it)

	restarted := start()
	st.BeginRestart(q, []int64{it.ID})
	st.FinishRestart(it, core.DownloadBooking{ID: "restarted"}, "")
	assertBusy()
	if restarted.Context.Err() == nil {
		t.Fatal("restart did not cancel the worker")
	}
	st.FinishRun(it)
	current := start()
	st.Progress(old.Context, it, .75)
	st.Fail(old.Context, it, "old error")
	if st.Complete(old.Context, it, "old.mp4", 1, time.Now()) ||
		old.Context.Err() == nil || old.Run == current.Run ||
		it.Status != downloadDeciding || it.Progress != 0 || it.Booking.ID != "restarted" {
		t.Fatalf("cancelled run changed the new run: %+v", it)
	}
	if !st.Complete(current.Context, it, "current.mp4", 1, time.Now()) {
		t.Fatal("current run could not complete")
	}
}

func TestDownloadQueueAdmitsOnlyNewItems(t *testing.T) {
	st := NewDownloadQueueStore()
	u := &core.User{ID: 1}
	q := st.QueueFor(u.ID, "client", true)
	title := core.Title{Key: core.MovieKey(1)}
	caps := core.ClientCaps{}
	first := st.Add(q, u, title, caps, false, func() (core.DownloadBooking, string) { return core.DownloadBooking{ID: "fixture"}, "" })
	duplicate := st.Add(q, u, title, caps, false, func() (core.DownloadBooking, string) {
		t.Fatal("duplicate went through admission")
		return core.DownloadBooking{}, ""
	})
	if duplicate != first {
		t.Fatal("deduplicated item changed identity")
	}
	refused := st.Add(q, u, title, caps, true, func() (core.DownloadBooking, string) { return core.DownloadBooking{}, "quota" })
	t.Cleanup(st.StopForRestart)
	jobs := st.StartReady(context.Background(), 2, func(*core.User) bool { return true })
	if len(jobs) != 1 || jobs[0].Item != first || refused.Status != downloadError {
		t.Fatalf("jobs = %v, refused status = %q", jobs, refused.Status)
	}
}
