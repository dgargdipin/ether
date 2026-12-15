package extras

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/httprange"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// liveTrailer stores an append-only fragmented MP4 on disk. Every reader has
// its own offset, so backpressure and late joins never stall the mux.
type liveTrailer struct {
	mu       sync.Mutex
	changed  chan struct{}
	first    chan struct{}
	file     *os.File
	size     int64
	uncached bool // set before closing the fill's done channel
	tempPath string
}

func (l *liveTrailer) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	if l.tempPath != "" {
		_ = os.Remove(l.tempPath)
		l.tempPath = ""
	}
}

func (l *liveTrailer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.file.Write(p)
	if l.size == 0 && n > 0 {
		close(l.first)
	}
	l.size += int64(n)
	close(l.changed)
	l.changed = make(chan struct{})
	return n, err
}

type liveTrailerReader struct {
	ctx     context.Context
	cancel  context.CancelFunc
	fill    *trailerFill
	release func()
	close   sync.Once
	offset  int64
}

func (r *liveTrailerReader) Close() error {
	r.close.Do(func() {
		r.cancel()
		r.release()
	})
	return nil
}

func (r *liveTrailerReader) Read(p []byte) (int, error) {
	l := r.fill.live
	for {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		l.mu.Lock()
		if r.offset < l.size && l.file != nil {
			n, err := l.file.ReadAt(p, r.offset)
			r.offset += int64(n)
			l.mu.Unlock()
			if n > 0 && errors.Is(err, io.EOF) {
				err = nil
			}
			return n, err
		}
		changed := l.changed
		// Check completion while holding the spool lock so a final write
		// cannot slip between checking the size and observing completion.
		select {
		case <-r.fill.done:
			l.mu.Unlock()
			if r.fill.err != nil && !l.uncached {
				return 0, r.fill.err
			}
			return 0, io.EOF
		default:
			l.mu.Unlock()
		}
		select {
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		case <-changed:
		case <-r.fill.done:
		}
	}
}

// CanStreamExtra reports whether a command-resolved extra can use live
// playback. It does not start resolution, muxing or a cache lookup.
func (s *Service) CanStreamExtra(e Extra) bool {
	cfg := s.cfg()
	return cfg.Enabled && cfg.TrailerCacheMaxBytes >= 0 && s.cacheDir != "" && e.Source == SourceCommand
}

// OpenExtraStream returns a completed file or, when allowed, a growing
// fragmented MP4. A completed file is required for arbitrary byte ranges.
func (s *Service) OpenExtraStream(ctx context.Context, e Extra, progressive bool) (*os.File, io.ReadCloser, error) {
	if !s.CanStreamExtra(e) {
		return nil, nil, ErrCacheUnsupported
	}
	f, release, err := s.joinTrailerFill(ctx, e, true, true)
	if err != nil {
		return nil, nil, err
	}
	if progressive && f.live != nil {
		select {
		case <-f.done:
			// Prefer the finished file when it was published to the cache.
		case <-ctx.Done():
			release()
			return nil, nil, ctx.Err()
		case <-f.live.first:
			readCtx, cancel := context.WithCancel(ctx)
			return nil, &liveTrailerReader{ctx: readCtx, cancel: cancel, fill: f, release: release}, nil
		}
	}
	cached, err := f.wait(ctx)
	if f.live != nil && errors.Is(err, ErrCacheTooLarge) && f.live.uncached {
		return nil, &trailerSpool{SectionReader: io.NewSectionReader(f.live.file, 0, f.live.size), release: release}, nil
	}
	defer release()
	if err != nil {
		return nil, nil, err
	}
	file, err := s.OpenCachedTrailer(cached)
	return file, nil, err
}

type trailerSpool struct {
	*io.SectionReader
	release func()
	close   sync.Once
}

func (s *trailerSpool) Close() error {
	s.close.Do(s.release)
	return nil
}

func (s *Service) muxLiveExtra(ctx context.Context, r Resolved, live *liveTrailer, target string, limit int64) error {
	f, err := os.CreateTemp(s.cacheDir, "live-*.part")
	if err != nil {
		return err
	}
	live.mu.Lock()
	live.file, live.tempPath = f, f.Name()
	live.mu.Unlock()
	published := false
	defer func() {
		if !published {
			live.close()
		}
	}()
	if err := s.runTrailerMux(ctx, r, live); err != nil {
		return err
	}
	if err := validateStagedMP4(f.Name(), live.size); err != nil {
		return err
	}
	if live.size > limit {
		// Explicit playback readers can finish from the temporary spool.
		// Cache waiters still receive a size rejection and no MP4 is published.
		live.uncached = true
		published = true
		return ErrCacheTooLarge
	}
	// Close before renaming for Windows. Readers are serialized across the
	// rename and continue from the same offsets on the immutable file.
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	live.mu.Lock()
	defer live.mu.Unlock()
	if err := f.Close(); err != nil {
		return err
	}
	live.file = nil
	if err := publishTrailerLocked(f.Name(), target, live.size); err != nil {
		return err
	}
	live.tempPath = ""
	live.file, err = os.Open(target)
	published = err == nil
	return err
}

// runTrailerMux remuxes the split source into a fragmented MP4.
func (s *Service) runTrailerMux(ctx context.Context, r Resolved, output io.Writer) error {
	ff := "ffmpeg"
	if s.themeFFmpeg != nil {
		ff = s.themeFFmpeg()
	}
	if ff == "" {
		return errors.New("extra muxer unavailable")
	}
	videoProxy, videoManaged, _, err := extrasProxyFor(r.URL)
	if err != nil {
		return err
	}
	audioProxy, audioManaged, _, err := extrasProxyFor(r.AudioURL)
	if err != nil {
		return err
	}
	urls := []string{r.URL, r.AudioURL}
	proxies := []*url.URL{videoProxy, audioProxy}
	headers := r.Headers
	if needsLiveRelay(videoProxy) || needsLiveRelay(audioProxy) {
		var stop func()
		urls, stop, err = s.liveInputRelay(ctx, urls, headers)
		if err != nil {
			return err
		}
		defer stop()
		proxies, headers = nil, nil
		videoManaged = true
	}
	// Keep the remux on self-contained media inputs. A remote playlist
	// could otherwise direct FFmpeg outside the configured egress relay.
	inputs, err := muxInputArgs(urls, headers, proxies, "mov,matroska,webm")
	if err != nil {
		return err
	}
	args := append([]string{"-nostdin", "-v", "error", "-xerror", "-abort_on", "empty_output+empty_output_stream", "-threads", "1"}, inputs...)
	args = append(args, "-map", "0:v:0", "-map", "1:a:0", "-c", "copy",
		"-movflags", "+frag_keyframe+empty_moov+default_base_moof", "-frag_duration", "1000000",
		"-flush_packets", "1", "-f", "mp4", "pipe:1")
	proc := mediaproc.CommandContext(ctx, trailerTransferTimeout, ff, args...)
	proc.Env = subprocessEnv(nil, nil, videoManaged || audioManaged, nil, false)
	proc.Stdout = output
	proc.Stderr = &cappedBuffer{max: maxResolverStderr}
	if err := proc.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return scrubProxyErr(fmt.Errorf("live extra mux failed: %w", err), videoProxy, audioProxy)
	}
	return ctx.Err()
}

func (s *Service) serveDirectSplit(w http.ResponseWriter, r *http.Request, source Resolved) error {
	if httprange.Classify(r.Header).CanStream(r.Method) {
		rc := http.NewResponseController(w)
		defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
		output := &directTrailerOutput{w: w, rc: rc}
		err := s.runTrailerMux(r.Context(), source, output)
		if err != nil && output.started {
			panic(http.ErrAbortHandler)
		}
		return err
	}
	// A seek or HEAD needs a complete representation. Keep its spool local
	// to this request so fallback never rejoins the failed cache fill.
	f, err := os.CreateTemp("", "ether-trailer-*.mp4")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := s.runTrailerMux(r.Context(), source, f); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "private, no-store, no-transform")
	http.ServeContent(w, r, "extra.mp4", time.Time{}, f)
	return nil
}

type directTrailerOutput struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	started bool
}

func (o *directTrailerOutput) Write(p []byte) (int, error) {
	if !o.started {
		o.started = true
		o.w.Header().Set("Content-Type", "video/mp4")
		o.w.Header().Set("Accept-Ranges", "none")
		o.w.Header().Set("Cache-Control", "private, no-store, no-transform")
	}
	_ = o.rc.SetWriteDeadline(time.Now().Add(15 * time.Second))
	n, err := o.w.Write(p)
	if err == nil {
		err = o.rc.Flush()
		if errors.Is(err, http.ErrNotSupported) {
			err = nil
		}
	}
	return n, err
}

func needsLiveRelay(proxy *url.URL) bool {
	return proxy != nil && proxy.Scheme != "http"
}

// FFmpeg cannot honor the TLS and SOCKS proxy schemes supported by Ether.
// Relay those reads through the same egress client as the durable downloader.
func (s *Service) liveInputRelay(ctx context.Context, inputs []string, headers map[string]string) ([]string, func(), error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	mux := http.NewServeMux()
	client := s.httpClient(trailerTransferTimeout)
	local := make([]string, 0, len(inputs))
	for _, input := range inputs {
		path := "/" + rand.Text()
		local = append(local, "http://"+listener.Addr().String()+path)
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			req, err := http.NewRequestWithContext(r.Context(), r.Method, input, nil)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			for name, value := range headers {
				req.Header.Set(name, value)
			}
			req.Header.Set("Accept-Encoding", "identity")
			if value := r.Header.Get("Range"); value != "" {
				req.Header.Set("Range", value)
			}
			resp, err := client.Do(req)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			for _, name := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges"} {
				if value := resp.Header.Get(name); value != "" {
					w.Header().Set(name, value)
				}
			}
			w.WriteHeader(resp.StatusCode)
			if _, err := io.Copy(w, resp.Body); err != nil {
				panic(http.ErrAbortHandler)
			}
		})
	}
	server := &http.Server{
		Handler: mux, ReadHeaderTimeout: 5 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(listener)
	}()
	return local, func() {
		_ = server.Close()
		<-done
	}, nil
}
