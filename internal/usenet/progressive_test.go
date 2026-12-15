package usenet

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
)

type prefixCall struct {
	part core.ArticlePart
	data []byte
	at   time.Time
}

func recordPrefixes() (*core.ArticleProgress, func() []prefixCall) {
	var mu sync.Mutex
	var calls []prefixCall
	progress := &core.ArticleProgress{
		Prefix: func(part core.ArticlePart, data []byte) {
			mu.Lock()
			calls = append(calls, prefixCall{part, bytes.Clone(data), time.Now()})
			mu.Unlock()
		},
	}
	return progress, func() []prefixCall {
		mu.Lock()
		defer mu.Unlock()
		return calls
	}
}

func addPart(t *testing.T, s *nntptest.Server, id string, data []byte, part, total int, begin, fileSize int64) {
	t.Helper()
	if _, err := s.AddYenc(id, data, yenc.EncodeOptions{Name: "f.mkv", Part: part, Total: total, Begin: begin, FileSize: fileSize}); err != nil {
		t.Fatal(err)
	}
}

// A live fetch that asks for progress hears the decoded prefix, with the
// article's header, while the rest of the body is still on the way.
func TestLiveBodyReportsDecodedPrefixBeforeCompletion(t *testing.T) {
	data := make([]byte, 512<<10)
	for i := range data {
		data[i] = byte(i * 7)
	}
	s := nntptest.Start(t, nntptest.Options{BytesPerSecond: 1 << 20})
	addPart(t, s, "big@test", data, 2, 4, int64(len(data))+1, 4*int64(len(data)))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{})
	progress, calls := recordPrefixes()
	got, part, err := f.BodyPartProgress(context.Background(), "big@test", nil, core.PriorityLive, progress)
	done := time.Now()
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("body: %v", err)
	}
	seen := calls()
	if len(seen) < 4 || len(seen) > len(data)/yenc.ProgressStep {
		t.Fatalf("%d prefix reports for %d bytes", len(seen), len(data))
	}
	part.CRCChecked = false // the header alone checks nothing
	if first := seen[0]; first.part != part || done.Sub(first.at) < 200*time.Millisecond {
		t.Fatalf("first report %+v %v before completion, want header %+v well before", first.part, done.Sub(first.at), part)
	}
	for _, c := range seen {
		if !bytes.Equal(c.data, data[:len(c.data)]) {
			t.Fatalf("reported prefix of %d bytes differs from the article", len(c.data))
		}
	}
}

// Read-ahead and prefetch never report a prefix, even when asked.
func TestSpeculativeBodyNeverReportsPrefix(t *testing.T) {
	data := make([]byte, 256<<10)
	s := nntptest.Start(t, nntptest.Options{})
	addPart(t, s, "ra@test", data, 1, 2, 1, 2*int64(len(data)))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{})
	for _, prio := range []core.Priority{core.PriorityReadahead, core.PriorityPrefetch} {
		progress, calls := recordPrefixes()
		if _, _, err := f.BodyPartProgress(context.Background(), "ra@test", nil, prio, progress); err != nil {
			t.Fatal(err)
		}
		if n := len(calls()); n != 0 {
			t.Fatalf("priority %d reported %d prefixes", prio, n)
		}
	}
}

// A flight that reports its prefix goes out alone: it never takes another
// flight into its BODY window and never joins one.
func TestProgressiveFlightIsNeverPipelined(t *testing.T) {
	for _, progressive := range []int{0, 1} {
		s := nntptest.Start(t, nntptest.Options{})
		addSeg(t, s, "a@test", []byte("a"))
		addSeg(t, s, "b@test", []byte("b"))
		f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 3)}, Options{KeepAlive: -1, BodyPipelineDepth: 4})
		p := f.pools[0]
		// Connections 3 with two held leaves exactly the slot the worker
		// itself takes, so the two flights would share one window.
		for range 2 {
			c, err := p.get(context.Background(), core.PriorityLive)
			if err != nil {
				t.Fatal(err)
			}
			defer p.put(c, core.PriorityLive)
		}
		var flights []*bodyFlight
		p.bodyMu.Lock()
		for i, id := range []string{"a@test", "b@test"} {
			if !p.bodyAdmission.TryAcquire(core.PriorityLive) {
				t.Fatal("admission")
			}
			key := bodyKey{id: id, prio: core.PriorityLive}
			fctx, cancel := context.WithCancelCause(context.Background())
			fl := &bodyFlight{key: key, ctx: fctx, cancel: cancel, done: make(chan struct{}), waiters: 1}
			if i == progressive {
				fl.reportProgress(&core.ArticleProgress{Prefix: func(core.ArticlePart, []byte) {}})
			}
			p.bodyFlights[key] = fl
			p.bodyQueue[core.PriorityLive] = append(p.bodyQueue[core.PriorityLive], fl)
			flights = append(flights, fl)
		}
		p.bodyWorkers[core.PriorityLive] = 2 // one running, one pending
		p.bodyWG.Add(1)
		go p.bodyWorker(core.PriorityLive)
		p.bodyMu.Unlock()
		for _, fl := range flights {
			select {
			case <-fl.done:
			case <-time.After(5 * time.Second):
				t.Fatal("flight did not complete")
			}
			if fl.err != nil {
				t.Fatal(fl.err)
			}
		}
		p.bodyWG.Wait()
		p.bodyMu.Lock()
		p.bodyWorkers[core.PriorityLive]--
		p.bodyMu.Unlock()
		if st := p.stats(); st.BODYBatches != 2 || st.BODYPipelined != 0 {
			t.Fatalf("progressive flight %d: batches %d pipelined %d, want 2 and 0", progressive, st.BODYBatches, st.BODYPipelined)
		}
	}
}

// The article a live fetch returns says whether it passed a CRC that
// applies to the part; one whose trailer carries none says so, though it is
// still returned as before. A progressive fetch reports nothing else.
func TestLiveBodyPartCarriesCheckedCRC(t *testing.T) {
	data := make([]byte, 128<<10)
	for i := range data {
		data[i] = byte(i * 13)
	}
	s := nntptest.Start(t, nntptest.Options{})
	addPart(t, s, "crc@test", data, 2, 4, int64(len(data))+1, 4*int64(len(data)))
	enc, err := yenc.EncodeBytes(data, yenc.EncodeOptions{Name: "f.mkv", Part: 3, Total: 4, Begin: 2*int64(len(data)) + 1, FileSize: 4 * int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.LastIndex(enc, []byte(" pcrc32="))
	s.AddArticle("nocrc@test", append(enc[:i:i], enc[i+len(" pcrc32=")+8:]...))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{})
	for _, prio := range []core.Priority{core.PriorityLive, core.PriorityReadahead} {
		if got, part, err := f.BodyPartProgress(context.Background(), "crc@test", nil, prio, nil); err != nil || !bytes.Equal(got, data) || !part.CRCChecked {
			t.Fatalf("priority %d: body %v, CRC checked %v", prio, err, part.CRCChecked)
		}
		if got, part, err := f.BodyPartProgress(context.Background(), "nocrc@test", nil, prio, nil); err != nil || !bytes.Equal(got, data) || part.CRCChecked {
			t.Fatalf("priority %d without pcrc32: body %v, CRC checked %v", prio, err, part.CRCChecked)
		}
	}
	progress, calls := recordPrefixes()
	if part, _, err := f.pools[0].body(context.Background(), "nocrc@test", nil, core.PriorityLive, progress); part != nil || !errors.Is(err, ErrCorrupt) {
		t.Fatalf("progressive BODY without pcrc32: returned part %v, error %v", part != nil, err)
	}
	if len(calls()) == 0 {
		t.Fatal("the CRC-less BODY never reported a prefix")
	}
}

// A progressive BODY's callback belongs to its batch, not to the socket:
// whoever takes the socket the moment it is back in the pool, before the
// previous batch has finished, decodes its own article without that
// batch's callback.
func TestProgressCallbackStaysWithItsBatch(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	a, b := make([]byte, 128<<10), make([]byte, 128<<10)
	for i := range b {
		a[i], b[i] = byte(i*3), byte(i*5+1)
	}
	addPart(t, s, "a@test", a, 1, 2, 1, 2*int64(len(a)))
	addPart(t, s, "b@test", b, 2, 2, int64(len(a))+1, 2*int64(len(a)))
	s.SetFault(func(cmd, id string) nntptest.Fault {
		if cmd == "BODY" && id == "a@test" {
			return nntptest.Fault{Delay: 100 * time.Millisecond}
		}
		return nntptest.Fault{}
	})
	p := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{}).pools[0]
	c, err := p.get(context.Background(), core.PriorityLive)
	if err != nil {
		t.Fatal(err)
	}
	if !p.bodyAdmission.TryAcquire(core.PriorityLive) {
		t.Fatal("admission")
	}
	var mu sync.Mutex
	var heard [][]byte
	fctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	fl := &bodyFlight{key: bodyKey{id: "a@test", prio: core.PriorityLive}, ctx: fctx, cancel: cancel, done: make(chan struct{}), waiters: 1}
	fl.reportProgress(&core.ArticleProgress{Prefix: func(_ core.ArticlePart, data []byte) {
		mu.Lock()
		heard = append(heard, bytes.Clone(data))
		mu.Unlock()
	}})
	go p.runBodyBatch(c, []*bodyFlight{fl}, core.PriorityLive)
	// Hold bodyMu once the BODY is out: the batch then returns its socket
	// but cannot finish (completeBody needs bodyMu).
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		p.bodyMu.Lock()
		if fl.started {
			break
		}
		p.bodyMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("BODY never started")
		}
	}
	next, err := p.get(context.Background(), core.PriorityLive)
	if err != nil {
		p.bodyMu.Unlock()
		t.Fatal(err)
	}
	var got []byte
	next.bodyPipeline(context.Background(), []string{"b@test"}, &yenc.DecodeOptions{}, func(_ int, part *yenc.Part, err error) {
		if err == nil {
			got = part.Data
		}
	})
	p.bodyMu.Unlock()
	<-fl.done
	p.put(next, core.PriorityLive)
	if fl.err != nil || !bytes.Equal(got, b) {
		t.Fatalf("flight %v, next body %d bytes", fl.err, len(got))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(heard) == 0 {
		t.Fatal("the progressive batch reported nothing")
	}
	for _, h := range heard {
		if !bytes.Equal(h, a[:len(h)]) {
			t.Fatalf("the progressive batch heard %d bytes of the next socket owner's article", len(h))
		}
	}
}

// Ordinary body fetches keep the existing metadata contract. Only the
// explicit progressive entry point reports bytes and CRC provenance.
func TestArticleProgressOffByDefault(t *testing.T) {
	data := make([]byte, 256<<10)
	s := nntptest.Start(t, nntptest.Options{})
	addPart(t, s, "off@test", data, 1, 2, 1, 2*int64(len(data)))
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{})
	if got, part, err := f.BodyPart(context.Background(), "off@test", nil, core.PriorityLive); err != nil || part.CRCChecked || !bytes.Equal(got, data) {
		t.Fatalf("ordinary BODY: %d bytes, CRC provenance %v, error %v", len(got), part.CRCChecked, err)
	}
	progress, calls := recordPrefixes()
	if got, part, err := f.BodyPartProgress(context.Background(), "off@test", nil, core.PriorityLive, progress); err != nil || !part.CRCChecked || !bytes.Equal(got, data) {
		t.Fatalf("progressive BODY: %d bytes, CRC provenance %v, error %v", len(got), part.CRCChecked, err)
	}
	if len(calls()) == 0 {
		t.Fatal("no prefix reports for a progressive fetch")
	}
}
