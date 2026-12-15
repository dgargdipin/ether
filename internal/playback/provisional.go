package playback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// copyArticlePrefix handles the first article of an eligible response. On
// success the producer resumes its ordinary loop at the next unread byte.
func (m *Manager) copyArticlePrefix(ctx context.Context, g *generation, src core.ProvisionalReaderAt, ch chan<- chunk, pool *sync.Pool, pos, rem int64, meter, encoderRange bool) (int64, bool) {
	if ctx.Err() != nil {
		return 0, false
	}
	send := func(bp *[]byte, n int, err error) bool {
		select {
		case ch <- chunk{buf: bp, n: n, err: err}:
			return err == nil
		case <-ctx.Done():
			pool.Put(bp)
			return false
		}
	}
	classify := func(err error) error {
		if err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, errDirectReadDeadline) && !errors.Is(err, core.ErrStreamLimit) && !recoverableSourceFailure(err) {
			return fmt.Errorf("%w: %w", core.ErrSourceUnavailable, err)
		}
		return err
	}
	beginRead := func() (time.Time, func()) {
		start := time.Now()
		if meter && g.sess.current() == g {
			return start, g.reads.begin(m.now())
		}
		return start, nil
	}
	endRead := func(start time.Time, finish func(), at int64, n int) {
		if finish != nil {
			finish()
		}
		if n > 0 && meter && g.sess.isRegistered() && g.sess.current() == g {
			now := m.now()
			if encoderRange || !g.sess.noteReadPos(at, n, now, m.opts.SpeedGrace) {
				g.sess.noteFetch(n, time.Since(start), now)
			}
			if rep, ok := g.src.(core.SourceDeliveryReporter); ok {
				g.sess.recordDelivery(rep.SourceDelivery(), now)
			}
		}
	}

	bp := pool.Get().(*[]byte)
	want := min(int64(len(*bp)), rem, firstReadAlign-pos%firstReadAlign)
	start, finish := beginRead()
	n, confirm, err := src.ReadAtProvisional(ctx, (*bp)[:want], pos)
	endRead(start, finish, pos, n)
	if int64(n) == want && errors.Is(err, io.EOF) {
		err = nil
	}
	if err == nil && n == 0 {
		err = io.ErrNoProgress
	}
	if confirm == nil {
		return int64(n), send(bp, n, classify(err))
	}
	defer func() {
		if confirm != nil {
			gone, cancel := context.WithCancel(ctx)
			cancel()
			_, _ = confirm(gone)
		}
	}()
	if ctx.Err() != nil {
		pool.Put(bp)
		return 0, false
	}
	if err != nil {
		return 0, send(bp, 0, classify(err))
	}
	if int64(n) == rem {
		// Hold the entire range when the prefix would complete it.
		_, err = confirm(ctx)
		confirm = nil
		if err != nil {
			n = 0
		}
		return int64(n), send(bp, n, classify(err))
	}
	if !send(bp, n, nil) {
		return 0, false
	}
	rest, err := confirm(ctx)
	confirm = nil
	if err != nil {
		if ctx.Err() == nil {
			send(pool.Get().(*[]byte), 0, fmt.Errorf("%w: %w", errUnconfirmed, err))
		}
		return int64(n), false
	}

	copied := int64(n)
	rest = rest[:min(int64(len(rest)), rem-copied)]
	for len(rest) > 0 && ctx.Err() == nil {
		bp = pool.Get().(*[]byte)
		start, finish = beginRead()
		n = copy(*bp, rest)
		endRead(start, finish, pos+copied, n)
		if !send(bp, n, nil) {
			return copied, false
		}
		copied += int64(n)
		rest = rest[n:]
	}
	return copied, true
}
