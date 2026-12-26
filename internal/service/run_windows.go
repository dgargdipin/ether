//go:build windows

package service

import (
	"time"

	"golang.org/x/sys/windows/svc"
)

func (s *Service) runManaged() error {
	s.prog.stopProgress = make(chan struct{}, 64)
	return svc.Run(s.cfg.Name, windowsServiceHandler{s.prog})
}

type windowsServiceHandler struct{ program *program }

const (
	stopStatusInterval = 2 * time.Second
	stopStatusWaitHint = 10 * time.Second
)

func (h windowsServiceHandler) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	status := svc.Status{State: svc.StartPending}
	changes <- status
	if err := h.program.Start(nil); err != nil {
		h.program.mu.Lock()
		h.program.err = err
		h.program.mu.Unlock()
		return true, 1
	}

	status = svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	changes <- status
	var stopped <-chan struct{}
	var heartbeat <-chan time.Time
	var progress <-chan struct{}
	report := func() {
		status.CheckPoint++
		changes <- status
	}
	for {
		select {
		case request := <-requests:
			switch request.Cmd {
			case svc.Interrogate:
				changes <- status
			case svc.Stop, svc.Shutdown:
				if stopped != nil {
					continue
				}
				status = svc.Status{State: svc.StopPending, WaitHint: uint32(stopStatusWaitHint.Milliseconds())}
				report()
				ticker := time.NewTicker(stopStatusInterval)
				defer ticker.Stop()
				heartbeat = ticker.C
				progress = h.program.stopProgress
				done := make(chan struct{})
				stopped = done
				go func() {
					defer close(done)
					h.program.stopLocked()
				}()
			}
		case <-progress:
			report()
		case <-heartbeat:
			report()
		case <-stopped:
			// x/sys publishes SERVICE_STOPPED after Execute returns.
			return false, 0
		}
	}
}
