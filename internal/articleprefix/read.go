package articleprefix

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// ErrUnconfirmed means bytes left the reader before they could be checked.
// A response that sent them must abort instead of resuming or ending cleanly.
var ErrUnconfirmed = errors.New("bytes already sent were not confirmed")

// Allowed reports whether a request can use a provisional first body read.
func Allowed(r *http.Request) bool {
	return r.Method == http.MethodGet && r.Header.Get(core.DeliveryHopHeader) == "" &&
		!strings.Contains(r.Header.Get("Range"), ",") && !core.DownloadRange(r.Context())
}

// Confirmation owns the outstanding check for a first read.
type Confirmation struct {
	wait func(context.Context) ([]byte, error)
}

// Read takes the first bytes of a response. If those bytes would complete
// the response, hold them until verification succeeds.
func Read(ctx context.Context, src core.ProvisionalReaderAt, p []byte, off, length int64) (int, *Confirmation, error) {
	p = p[:min(int64(len(p)), length)]
	n, wait, err := src.ReadAtProvisional(ctx, p, off)
	if n == len(p) && errors.Is(err, io.EOF) {
		err = nil
	}
	if n == 0 && err == nil {
		err = io.ErrNoProgress
	}
	if wait == nil {
		return n, nil, err
	}
	check := &Confirmation{wait: wait}
	if err != nil || ctx.Err() != nil {
		check.Cancel(ctx)
		return 0, nil, errors.Join(err, ctx.Err())
	}
	if int64(n) == length {
		if _, err := wait(ctx); err != nil {
			return 0, nil, err
		}
		return n, nil, nil
	}
	return n, check, nil
}

// Cancel releases a pending check when the response stops early.
func (c *Confirmation) Cancel(ctx context.Context) {
	if c.wait == nil {
		return
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	_, _ = c.wait(gone)
	c.wait = nil
}

// Wait confirms the emitted prefix and returns the following bytes from the
// same verified article. It consumes the check even if it fails.
func (c *Confirmation) Wait(ctx context.Context) ([]byte, error) {
	rest, err := c.wait(ctx)
	c.wait = nil
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnconfirmed, err)
	}
	return rest, nil
}
