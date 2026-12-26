package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/core"
)

type gatedWarmBody struct {
	ctx    context.Context
	prefix *strings.Reader
	tail   *strings.Reader
	resume <-chan struct{}
}

func (b *gatedWarmBody) Read(dst []byte) (int, error) {
	if b.prefix.Len() > 0 {
		return b.prefix.Read(dst)
	}
	select {
	case <-b.resume:
		return b.tail.Read(dst)
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
}

func (*gatedWarmBody) Close() error { return nil }

func TestEncoderWarmDemandSharesOrHedgesRemainingBytes(t *testing.T) {
	for _, stalled := range []bool{false, true} {
		t.Run(fmt.Sprintf("stalled=%t", stalled), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const prefix = "prefix"
				start := int64(pluginSeekOffset)
				rest := strings.Repeat("z", testBlock-len(prefix))
				first := fmt.Sprintf("bytes=%d-%d", start, start+testBlock-1)
				tail := fmt.Sprintf("bytes=%d-%d", start+int64(len(prefix)), start+testBlock-1)
				resume := make(chan struct{})
				requests := make(chan string, 8)
				src := newPluginFirstByteSource(t, false, func(req *http.Request) (io.ReadCloser, error) {
					if tr := httptrace.ContextClientTrace(req.Context()); tr != nil && tr.GotConn != nil {
						tr.GotConn(httptrace.GotConnInfo{})
					}
					h := req.Header.Get("Range")
					switch h {
					case first:
						requests <- h
						return &gatedWarmBody{req.Context(), strings.NewReader(prefix), strings.NewReader(rest), resume}, nil
					case tail:
						if req.Context().Value(hedgeDialKey{}) == true {
							requests <- "hedge " + h
							return io.NopCloser(strings.NewReader(rest)), nil
						}
						requests <- h
						<-req.Context().Done()
						return nil, req.Context().Err()
					default:
						return io.NopCloser(bytes.NewReader(make([]byte, 64*testBlock))), nil
					}
				})
				warm, started := src.f.startRun(core.WithEncoderWarm(t.Context()), start/testBlock, 1, fetchPrefetch, false)
				if !started || <-requests != first {
					t.Fatal("planned range did not start")
				}
				got := make([]byte, testBlock)
				done := make(chan error, 1)
				go func() {
					_, err := src.ReadAtContext(t.Context(), got, start)
					done <- err
				}()
				synctest.Wait()
				if !warm.demand.Load() {
					t.Fatal("overlapping demand did not promote the warm range")
				}
				if !stalled {
					close(resume)
				}
				if err := <-done; err != nil || string(got) != prefix+rest {
					t.Fatalf("shared read returned incorrect bytes, error %v", err)
				}
				synctest.Wait()
				close(requests)
				var ranges []string
				for request := range requests {
					ranges = append(ranges, request)
				}
				if !stalled && len(ranges) != 0 {
					t.Fatalf("healthy join refetched %v", ranges)
				}
				if stalled && (len(ranges) != 2 || ranges[0] != tail || ranges[1] != "hedge "+tail) {
					t.Fatalf("expected primary and hedge for the unread tail, got %v", ranges)
				}
			})
		})
	}
}

func TestEncoderWarmLeavesConnectionForUnrelatedDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(core.WithEncoderWarm(t.Context()))
		defer cancel()
		requests := make(chan string, 16)
		const urgentOffset = 48 * testBlock
		urgentPrefix := fmt.Sprintf("bytes=%d-", urgentOffset)
		src := newPluginFirstByteSource(t, false, func(req *http.Request) (io.ReadCloser, error) {
			h := req.Header.Get("Range")
			if strings.HasPrefix(h, urgentPrefix) {
				requests <- "urgent"
				return io.NopCloser(bytes.NewReader(make([]byte, 16*testBlock))), nil
			}
			if core.IsEncoderWarm(req.Context()) {
				requests <- "warm"
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return io.NopCloser(bytes.NewReader(make([]byte, 64*testBlock))), nil
		})
		var flights []*blockFlight
		for i := int64(0); i < int64(cap(src.f.conns)); i++ {
			flight, started := src.f.startRun(ctx, pluginSeekOffset/testBlock+i, 1, fetchPrefetch, false)
			if !started {
				t.Fatal("missing warm flight")
			}
			flights = append(flights, flight)
		}
		synctest.Wait()
		for i := 0; i < cap(src.f.raSlots); i++ {
			select {
			case lane := <-requests:
				if lane != "warm" {
					t.Fatalf("unexpected request %q", lane)
				}
			default:
				t.Fatal("warm did not fill its allowed slots")
			}
		}
		select {
		case lane := <-requests:
			t.Fatalf("warm occupied the reserved connection: %q", lane)
		default:
		}
		done := make(chan error, 1)
		go func() {
			_, err := src.ReadAtContext(t.Context(), make([]byte, 1), urgentOffset)
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("urgent read waited behind warm ranges")
		}
		cancel()
		for _, fl := range flights {
			<-fl.done
		}
	})
}

type preemptedWarmBody struct {
	ctx    context.Context
	prefix *strings.Reader
	retire <-chan struct{}
}

func (b *preemptedWarmBody) Read(dst []byte) (int, error) {
	if b.prefix.Len() > 0 {
		return b.prefix.Read(dst)
	}
	<-b.ctx.Done()
	<-b.retire
	return 0, b.ctx.Err()
}

func (*preemptedWarmBody) Close() error { return nil }

func TestPreemptedEncoderWarmRetiresBeforeJoiningDemandContinues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const prefix = "arrived"
		const start = pluginSeekOffset
		const suffix = start + len(prefix)
		full := fmt.Sprintf("bytes=%d-%d", start, start+testBlock-1)
		wantRetry := fmt.Sprintf("bytes=%d-", suffix)
		retire := make(chan struct{})
		var release sync.Once
		defer release.Do(func() { close(retire) })
		requests := make(chan string, 16)
		src := newPluginFirstByteSource(t, false, func(req *http.Request) (io.ReadCloser, error) {
			h := req.Header.Get("Range")
			switch {
			case h == full:
				requests <- h
				return &preemptedWarmBody{req.Context(), strings.NewReader(prefix), retire}, nil
			case strings.HasPrefix(h, wantRetry):
				requests <- h
			}
			return io.NopCloser(strings.NewReader(strings.Repeat("z", 64*testBlock))), nil
		})
		fl, started := src.f.startRun(core.WithEncoderWarm(t.Context()), start/testBlock, 1, fetchPrefetch, false)
		if !started || <-requests != full {
			t.Fatal("warm request did not start")
		}
		synctest.Wait()
		admissionDone := src.f.preemptWarm()
		if admissionDone == nil {
			t.Fatal("running warm was not preempted")
		}

		buf := make([]byte, testBlock)
		done := make(chan error, 1)
		go func() {
			// Admission can find this flight between cancellation and its
			// retirement. It must receive the ordinary urgent result.
			_, err := src.ReadAtContext(t.Context(), buf, start)
			done <- err
		}()
		synctest.Wait()
		if !fl.demand.Load() {
			t.Error("reader did not join the retiring flight")
		}
		release.Do(func() { close(retire) })
		<-admissionDone
		if !errors.Is(fl.err, errRunCancelled) {
			t.Errorf("preempted warm published %v", fl.err)
		}
		if err := <-done; err != nil || string(buf) != prefix+strings.Repeat("z", testBlock-len(prefix)) {
			t.Fatalf("joined read returned incorrect bytes, error %v", err)
		}
		select {
		case h := <-requests:
			if !strings.HasPrefix(h, wantRetry) {
				t.Fatalf("retry started at the wrong offset: %s", h)
			}
		default:
			t.Fatal("demand did not request the unread suffix")
		}
	})
}

func TestEncoderWarmYieldsFullFileSlotToUrgentHedge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(core.WithEncoderWarm(t.Context()))
		defer cancel()
		const seek = 48 * testBlock
		seekPrefix := fmt.Sprintf("bytes=%d-", seek)
		warmStarted := make(chan struct{}, 16)
		hedgeStarted := make(chan struct{}, 1)
		src := newPluginFirstByteSource(t, false, func(req *http.Request) (io.ReadCloser, error) {
			if tr := httptrace.ContextClientTrace(req.Context()); tr != nil && tr.GotConn != nil {
				tr.GotConn(httptrace.GotConnInfo{})
			}
			if strings.HasPrefix(req.Header.Get("Range"), seekPrefix) {
				if req.Context().Value(hedgeDialKey{}) == true {
					hedgeStarted <- struct{}{}
					return io.NopCloser(strings.NewReader(strings.Repeat("h", 16*testBlock))), nil
				}
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			if core.IsEncoderWarm(req.Context()) {
				warmStarted <- struct{}{}
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return io.NopCloser(bytes.NewReader(make([]byte, 64*testBlock))), nil
		})
		// Fill every speculative slot and leave one more worker queued.
		var warms []*blockFlight
		for i := int64(0); i <= int64(cap(src.f.raSlots)); i++ {
			fl, started := src.f.startRun(ctx, pluginSeekOffset/testBlock+i, 1, fetchPrefetch, false)
			if !started {
				t.Fatal("warm flight did not register")
			}
			warms = append(warms, fl)
		}
		synctest.Wait()
		if len(warmStarted) != cap(src.f.raSlots) {
			t.Fatalf("started %d warm requests for %d speculative slots", len(warmStarted), cap(src.f.raSlots))
		}
		got := make([]byte, 1)
		// The fake primary never sends bytes. Only an admitted hedge can
		// complete the read before this virtual safety deadline.
		readCtx, stop := context.WithTimeout(t.Context(), bodyStallTimeout)
		defer stop()
		n, err := src.ReadAtContext(readCtx, got, seek)
		if err != nil || n != 1 || got[0] != 'h' || len(hedgeStarted) != 1 {
			t.Fatalf("urgent hedge did not deliver: got %q, n=%d, err=%v", got, n, err)
		}
		cancel()
		for _, fl := range warms {
			<-fl.done
			if !errors.Is(fl.err, errRunCancelled) {
				t.Fatalf("warm yielded with %v", fl.err)
			}
		}
	})
}

func TestEncoderWarmCancellationRetriesJoinedDemand(t *testing.T) {
	for _, queued := range []bool{true, false} {
		t.Run(fmt.Sprintf("queued=%t", queued), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const start = pluginSeekOffset
				const prefix = "warm"
				wantOffset := int64(start)
				want := strings.Repeat("z", testBlock)
				if !queued {
					wantOffset += int64(len(prefix))
					want = prefix + want[len(prefix):]
				}
				warmStarted := make(chan struct{}, 1)
				urgentRanges := make(chan string, 8)
				src := newPluginFirstByteSource(t, false, func(req *http.Request) (io.ReadCloser, error) {
					if core.IsEncoderWarm(req.Context()) {
						warmStarted <- struct{}{}
						return &gatedWarmBody{ctx: req.Context(), prefix: strings.NewReader(prefix)}, nil
					}
					urgentRanges <- req.Header.Get("Range")
					return io.NopCloser(strings.NewReader(strings.Repeat("z", 64*testBlock))), nil
				})
				if queued {
					for range cap(src.f.raSlots) {
						src.f.raSlots <- struct{}{}
					}
				}
				ctx, cancel := context.WithCancel(core.WithEncoderWarm(t.Context()))
				defer cancel()
				fl, started := src.f.startRun(ctx, start/testBlock, 1, fetchPrefetch, false)
				if !started {
					t.Fatal("warm flight did not register")
				}
				synctest.Wait()
				if (len(warmStarted) == 0) != queued {
					t.Fatal("warm flight did not reach the expected admission state")
				}
				buf := make([]byte, testBlock)
				done := make(chan error, 1)
				go func() {
					_, err := src.ReadAtContext(t.Context(), buf, start)
					done <- err
				}()
				synctest.Wait()
				if !fl.demand.Load() {
					t.Fatal("urgent read did not join the warm flight")
				}

				// Expose the warm child's cancellation first. The parent
				// normally cancels both children without a defined order.
				fl.encoderWarm.stop()
				<-fl.done
				if !errors.Is(fl.err, errRunCancelled) {
					t.Errorf("abandoned warm published %v, want errRunCancelled", fl.err)
				}
				if err := <-done; err != nil || string(buf) != want {
					t.Fatalf("joined read failed to resume, error %v", err)
				}
				select {
				case got := <-urgentRanges:
					if !strings.HasPrefix(got, fmt.Sprintf("bytes=%d-", wantOffset)) {
						t.Fatalf("urgent retry requested %q, want offset %d", got, wantOffset)
					}
				default:
					t.Fatal("urgent read did not request the unread bytes")
				}
			})
		})
	}
}

func TestUrgentFileAdmissionRetriesWarmPreemption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("x")), Request: req}, nil
		})}
		e := newFixtureEngine(nil, EngineOptions{HTTPClient: client})
		defer e.Close()

		prior, cancelPrior := context.WithCancel(t.Context())
		cancelPrior()
		next, cancelNext := context.WithCancel(t.Context())
		defer cancelNext()
		first, second := new(warmTransfer), new(warmTransfer)
		released := make(chan struct{})
		f := &remoteFile{conns: make(chan struct{}, 1), warmRuns: map[*warmTransfer]warmAdmission{
			first:  {ctx: prior, preempt: cancelPrior, demand: new(atomic.Bool), released: released},
			second: {ctx: next, preempt: cancelNext, demand: new(atomic.Bool), released: make(chan struct{})},
		}}
		f.conns <- struct{}{}
		ctx, cancel := context.WithCancel(context.WithValue(t.Context(), fileWarmYieldKey{}, f))
		defer cancel()
		done := make(chan error, 1)
		go func() {
			resp, _, err := e.get(ctx, "https://example.invalid/media", 0, 0, 1, false, f.conns, nil)
			if err == nil {
				err = resp.Body.Close()
			}
			done <- err
		}()
		synctest.Wait()

		// A competing reader has already taken the previous warm's slot,
		// so the release notification is observable while the file is full.
		f.bmu.Lock()
		delete(f.warmRuns, first)
		close(released)
		f.bmu.Unlock()
		synctest.Wait()
		if next.Err() == nil {
			t.Fatal("urgent admission did not yield the next warm request")
		}
		<-f.conns
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}
