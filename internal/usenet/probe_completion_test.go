package usenet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func newRecoveryTestPool(t *testing.T, s *nntptest.Server) *pool {
	t.Helper()
	return newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		BackoffMin: time.Hour, BackoffMax: time.Hour,
		FailThreshold: 2, MinIdle: -1, Retries: -1,
	}).pools[0]
}

func expireConnectBackoff(p *pool) {
	p.brk.mu.Lock()
	p.brk.connectUntil = p.brk.now().Add(-time.Second)
	p.brk.mu.Unlock()
}

func TestLateWarmProbeCannotCompleteNewerProbe(t *testing.T) {
	for _, background := range []bool{false, true} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("background=%t/fail=%t", background, fail), func(t *testing.T) {
				s := nntptest.Start(t, nntptest.Options{})
				addSeg(t, s, "a@x", []byte("alpha"))
				p := newRecoveryTestPool(t, s)
				ctx := context.Background()
				if err := p.warm(ctx, 1); err != nil {
					t.Fatal(err)
				}

				entered := make(chan struct{})
				release := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				s.SetFault(func(cmd, _ string) nntptest.Fault {
					if cmd != "DATE" {
						return nntptest.Fault{}
					}
					close(entered)
					<-release
					if fail {
						return nntptest.Fault{Code: 502, Text: "unavailable"}
					}
					return nntptest.Fault{}
				})

				openConnectBackoff(p)
				expireConnectBackoff(p)
				result := make(chan error, 1)
				var idle *Conn
				if background {
					p.minIdle.Store(2)
					p.maintainFloor()
				} else {
					// Hold the idle socket so explicit warming has to dial.
					var err error
					idle, err = p.get(ctx, core.PriorityLive)
					if err != nil {
						t.Fatal(err)
					}
					defer func() {
						if idle != nil {
							p.put(idle, core.PriorityLive)
						}
					}()
					go func() { result <- p.warm(ctx, 1) }()
				}

				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					t.Fatal("warm probe never reached DATE")
				}
				if idle != nil {
					p.put(idle, core.PriorityLive)
					idle = nil
				}
				// An established idle socket can independently prove reachability.
				if ok, err := p.stat(ctx, "a@x"); !ok || err != nil {
					t.Fatalf("idle STAT: %v, %v", ok, err)
				}
				openConnectBackoff(p)
				expireConnectBackoff(p)
				next, err := p.brk.admit()
				if next == 0 || err != nil {
					t.Fatalf("reserve next probe: %d, %v", next, err)
				}

				unblock()
				if background {
					waitWarmIdle(t, p)
				} else if err := <-result; (err != nil) != fail {
					t.Fatalf("explicit warm returned %v, want failure=%t", err, fail)
				}
				if _, err := p.brk.admit(); !errors.Is(err, ErrProviderBackoff) {
					t.Fatalf("late warm completion released probe %d: %v", next, err)
				}
				p.brk.releaseProbe(next)
				if id, err := p.brk.admit(); id == 0 || err != nil {
					t.Fatalf("late warm completion changed the newer probe's cooldown: %d, %v", id, err)
				} else {
					p.brk.releaseProbe(id)
				}
			})
		}
	}
}

func TestFailedRequestProbeDiscardsSocketAndRenewsCooldown(t *testing.T) {
	for _, command := range []string{"STAT", "BODY"} {
		t.Run(command, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{})
			s.SetFault(func(cmd, _ string) nntptest.Fault {
				if cmd == command {
					return nntptest.Fault{Code: 502, Text: "unavailable"}
				}
				return nntptest.Fault{}
			})
			p := newRecoveryTestPool(t, s)
			openConnectBackoff(p)
			expireConnectBackoff(p)

			var err error
			if command == "STAT" {
				_, err = p.stat(context.Background(), "a@x")
			} else {
				_, _, err = p.body(context.Background(), "a@x", nil, core.PriorityLive, nil)
			}
			if !errors.Is(err, ErrServiceUnavailable) {
				t.Fatalf("first %s returned %v, want service unavailable", command, err)
			}
			st := p.stats()
			if st.IdleConnections != 0 || st.LiveConnections != 0 ||
				!st.BackoffUntil.After(time.Now()) || probeReserved(p) {
				t.Fatalf("failed %s probe left idle=%d live=%d cooldown=%v reserved=%t",
					command, st.IdleConnections, st.LiveConnections, st.BackoffUntil, probeReserved(p))
			}
			if _, err := p.brk.admit(); !errors.Is(err, ErrProviderBackoff) {
				t.Fatalf("next dial during cooldown: %v", err)
			}
			s.SetFault(nil)
			expireConnectBackoff(p)
			if _, err := p.stat(context.Background(), "a@x"); err != nil {
				t.Fatalf("next probe could not recover: %v", err)
			}
		})
	}
}

func TestFailedWarmDialPublishesCooldownAndReleaseTogether(t *testing.T) {
	for _, tc := range []struct {
		name            string
		err             error
		warmFails       int
		useAuthCooldown bool
	}{
		{name: "transport", err: errors.New("warm dial failed")},
		{name: "auth", err: &ProtocolError{Code: 481, Msg: "bad credentials"}, useAuthCooldown: true},
		{name: "capacity", err: &ProtocolError{Code: 502, Msg: "too many connections"}, warmFails: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{})
			p := newRecoveryTestPool(t, s)
			p.o.DialContext = func(context.Context, string, string) (net.Conn, error) {
				return nil, tc.err
			}
			p.mu.Lock()
			p.warmFails = tc.warmFails
			p.mu.Unlock()
			openConnectBackoff(p)
			expireConnectBackoff(p)

			var sawProbe, gap atomic.Bool
			p.brk.mu.Lock()
			p.brk.now = func() time.Time {
				now := time.Now()
				if p.brk.networkProbe != 0 {
					sawProbe.Store(true)
				} else if sawProbe.Load() && !p.brk.blockedUntil().After(now) && !p.brk.authUntil.After(now) {
					gap.Store(true)
				}
				return now
			}
			p.brk.mu.Unlock()

			type transition struct {
				probe uint64
				until time.Time
			}
			published := make(chan transition, 1)
			p.brk.onChange = func() {
				p.brk.mu.Lock()
				defer p.brk.mu.Unlock()
				until := p.brk.connectUntil
				if tc.useAuthCooldown {
					until = p.brk.authUntil
				}
				select {
				case published <- transition{p.brk.networkProbe, until}:
				default:
				}
			}

			p.minIdle.Store(1)
			p.maintainFloor()
			waitWarmIdle(t, p)
			p.brk.mu.Lock()
			sawGap := gap.Load()
			p.brk.mu.Unlock()
			if sawGap {
				t.Fatal("warm dial released the probe before recording its cooldown")
			}
			if tc.warmFails > 0 {
				if st := p.stats(); !st.BackoffUntil.After(time.Now()) || probeReserved(p) {
					t.Fatalf("failed warm dial left cooldown=%v reserved=%t", st.BackoffUntil, probeReserved(p))
				}
				return
			}
			select {
			case change := <-published:
				if change.probe != 0 || !change.until.After(time.Now()) {
					t.Fatalf("warm dial published cooldown=%v with reservation=%d", change.until, change.probe)
				}
			default:
				t.Fatal("warm dial failure did not publish a new cooldown")
			}
		})
	}
}

func TestStatManyProvesRecoveryWithOneCommand(t *testing.T) {
	for _, limit := range []int{defaultStatPipelineLimit, 1} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{})
			addSeg(t, s, "present@x", []byte("present"))
			p := newRecoveryTestPool(t, s)
			p.statLimiter.learned = limit
			openConnectBackoff(p)
			expireConnectBackoff(p)
			s.SetFault(func(cmd, arg string) nntptest.Fault {
				if cmd == "STAT" && arg == "present@x" {
					// The first STAT answered 430. That reply must finish
					// the probe before the second command is sent.
					id, err := p.brk.admit()
					if id != 0 || err != nil {
						p.brk.releaseProbe(id)
						return nntptest.Fault{Code: 502, Text: "previous STAT did not complete the probe"}
					}
				}
				return nntptest.Fault{}
			})
			got, err := p.statMany(context.Background(), []string{"missing@x", "present@x"})
			missing, checked := got["missing@x"]
			if err != nil || !got["present@x"] || !checked || missing {
				t.Fatalf("STAT batch on half-open breaker = (%v, %v)", got, err)
			}
		})
	}
}
