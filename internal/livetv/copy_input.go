package livetv

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	copyPlaylistTTL = 500 * time.Millisecond
	copySegmentTTL  = 20 * time.Second
	copyCacheBytes  = 32 << 20
	copyCacheItems  = 128
)

var errCopyObjectTooLarge = errors.New("live object exceeds the shared input cache limit")

type copyInputKey struct {
	channel, source, upstream string
	viewer                    int64
}

// sharedCopyInput extends the transport stream tap to segmented sources.
// Each grant still rewrites playlists and tracks its own reader position,
// but all readers fetch the same upstream manifests and compressed objects.
type sharedCopyInput struct {
	key      copyInputKey
	refs     int // guarded by inputRelay.mu
	failover atomic.Uint64
	retired  chan struct{}
	variant  core.ClientCaps // fixed by the first grant for this shared input

	mu         sync.Mutex
	paceDone   chan struct{}
	root       *cachedManifest
	rootUntil  time.Time
	objects    map[copyObjectKey]*copyObject
	cacheBytes int
}

type copyObjectKey struct {
	url, byteRange, ifRange string
}

type copyObject struct {
	done     chan struct{}
	response http.Response
	body     []byte
	err      error
	expires  time.Time
}

func (r *inputRelay) acquireCopyInputLocked(g *inputGrant, ss *session, sourceID, raw string) {
	key := copyInputKey{channel: g.histChannel, source: sourceID, upstream: g.rootTapKey(raw, g.headers, g.mediaHeaders)}
	if ss.info.Channel.Personal != nil {
		key.viewer = ss.info.UserID
	}
	if r.copyInputs == nil {
		r.copyInputs = make(map[copyInputKey]*sharedCopyInput)
	}
	input := r.copyInputs[key]
	if input == nil {
		for other := range r.copyInputs {
			if other.channel == key.channel && other.source == key.source && other.viewer == key.viewer {
				g.log.Info("live copy input needs a separate provider connection", "reason", "resolved upstream or request credentials changed")
				break
			}
		}
		input = &sharedCopyInput{
			key: key, retired: make(chan struct{}), variant: g.variantCaps,
			objects: make(map[copyObjectKey]*copyObject),
		}
		r.copyInputs[key] = input
	}
	input.refs++
	g.copyInput = input
	// Keep the first tune's upstream quality selection. Any downstream
	// remux or compatibility conversion still uses the viewer's own caps.
	g.variantCaps = input.variant
	g.copyInputGeneration = input.failover.Load()
}

func (r *inputRelay) releaseCopyInput(input *sharedCopyInput) {
	r.mu.Lock()
	defer r.mu.Unlock()
	input.refs--
	if input.refs == 0 {
		delete(r.copyInputs, input.key)
		close(input.retired)
	}
}

// pace admits the shared input once, even when several viewers tune before
// the tap or the first playlist is ready. A cancelled opener leaves it retryable.
func (input *sharedCopyInput) pace(ctx context.Context, g *inputGrant, admit func() (time.Duration, error)) (time.Duration, error) {
	started := time.Now()
	input.mu.Lock()
	for input.paceDone != nil {
		done := input.paceDone
		input.mu.Unlock()
		select {
		case <-ctx.Done():
			return time.Since(started), ctx.Err()
		case <-done:
		}
		input.mu.Lock()
		if input.paceDone == done {
			input.mu.Unlock()
			g.paced.Store(true)
			return time.Since(started), nil
		}
	}
	done := make(chan struct{})
	input.paceDone = done
	input.mu.Unlock()
	wait, err := admit()
	input.mu.Lock()
	if err != nil {
		input.paceDone = nil
	}
	close(done)
	input.mu.Unlock()
	return wait, err
}

func (g *inputGrant) copyInputFailingOver() bool {
	return g != nil && g.copyInput != nil && g.copyInput.failover.Load() != g.copyInputGeneration
}

func (g *inputGrant) notifyCopyInputFailover() {
	if g != nil && g.copyInput != nil {
		g.copyInput.failover.CompareAndSwap(g.copyInputGeneration, g.copyInputGeneration+1)
	}
}

func (input *sharedCopyInput) rememberRoot(cm *cachedManifest) {
	input.mu.Lock()
	defer input.mu.Unlock()
	input.root, input.rootUntil = cm, time.Now().Add(copyPlaylistTTL)
}

func (input *sharedCopyInput) rootManifest(raw string) *cachedManifest {
	input.mu.Lock()
	defer input.mu.Unlock()
	if cm := input.root; cm != nil && cm.raw == raw && (cm.isMaster || time.Now().Before(input.rootUntil)) {
		return cm
	}
	return nil
}

func (input *sharedCopyInput) hasManifest() bool {
	input.mu.Lock()
	defer input.mu.Unlock()
	// An endless stream must always use the original tap path.
	return input.root != nil
}

func (input *sharedCopyInput) fetch(ctx context.Context, key copyObjectKey, segment bool, fetch func() (*http.Response, error)) (*http.Response, error) {
	for {
		input.mu.Lock()
		if err := ctx.Err(); err != nil {
			input.mu.Unlock()
			return nil, err
		}
		input.pruneLocked(time.Now(), 0)
		obj := input.objects[key]
		if obj != nil {
			input.mu.Unlock()
			select {
			case <-obj.done:
				if errors.Is(obj.err, context.Canceled) {
					// The opening reader left. A remaining reader can retry.
					continue
				}
				return obj.result()
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		obj = &copyObject{done: make(chan struct{})}
		input.objects[key] = obj
		input.mu.Unlock()

		res, err := fetch()
		if err == nil {
			obj.response = *res
			obj.response.Body = nil
			if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusPartialContent {
				if res.ContentLength > copyCacheBytes {
					err = errCopyObjectTooLarge
				} else {
					obj.body, err = io.ReadAll(io.LimitReader(res.Body, copyCacheBytes+1))
					if len(obj.body) > copyCacheBytes {
						obj.body, err = nil, errCopyObjectTooLarge
					}
				}
			}
			res.Body.Close()
		}
		if ctx.Err() != nil {
			err = context.Canceled
		}
		obj.err = err
		now := time.Now()
		ttl := copyPlaylistTTL
		if segment && err == nil && (obj.response.StatusCode == http.StatusOK || obj.response.StatusCode == http.StatusPartialContent) {
			ttl = copySegmentTTL
		}
		input.mu.Lock()
		input.pruneLocked(now, len(obj.body))
		obj.expires = now.Add(ttl)
		if errors.Is(err, context.Canceled) {
			delete(input.objects, key)
		} else {
			input.cacheBytes += len(obj.body)
		}
		close(obj.done)
		input.mu.Unlock()
		return obj.result()
	}
}

// The zero expiry marks an in-flight fetch, which is retained for joiners.
func (input *sharedCopyInput) pruneLocked(now time.Time, incoming int) {
	var oldestKey copyObjectKey
	for {
		var oldest time.Time
		for key, obj := range input.objects {
			if obj.expires.IsZero() {
				continue
			}
			if !now.Before(obj.expires) {
				delete(input.objects, key)
				input.cacheBytes -= len(obj.body)
			} else if oldest.IsZero() || obj.expires.Before(oldest) {
				oldestKey, oldest = key, obj.expires
			}
		}
		if oldest.IsZero() || (len(input.objects) <= copyCacheItems && input.cacheBytes+incoming <= copyCacheBytes) {
			return
		}
		input.cacheBytes -= len(input.objects[oldestKey].body)
		delete(input.objects, oldestKey)
	}
}

func (o *copyObject) result() (*http.Response, error) {
	if o.err != nil {
		return nil, o.err
	}
	res := o.response
	res.Header = res.Header.Clone()
	res.Body = io.NopCloser(bytes.NewReader(o.body))
	return &res, nil
}
