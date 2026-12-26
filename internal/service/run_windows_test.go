//go:build windows

package service

import (
	"context"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

func TestWindowsServiceReportsCheckpointsUntilRunExits(t *testing.T) {
	unblock := make(chan struct{})
	stopping := make(chan struct{})
	p := &program{
		stopTimeout:  time.Minute,
		stopProgress: make(chan struct{}, 64),
		run: func(ctx context.Context) error {
			<-ctx.Done()
			ReportShutdownProgress(ctx)
			close(stopping)
			<-unblock
			return ctx.Err()
		},
	}
	requests := make(chan svc.ChangeRequest, 2)
	changes := make(chan svc.Status, 10)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		if serviceSpecific, code := (windowsServiceHandler{p}).Execute(nil, requests, changes); serviceSpecific || code != 0 {
			t.Errorf("service exit = %v, %d", serviceSpecific, code)
		}
	}()
	defer func() {
		close(unblock)
		select {
		case requests <- svc.ChangeRequest{Cmd: svc.Stop}:
		case <-finished:
		}
		<-finished
	}()
	status := func() svc.Status {
		t.Helper()
		select {
		case status := <-changes:
			return status
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for SCM status")
			return svc.Status{}
		}
	}
	if got := status(); got.State != svc.StartPending {
		t.Errorf("first status = %+v", got)
	}
	if got := status(); got.State != svc.Running || got.Accepts&svc.AcceptShutdown == 0 {
		t.Errorf("running status = %+v", got)
	}
	requests <- svc.ChangeRequest{Cmd: svc.Shutdown}
	first := status()
	if first.State != svc.StopPending || first.CheckPoint != 1 || first.WaitHint == 0 {
		t.Fatalf("first stop status = %+v", first)
	}
	select {
	case <-stopping:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown was not requested")
	}
	next := status()
	if next.State != svc.StopPending || next.CheckPoint <= first.CheckPoint || next.WaitHint != first.WaitHint {
		t.Errorf("next stop status = %+v", next)
	}
	select {
	case <-finished:
		t.Fatal("service exited before its shutdown work completed")
	default:
	}
}
