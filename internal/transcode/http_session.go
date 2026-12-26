package transcode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	audioSpoolMaxDuration = 30 * time.Minute
	audioSpoolMaxBytes    = 64 << 20
)

type audioSpool struct {
	mu       sync.Mutex
	cond     *sync.Cond
	path     string
	written  int64
	done     bool
	err      error
	overflow bool
	proc     Process
	reader   *io.PipeReader
}

func (sp *audioSpool) stop() {
	sp.mu.Lock()
	proc := sp.proc
	sp.mu.Unlock()
	if proc != nil {
		// Cmd.Wait can be waiting for the stdout copier to finish.
		_ = sp.reader.CloseWithError(context.Canceled)
		proc.Stop()
	}
}

// httpSession is one protocol=http conversion: ffmpeg writes streamable
// video or audio in the negotiated container to stdout.
type httpSession struct {
	m    *Manager
	hw   *hardwareState
	id   string
	dir  string
	req  core.HLSRequest
	life *encoderLifetime
	log  *slog.Logger

	vaapiToneLogged     sync.Once
	mu                  sync.Mutex
	proc                Process
	pipe                *io.PipeReader
	pipePlayback        context.Context // current request after it has written media
	spool               *audioSpool
	mux                 *progressiveMux
	muxes               map[*progressiveMux]struct{}
	requestSeq          uint64
	closed              bool
	softwareDecode      bool
	gpuFailover         hardwareFailover
	forceCPU            bool
	softwareToneMapOnly bool
	delivered           atomic.Bool
	deliveredEncoder    atomic.Pointer[core.EncoderStatus]
	lastAccess          time.Time
	lastMediaAccess     time.Time
}

var _ core.HTTPSession = (*httpSession)(nil)
var _ core.OwnedEncoderSession = (*httpSession)(nil)
var _ core.MediaAccessTracker = (*httpSession)(nil)

func (s *httpSession) hardware() *hardwareState {
	if s != nil && s.hw != nil {
		return s.hw
	}
	if s != nil && s.m != nil {
		return s.m.hardware()
	}
	return emptyHardwareState
}

func (m *Manager) startHTTPWithHW(ctx context.Context, req core.HLSRequest, life *encoderLifetime, hw *hardwareState) (core.HLSSession, error) {
	id := req.SessionID
	if id == "" {
		id = randomHex(12)
		req.SessionID = id
	}
	if req.InputLease != nil {
		if err := life.installInput(req.InputLease); err != nil {
			return nil, err
		}
	}
	if err := m.claimEncoderID(ctx, id, life); err != nil {
		return nil, err
	}
	encoding := req.Info.Video() != nil && !req.Decision.VideoCopy
	if err := m.admitStartEncoding(ctx, req, life, encoding); err != nil {
		return nil, err
	}
	// Attach uses dir for cleanup and any staged external sidecars.
	dir := filepath.Join(m.tempDir, "http-"+unsafeID.ReplaceAllString(id, "_")+"-"+randomHex(4))
	stub := &Session{
		hw:              hw,
		id:              id,
		proto:           core.ProtocolHTTP,
		m:               m,
		dir:             dir,
		log:             m.log.With("session", id, "protocol", core.ProtocolHTTP),
		created:         time.Now(),
		encoder:         life,
		sessionInput:    sessionInput{liveInput: req.LiveInput, noVideoTranscode: req.NoVideoTranscode},
		sessionDelivery: sessionDelivery{changed: make(chan struct{})},
	}
	if !life.attach(stub) {
		return nil, errors.New("transcode: session closed")
	}
	req.Info = m.stageExternalSubtitle(dir, req.Info, req.ReleaseID, req.Decision)
	h := &httpSession{
		m:    m,
		hw:   hw,
		id:   id,
		dir:  dir,
		req:  req,
		life: life,

		log:        stub.log,
		lastAccess: m.now(),
	}
	// This ticket retains responsibility for HTTP registry/pipe detachment even
	// when Start is canceled before the lazy HTTP session is returned.
	detach, err := life.reserve(1)
	if err != nil {
		return nil, err
	}
	go func() {
		<-life.cancel
		h.detachOwnedHTTP()
		detach[0].finish()
	}()
	life.mu.Lock()
	defer life.mu.Unlock()
	m.mu.Lock()
	if m.closed || ctx.Err() != nil || life.sealed {
		m.mu.Unlock()
		return nil, errors.New("transcode: manager closed or start canceled")
	}
	if m.httpSessions == nil {
		m.httpSessions = map[string]*httpSession{}
	}
	m.httpSessions[id] = h
	m.mu.Unlock()
	h.log.Info("http session starting", "kind", req.Decision.Kind, "offset", req.StartOffset)
	return h, nil
}

func (s *httpSession) ID() string { return s.id }

func (s *httpSession) ServePlaylist(w http.ResponseWriter, r *http.Request) {
	http.Error(w, "not a playlist", http.StatusNotFound)
}

func (s *httpSession) ServeSegment(w http.ResponseWriter, r *http.Request, n int) {
	http.Error(w, "not a segment", http.StatusNotFound)
}

func (s *httpSession) SwapInput(ctx context.Context, inputURL string, info core.MediaInfo, at time.Duration) error {
	s.mu.Lock()
	decision := s.req.Decision
	s.mu.Unlock()
	info = s.m.stageExternalSubtitle(s.dir, info, "", decision)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("transcode: session closed")
	}
	s.requestSeq++
	if s.pipe != nil {
		_ = s.pipe.CloseWithError(errors.New("transcode: input changed"))
		s.pipe = nil
	}
	if s.spool != nil {
		s.spool.stop()
		_ = os.Remove(s.spool.path)
		s.spool = nil
	}
	s.closeProgressiveMuxesLocked()
	if s.req.InputURL != inputURL {
		s.req.ReleaseID = core.ReplacementRelease(ctx)
	}
	s.req.InputURL = inputURL
	s.req.Info = info
	s.req.StartOffset = at
	if s.proc != nil {
		s.proc.Stop()
		s.proc = nil
	}
	return nil
}

func (s *httpSession) LastAccess() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAccess
}

func (s *httpSession) LastMediaAccess() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastMediaAccess
}

func (s *httpSession) Touch() {
	s.mu.Lock()
	s.lastAccess = s.m.now()
	s.mu.Unlock()
}

// PlaybackState keeps progressive output live when an authenticated client
// polls while paused without an open response body.
func (s *httpSession) PlaybackState(state string) {
	if state == "paused" || state == "playing" {
		s.Touch()
	}
}

func (s *httpSession) touchMediaAccess() {
	now := s.m.now()
	s.mu.Lock()
	s.lastAccess = now
	s.lastMediaAccess = now
	s.mu.Unlock()
}

func (s *httpSession) Closed() bool {
	s.mu.Lock()
	closed, life := s.closed, s.life
	s.mu.Unlock()
	return closed || (life != nil && life.isSealed())
}

func (s *httpSession) busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busyLocked()
}

func (s *httpSession) busyLocked() bool {
	for p := range s.muxes {
		p.mu.Lock()
		active := len(p.readers) > 0
		p.mu.Unlock()
		if active {
			return true
		}
	}
	return s.proc != nil
}

// rangeStartsAfterZero reports whether a Range header asks for bytes
// after the start of the body (including suffix ranges). Unparsable
// headers are ignored, as HTTP allows.
func rangeStartsAfterZero(rng string) bool {
	spec, ok := strings.CutPrefix(strings.TrimSpace(rng), "bytes=")
	if !ok {
		return false
	}
	first, _, _ := strings.Cut(spec, ",")
	start, _, ok := strings.Cut(strings.TrimSpace(first), "-")
	if !ok {
		return false
	}
	if start == "" {
		return true // suffix range: the last N bytes of a stream with no end yet
	}
	n, err := strconv.ParseInt(start, 10, 64)
	return err == nil && n > 0
}

// rangeNeedsFullSpool reports whether a Range request requires the complete
// spooled file before responding: a nonzero start offset (seek or suffix
// range) or an explicit end byte (such as Safari/AVPlayer's bytes=0-1 probe).
// Open-ended bytes=0- requests from browsers stream progressively as soon as
// initial bytes are available instead of blocking on full track transcode.
func rangeNeedsFullSpool(rng string) bool {
	if rng == "" {
		return false
	}
	if rangeStartsAfterZero(rng) {
		return true
	}
	spec, ok := strings.CutPrefix(strings.TrimSpace(rng), "bytes=")
	if !ok {
		return false
	}
	first, _, _ := strings.Cut(spec, ",")
	_, end, ok := strings.Cut(strings.TrimSpace(first), "-")
	return ok && strings.TrimSpace(end) != ""
}

func httpContentType(info core.MediaInfo, decision core.Decision) string {
	audioOnly := info.Video() == nil
	if !audioOnly {
		switch decision.Container {
		case ContainerFMP4:
			return "video/mp4"
		case ContainerMPEGTS:
			return "video/mp2t"
		default:
			return "video/x-matroska"
		}
	}
	switch normalizeHTTPAudioContainer(decision.Container) {
	case "mp3":
		return "audio/mpeg"
	case "aac":
		return "audio/aac"
	case "mp4":
		return "audio/mp4"
	case "ogg", "opus":
		return "audio/ogg"
	case "webm":
		return "audio/webm"
	case "flac":
		return "audio/flac"
	case "wav":
		return "audio/wav"
	case ContainerMPEGTS:
		return "video/mp2t"
	default:
		return "audio/x-matroska"
	}
}

func (s *httpSession) isSpoolableAudioLocked() bool {
	if s.req.LiveInput || s.req.Info.Video() != nil || s.req.StartOffset > 0 {
		return false
	}
	return s.req.Info.Duration <= audioSpoolMaxDuration && !audioOutputExceedsSpoolCap(s.req.Info, s.req.Decision)
}

// Use known rates and the encoder's configured rates to bypass oversized
// spools. Variable-rate output can still cross the cap at runtime.
func audioOutputExceedsSpoolCap(info core.MediaInfo, decision core.Decision) bool {
	audio := findStream(info, decision.AudioStream, "audio")
	if audio == nil {
		return false
	}
	var bitsPerSecond float64
	if decision.AudioCopy {
		bitsPerSecond = float64(audio.BitrateKbps) * 1000
	} else {
		switch decision.AudioCodec {
		case "pcm_s16le", "pcm_s24le", "pcm_f32le":
			bits := map[string]int{"pcm_s16le": 16, "pcm_s24le": 24, "pcm_f32le": 32}
			bitsPerSecond = float64(decisionAudioRate(decision)) * float64(decisionAudioChannels(decision, audio)) * float64(bits[decision.AudioCodec])
		case "flac", "alac":
			// Lossless encoding has no predictable output rate.
		default:
			bitsPerSecond = float64(decisionAudioKbps(info, decision)) * 1000
		}
	}
	return info.Duration.Seconds()*bitsPerSecond/8 >= audioSpoolMaxBytes
}

func writeHTTPHeaders(w http.ResponseWriter, contentType string) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Accept-Ranges", "none")
	h.Set("Cache-Control", "no-store")
	h.Set("Connection", "close")
	w.WriteHeader(http.StatusOK)
}

func (s *httpSession) ensureAudioSpoolLocked() (*audioSpool, error) {
	if s.spool != nil {
		return s.spool, nil
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(s.dir, "audio-*.stream")
	if err != nil {
		return nil, err
	}
	scopeHeaders, err := encoderScopeHeaders(s.req.InputLease, s.req.InputURL)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, err
	}
	spec := runSpec{
		InputHeaders:      s.req.InputHeaders,
		InputScopeHeaders: scopeHeaders,
		Input:             s.req.InputURL,
		Info:              s.req.Info,
		Decision:          s.req.Decision,
		Start:             s.req.StartOffset,
		Accel:             core.HWAccel{Name: AccelNone},
		Features:          s.hardware().feat,
		Protocol:          core.ProtocolHTTP,
		InputTimeout:      s.m.opts.stallTimeout,
	}
	pr, pw := io.Pipe()
	stderr := newTailBuffer(40)
	cmd := Command{
		Path:       s.hardware().ffmpeg,
		Args:       buildArgs(spec),
		Stdout:     pw,
		Stderr:     &lineWriter{fn: stderr.add},
		Background: !s.req.LiveInput,
	}
	work, err := s.life.runWork(false)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		_ = pw.Close()
		_ = pr.Close()
		return nil, err
	}
	proc, err := s.m.runner.Start(cmd)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		_ = pw.Close()
		_ = pr.Close()
		if proc != nil {
			proc.Stop()
		}
		for _, item := range work {
			item.finish()
		}
		return nil, err
	}
	s.life.fenceProcess(proc, work[2])
	s.life.markStarted()
	sp := &audioSpool{path: f.Name(), proc: proc, reader: pr}
	sp.cond = sync.NewCond(&sp.mu)
	s.spool = sp
	go func() {
		<-proc.Done()
		_ = pw.Close()
		work[0].finish()
	}()
	go func() {
		defer work[1].finish()
		defer f.Close()
		defer pr.Close()
		buf := make([]byte, 32*1024)
		var copyErr error
		var written int64
		overflow := false
		for {
			n, rerr := pr.Read(buf)
			if n > 0 {
				if written+int64(n) > audioSpoolMaxBytes {
					overflow = true
					sp.stop()
					break
				}
				if _, werr := f.Write(buf[:n]); werr != nil {
					copyErr = werr
					sp.stop()
					break
				}
				written += int64(n)
				sp.mu.Lock()
				sp.written = written
				sp.cond.Broadcast()
				sp.mu.Unlock()
			}
			if rerr != nil {
				if !errors.Is(rerr, io.EOF) {
					copyErr = rerr
				}
				break
			}
		}
		<-proc.Done()
		if copyErr == nil && !overflow {
			copyErr = proc.Err()
		}
		if copyErr != nil || (!overflow && written == 0) {
			// Serialize detaching the failed spool with opening it for a
			// request. Existing readers keep their own handles and see the error.
			s.mu.Lock()
			_ = f.Close()
			_ = os.Remove(sp.path)
			if s.spool == sp {
				s.spool = nil
			}
			s.mu.Unlock()
		}
		sp.mu.Lock()
		sp.err = copyErr
		sp.overflow = overflow
		sp.done = true
		sp.proc = nil
		sp.cond.Broadcast()
		sp.mu.Unlock()
	}()
	return sp, nil
}

func (s *httpSession) serveAudioSpool(w http.ResponseWriter, r *http.Request) bool {
	s.mu.Lock()
	if s.closed || s.life.isSealed() {
		s.mu.Unlock()
		http.Error(w, "session closed", http.StatusGone)
		return true
	}
	if !s.isSpoolableAudioLocked() {
		s.mu.Unlock()
		return false
	}
	s.lastAccess = s.m.now()
	contentType := httpContentType(s.req.Info, s.req.Decision)
	sp, err := s.ensureAudioSpoolLocked()
	if err != nil {
		s.mu.Unlock()
		return false
	}
	f, err := openMuxOutput(sp.path)
	s.mu.Unlock()
	if err != nil {
		http.Error(w, "transcode failed", http.StatusBadGateway)
		return true
	}
	defer f.Close()
	stopWake := context.AfterFunc(r.Context(), func() {
		sp.mu.Lock()
		sp.cond.Broadcast()
		sp.mu.Unlock()
	})
	defer stopWake()

	needFull := rangeNeedsFullSpool(r.Header.Get("Range")) || r.Method == http.MethodHead
	sp.mu.Lock()
	completeAtRequest := sp.done
	if needFull {
		for !sp.done && r.Context().Err() == nil {
			sp.cond.Wait()
		}
	} else {
		for !sp.done && sp.written == 0 && r.Context().Err() == nil {
			sp.cond.Wait()
		}
	}
	done, written, overflow, spoolErr := sp.done, sp.written, sp.overflow, sp.err
	sp.mu.Unlock()

	if r.Context().Err() != nil {
		return true
	}
	if overflow {
		return false
	}
	if done && (spoolErr != nil || written == 0) {
		http.Error(w, "transcode failed", http.StatusBadGateway)
		return true
	}
	core.SetMediaPaced(w, !completeAtRequest)
	if done {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Accept-Ranges", "bytes")
		cw := &countingWriter{ResponseWriter: w}
		http.ServeContent(cw, r, "", time.Time{}, f)
		if core.PlaybackMediaDelivered(r.Method, true, cw.status, cw.bytes) {
			s.delivered.Store(true)
			s.touchMediaAccess()
		}
		return true
	}
	// Stream bytes as they arrive for an open-ended GET.
	writeHTTPHeaders(w, contentType)
	fw := &httpWriteTracker{writer: flushWriter{ResponseWriter: w, s: s, timeout: s.m.opts.httpWriteTimeout, method: r.Method, status: http.StatusOK}}
	var off int64
	buf := make([]byte, 32*1024)
	for {
		sp.mu.Lock()
		for off >= sp.written && !sp.done && r.Context().Err() == nil {
			sp.cond.Wait()
		}
		avail, finished, ov, spoolErr := sp.written, sp.done, sp.overflow, sp.err
		sp.mu.Unlock()
		if r.Context().Err() != nil {
			return true
		}
		if ov || spoolErr != nil {
			panic(http.ErrAbortHandler)
		}
		for off < avail {
			n, rerr := f.ReadAt(buf, off)
			if n > 0 {
				if _, werr := fw.Write(buf[:n]); werr != nil {
					return true
				}
				off += int64(n)
			}
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				return true
			}
			if n == 0 {
				break
			}
		}
		if finished && off >= avail {
			return true
		}
	}
}

func (s *httpSession) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Each path records pacing after its own request snapshot, where it
	// writes its headers.
	if s.serveAudioSpool(w, r) || s.serveProgressiveMux(w, r) {
		return
	}
	s.mu.Lock()
	if s.closed || s.life.isSealed() {
		s.mu.Unlock()
		http.Error(w, "session closed", http.StatusGone)
		return
	}
	s.lastAccess = s.m.now()
	// A nonzero range needs the existing mux's bytes. A fresh encoder emits
	// a new header and would also interrupt the original connection (#650).
	if rng := r.Header.Get("Range"); rng != "" && (s.forceCPU || rangeStartsAfterZero(rng)) {
		start, _, valid := progressiveRange(rng)
		playing := s.pipe != nil && s.pipePlayback != nil && s.pipePlayback.Err() == nil
		s.mu.Unlock()
		if r.Method == http.MethodGet && valid && start > 0 && playing {
			w.Header().Set("X-Ether-Media-Error", "range_while_streaming")
		}
		s.log.Warn("progressive byte range unavailable", "offset", start)
		http.Error(w, "progressive transcode does not support byte ranges", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if r.Method == http.MethodHead {
		contentType := httpContentType(s.req.Info, s.req.Decision)
		s.mu.Unlock()
		core.SetMediaPaced(w, false)
		writeHTTPHeaders(w, contentType)
		return
	}
	s.requestSeq++
	seq := s.requestSeq
	if s.pipe != nil {
		_ = s.pipe.CloseWithError(errors.New("transcode: superseded request"))
		s.pipe = nil
		s.pipePlayback = nil
	}
	if s.proc != nil {
		s.proc.Stop()
		s.proc = nil
	}
	probe := runSpec{LiveInput: s.req.LiveInput, CopyTimestamps: s.req.CopyTimestamps, InputHeaders: s.req.InputHeaders, Input: s.req.InputURL, Info: s.req.Info, Decision: s.req.Decision, Start: s.req.StartOffset, Protocol: core.ProtocolHTTP, Features: s.hardware().feat}
	lease := s.req.InputLease
	source := s.req.ReleaseID
	s.mu.Unlock()
	root := s.hardware()
	if probe.embeddedTextBurn() != nil {
		work, err := s.life.reserve(1)
		if err == nil {
			func() {
				defer work[0].finish()
				preloadCtx, cancel := cancelOnStop(r.Context(), s.life.cancel)
				defer cancel()
				probe.InputScopeHeaders, err = encoderScopeHeaders(lease, probe.Input)
				if err == nil {
					err = s.m.prepareTextBurn(preloadCtx, &probe, root.ffmpeg, s.dir, source, s.m.opts.stallTimeout, lease)
				}
			}()
		}
		if err != nil {
			s.log.Warn("http subtitles", "err", redactScopedCommandError(err, probe))
			http.Error(w, "transcode failed", http.StatusServiceUnavailable)
			return
		}
	}
	if needsCopyKeyframe(probe) {
		if scope, err := encoderScopeHeaders(lease, probe.Input); err == nil {
			probe.InputScopeHeaders = scope
			probe.SeekFrom, probe.HasSeekFrom = s.m.copyKeyframeBeforeFor(r.Context(), root.ffprobe, probe)
		}
	}
	silenceAudio := false
	busy := make(map[hardwareRoute]bool)
	for attempt := 0; attempt < len(root.alternatives)+3; attempt++ {
		s.mu.Lock()
		if s.closed || s.life.isSealed() || s.requestSeq != seq || r.Context().Err() != nil {
			s.mu.Unlock()
			return
		}
		hw := root
		accel := hw.hw
		if s.forceCPU {
			accel = core.HWAccel{Name: AccelNone}
		}
		spec := runSpec{SoftwareDecode: s.softwareDecode, SilenceAudio: silenceAudio, LiveInput: s.req.LiveInput, CopyTimestamps: s.req.CopyTimestamps, InputHeaders: s.req.InputHeaders, Input: s.req.InputURL, Info: s.req.Info, Decision: s.req.Decision, Start: s.req.StartOffset, Accel: accel, Features: hw.feat, Protocol: core.ProtocolHTTP, InputTimeout: s.m.opts.stallTimeout}
		spec.TextBurnPath, spec.TextBurnFonts, spec.SubtitleDir = probe.TextBurnPath, probe.TextBurnFonts, s.dir
		spec.Features.softwareToneMapOnly = s.softwareToneMapOnly
		scopeHeaders, err := encoderScopeHeaders(s.req.InputLease, s.req.InputURL)
		if err != nil {
			s.mu.Unlock()
			http.Error(w, "input authority unavailable", http.StatusServiceUnavailable)
			return
		}
		spec.InputScopeHeaders = scopeHeaders
		if probe.HasSeekFrom && spec.Input == probe.Input && spec.Start == probe.Start {
			spec.SeekFrom, spec.HasSeekFrom = probe.SeekFrom, true
		}
		if !s.forceCPU {
			failed := maps.Clone(busy)
			maps.Copy(failed, s.gpuFailover.failed)
			hw, spec = s.m.selectRunHardware(root, spec, failed, s.id, func(spec *runSpec, st *hardwareState) {
				spec.Features.softwareToneMapOnly = s.softwareToneMapOnly
				s.m.guardDecode(spec, s.req.ReleaseID)
			})
			if spec.Accel.Name == AccelNone && s.gpuFailover.softwareToneOnly {
				spec.Features.softwareToneMapOnly = true
			}
		}
		if s.m.opts.hardwareOnly && spec.Decision.EncodesVideo(spec.Info) {
			if _, hwEnc := spec.videoEncoder(); !hwEnc {
				s.mu.Unlock()
				http.Error(w, "hardware video encoder required", http.StatusServiceUnavailable)
				return
			}
		}
		finishTone := s.m.admitVAAPIToneFor(hw, &spec, s.id)
		if spec.vaapiToneDecision != nil && spec.vaapiToneDecision.Route == "unavailable" {
			s.mu.Unlock()
			s.m.recordVAAPIToneFor(hw, spec.vaapiToneDecision, s.log, &s.vaapiToneLogged)
			http.Error(w, "transcode failed", http.StatusServiceUnavailable)
			return
		}
		pr, pw := io.Pipe()
		stderr := newTailBuffer(40)
		corruption := newDecodeCorruption()
		var hwDecode bool
		var args []string
		var hardwareInit hardwareInitCheck
		start := func(spec runSpec) (Process, error) {
			if err := graphFailure(spec); err != nil {
				return nil, err
			}
			args = buildArgs(spec)
			hwDecode = hasHardwareDecode(args)
			hardwareInit = hardwareInitCheckFor(args)
			hardwareInit.device = hardwareInit.device || spec.usesHardwarePipeline()
			initCheck := hardwareInit
			stderrLines := &lineWriter{fn: func(line string) {
				stderr.add(line)
				if hwDecode {
					corruption.observe(redactRTXLine(line, spec.Input, spec.commandHeaders()))
				}
			}}
			cmd := Command{Path: hw.ffmpeg, Args: args, Stdout: pw, Stderr: spec.Features.vaapiVulkan.watch(args, stderrLines)}
			// Progressive encodes use normal priority. The output pipe
			// backpressures them when the client has enough media.
			cmd.hardwareLoad, cmd.hardwareDevice, cmd.hardwareTry = spec.hardwareLoad(), spec.Accel.Device, true
			cmd.hardwareOwner = hardwareOwner{s.m, s.id}
			cmd.hardwareRejectedParameters = func() bool {
				stderrLines.Flush()
				diagnostics := stderr.String()
				return initCheck.vaapiMapFailed(diagnostics) || skipHardwareCooldown(spec, diagnostics)
			}
			cmd.Background = !spec.LiveInput && !spec.Decision.EncodesVideo(spec.Info)
			return startHardwareCommand(r.Context(), s.m.runner, cmd)
		}
		encoding := s.req.Info.Video() != nil && !s.req.Decision.VideoCopy
		work, err := s.life.runWork(encoding)
		if err != nil {
			if finishTone != nil {
				finishTone(nil)
			}
			s.mu.Unlock()
			_ = pw.Close()
			_ = pr.Close()
			http.Error(w, "transcode failed", http.StatusServiceUnavailable)
			return
		}
		proc, err := start(spec)
		if errors.Is(err, errVAAPIUHDDecodeBusy) {
			s.log.Info("Using software decode while the UHD decoder is busy")
			spec.SoftwareDecode = true
			proc, err = start(spec)
		}
		if finishTone != nil {
			finishTone(proc)
		}
		if err != nil {
			busySoftware := errors.Is(err, errSoftwareEncoderBusy)
			retry := !busySoftware && spec.usesHardwarePipeline() && r.Context().Err() == nil
			if retry {
				if errors.Is(err, errHardwareCapacity) {
					busy[routeFor(spec.Accel)] = true
				} else {
					s.gpuFailover.rejectFor(s.m, spec.Accel, "graphics processor could not start")
				}
			}
			s.mu.Unlock()
			if proc != nil {
				proc.Stop()
			}
			for _, workItem := range work {
				workItem.finish()
			}
			_ = pw.Close()
			_ = pr.Close()
			if retry {
				continue
			}
			s.log.Warn("http ffmpeg start", "err", err)
			if busySoftware {
				status, message, retryAfter := mediaStartErrorResponse(err)
				writeMediaStartResponse(w, status, message, retryAfter)
				return
			}
			http.Error(w, "transcode failed", http.StatusInternalServerError)
			return
		}
		s.m.recordVAAPIToneFor(hw, spec.vaapiToneDecision, s.log, &s.vaapiToneLogged)
		encoder := "copy"
		if spec.Decision.EncodesVideo(spec.Info) {
			encoder, _ = spec.videoEncoder()
			s.gpuFailover.logSoftwareRun(s.log, spec, encoder)
			logVAAPIHDRRun(s.log, spec, encoder, args)
			s.gpuFailover.emit(s.m, s.id, root.hw, spec.Accel, encoder)
		}
		s.log.Info("ffmpeg started", "at", spec.Start, "kind", spec.Decision.Kind,
			"videoCopy", spec.Decision.VideoCopy, "audioCopy", spec.Decision.AudioCopy, "hw", spec.usesHardwarePipeline(), "accel", spec.Accel.Name,
			"softwareDecode", encoding && !hwDecode, "encoder", encoder)
		s.life.fenceProcess(proc, work[2])
		s.proc = proc
		s.pipe = pr
		s.pipePlayback = nil
		s.life.markStarted()
		s.life.encoding.Store(encoding)
		if spec.softwareEncodeReason == "" {
			switch {
			case s.forceCPU || len(s.gpuFailover.failed) > 0:
				spec.softwareEncodeReason = core.SoftwareEncodeFailed
			case len(busy) > 0:
				spec.softwareEncodeReason = core.SoftwareEncodeBusy
			}
		}
		s.mu.Unlock()
		// Process exit and the serving writer are independent producers. A blocked
		// downstream writer must keep retirement pending even after ffmpeg exits.
		defer work[1].finish()
		go func() {
			<-proc.Done()
			_ = pw.Close()
			work[0].finish()
		}()
		stopCancel := context.AfterFunc(r.Context(), func() { _ = pr.CloseWithError(r.Context().Err()); proc.Stop() })
		var started atomic.Bool
		var timer *time.Timer
		var guardDone <-chan string
		var input io.Reader = pr
		timeout := s.m.opts.stallTimeout
		if hwDecode {
			reader := &decodePipeReader{PipeReader: pr}
			input = reader
			guardDone = watchHTTPDecode(proc, reader, corruption, trackDecodeInput(spec.Input, lease), timeout, stderr)
		} else if timeout > 0 {
			timer = time.AfterFunc(timeout, func() {
				if !started.Load() {
					coolDownHardwareProcess(proc)
					_ = pr.CloseWithError(errors.New("transcode: HTTP startup stalled"))
					proc.Stop()
				}
			})
		}
		buf := make([]byte, 32*1024)
		n, readErr := input.Read(buf)
		if n > 0 {
			started.Store(true)
		}
		if timer != nil {
			timer.Stop()
		}
		var copyErr error
		clientWriteFailed := false
		if n > 0 {
			core.SetMediaPaced(w, true)
			writeHTTPHeaders(w, httpContentType(spec.Info, spec.Decision))
			_, hardware := spec.videoEncoder()
			status := spec.deliveredEncoderStatus(hardware)
			fw := &httpWriteTracker{
				writer: flushWriter{ResponseWriter: w, s: s, timeout: s.m.opts.httpWriteTimeout, method: r.Method, status: http.StatusOK, encoder: status},
				onStart: func() {
					s.mu.Lock()
					if s.pipe == pr {
						s.pipePlayback = r.Context()
					}
					s.mu.Unlock()
				},
			}
			if spec.usesHW() {
				copyErr = copyHTTPMatroska(fw, io.MultiReader(bytes.NewReader(buf[:n]), input))
			} else {
				_, copyErr = fw.Write(buf[:n])
				if copyErr == nil && readErr == nil {
					_, copyErr = io.Copy(fw, input)
				}
			}
			clientWriteFailed = fw.failed
			s.mu.Lock()
			if s.pipe == pr {
				s.pipePlayback = nil
			}
			s.mu.Unlock()
		}
		_ = pr.Close()
		stopCancel()
		if r.Context().Err() != nil || copyErr != nil || n == 0 {
			proc.Stop()
		}
		<-proc.Done()
		var reason, trigger string
		if guardDone != nil {
			reason = <-guardDone
			switch reason {
			case stalledDecodeFallback:
				trigger = "no FFmpeg output while input was flowing"
			case corruptDecodeFallback:
				trigger = corruption.trigger()
			}
		}
		procErr := proc.Err()
		s.mu.Lock()
		current := !s.closed && s.requestSeq == seq
		streamFailed := current && r.Context().Err() == nil && !clientWriteFailed && (procErr != nil || copyErr != nil)
		diagnostics := stderr.String()
		outputFailed := procErr != nil && outputWriteFailure(diagnostics)
		hardwareFailed := streamFailed && spec.usesHardwarePipeline() && procErr != nil && looksLikeEncoderFailure(diagnostics, spec)
		if outputFailed {
			s.log.Warn("could not write stream output", "err", procErr)
		} else if streamFailed && procErr != nil && hardwareInit.failed(diagnostics) {
			spec.Features.rejectOpenCLIfNoPlatforms(stderr.String())
			if spec.usesHardwarePipeline() {
				s.gpuFailover.rejectFor(s.m, spec.Accel, "hardware device failed")
				s.gpuFailover.softwareToneOnly = true
			} else {
				s.forceCPU = true
				s.softwareToneMapOnly = true
			}
			hardwareFailed = true
		} else if streamFailed && procErr != nil && hwDecode && unsupportedHardwareDecode(diagnostics) {
			s.m.rememberUnsupportedSource(spec, s.req.ReleaseID)
			s.softwareDecode = true
			s.m.emitTranscodeFallback(s.id, spec.Accel.Name, "software_decode", unsupportedDecodeReason)
			hardwareFailed = true
		} else if trigger != "" {
			if !s.m.tryAlternateDecode(root, &s.gpuFailover, spec, s.id) {
				s.softwareDecode = true
				s.m.recordDecodeFallback(s.log, spec, s.id, s.req.ReleaseID, reason, trigger)
			}
			streamFailed = current && r.Context().Err() == nil && !clientWriteFailed
			hardwareFailed = true
		} else if streamFailed && procErr != nil && n == 0 && hardwareInit.vaapiMapFailed(diagnostics) {
			s.softwareDecode = true
			hardwareFailed = true
		} else if hardwareFailed && decodeInitFailure(stderr.String(), spec) {
			if !s.m.tryAlternateDecode(root, &s.gpuFailover, spec, s.id) {
				s.softwareDecode = true
			}
			if caps := spec.Features.decode; caps != nil {
				caps.reject(spec.Accel, spec.Info.Video())
			}
			s.log.Warn("progressive hardware decode failed; retrying with software decode", "hwaccel", spec.Accel.Name)
		} else if hardwareFailed {
			s.gpuFailover.rejectFor(s.m, spec.Accel, "hardware video processing failed")
		}
		s.lastAccess = s.m.now()
		if s.proc == proc {
			s.proc = nil
		}
		if s.pipe == pr {
			s.pipe = nil
		}
		s.mu.Unlock()
		if n > 0 {
			if streamFailed {
				if !hardwareFailed {
					s.log.Warn("progressive mux interrupted after writing media")
				}
				// net/http closes the HTTP/1 connection (or resets an HTTP/2
				// stream) without a final chunk. A clean EOF looks like a
				// completed movie to clients and can advance the play queue.
				panic(http.ErrAbortHandler)
			}
			return
		}
		if r.Context().Err() != nil || !current {
			return
		}
		if outputFailed {
			break
		}
		if attempt == 0 || hardwareFailed {
			if spec.LiveInput && procErr != nil && missingLiveAudio(spec, stderr.String()) {
				silenceAudio = true
			}
			if trigger == "" {
				s.log.Warn("http transcode produced no output; retrying")
			}
			continue
		}
		break
	}
	http.Error(w, "transcode failed", http.StatusBadGateway)
}

// DeliveredEncoderStatus describes the progressive run that wrote media,
// including a successful software retry after a hardware failure.
func (s *httpSession) DeliveredEncoderStatus() *core.EncoderStatus {
	if status := s.deliveredEncoder.Load(); status != nil {
		copy := *status
		return &copy
	}
	return nil
}

// ProgressiveFailed reports a hardware failure to the timeline owner so a
// late terminal update cannot replace the last reported playhead with EOF.
func (s *httpSession) ProgressiveFailed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.forceCPU
}

func (s *httpSession) Close() error {
	if s.life != nil {
		if err := s.RetireEncoder(); err != nil {
			return err
		}
		// Match Session.Close: wait for the encoder lifetime to drain work and
		// release its input lease before returning, even if detachOwnedHTTP
		// already marked s.closed after RetireEncoder sealed s.life.
		timer := time.NewTimer(s.m.encoderWait())
		defer timer.Stop()
		select {
		case <-s.life.done:
			return s.life.legacyResult()
		case <-timer.C:
			return core.ErrEncoderPending
		}
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.closeProgressiveMuxesLocked()
	proc := s.proc
	pipe := s.pipe
	spool := s.spool
	s.pipe = nil
	s.proc = nil
	s.pipePlayback = nil
	s.spool = nil
	s.mu.Unlock()
	if spool != nil {
		spool.stop()
	}
	if pipe != nil {
		_ = pipe.CloseWithError(errors.New("transcode: session closed"))
	}
	if proc != nil {
		proc.Stop()
		<-proc.Done()
	}
	if s.m != nil {
		s.m.mu.Lock()
		if s.m.httpSessions[s.id] == s {
			delete(s.m.httpSessions, s.id)
		}
		s.m.mu.Unlock()
		s.m.closeRetiredHardwareIfIdle()
	}
	return nil
}

type flushWriter struct {
	http.ResponseWriter
	s       *httpSession
	timeout time.Duration
	method  string
	status  int
	encoder *core.EncoderStatus
}

type httpWriteTracker struct {
	writer  io.Writer
	failed  bool
	onStart func()
}

func (w *httpWriteTracker) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	if err != nil || n != len(p) {
		w.failed = true
	} else if n > 0 && w.onStart != nil {
		w.onStart()
		w.onStart = nil
	}
	return n, err
}

func (w flushWriter) Write(p []byte) (int, error) {
	if w.s != nil && len(p) > 0 {
		w.s.touchMediaAccess()
	} else if w.s != nil {
		w.s.Touch()
	}
	// Bound each transport operation, not the lifetime of the movie. Clear
	// the deadline even on error: waiting for the encoder's next bytes must
	// not consume the next write's budget or poison a reused connection.
	rc := http.NewResponseController(w.ResponseWriter)
	timeout := w.timeout
	if timeout <= 0 {
		if w.s != nil && w.s.m != nil {
			timeout = w.s.m.effectivePauseRetention()
			if w.s.m.opts.idleTimeout > 0 && timeout < w.s.m.opts.idleTimeout {
				timeout = w.s.m.opts.idleTimeout
			}
		} else {
			timeout = core.PausedSessionRetention
		}
	}
	now := time.Now
	if w.s != nil && w.s.m != nil {
		now = w.s.m.now
	}
	arm := func() error {
		err := rc.SetWriteDeadline(now().Add(timeout))
		if errors.Is(err, http.ErrNotSupported) {
			return nil // e.g. in-memory recorders
		}
		return err
	}
	defer rc.SetWriteDeadline(time.Time{})
	if err := arm(); err != nil {
		return 0, err
	}
	n, err := w.ResponseWriter.Write(p)
	if w.s != nil && core.PlaybackMediaDelivered(w.method, true, w.status, int64(n)) {
		w.s.delivered.Store(true)
		if w.encoder != nil && w.s.deliveredEncoder.Load() != w.encoder {
			w.s.deliveredEncoder.Store(w.encoder)
		}
	}
	if err == nil {
		if err = arm(); err == nil {
			err = rc.Flush()
			if errors.Is(err, http.ErrNotSupported) {
				err = nil
			}
		}
	}
	return n, err
}

// EncoderRetirement covers the exact lazy HTTP execution and its input producers.
func (s *httpSession) EncoderRetirement() core.EncoderRetirement { return s.life }

// RetireEncoder never takes the HTTP mutex (Runner.Start may hold it) or waits
// for process exit. The registered detach producer handles late publication.
func (s *httpSession) RetireEncoder() error {
	if s.life == nil {
		return errors.New("transcode: session has no encoder responsibility")
	}
	s.life.seal()
	return nil
}

func (s *httpSession) detachOwnedHTTP() {
	s.mu.Lock()
	s.closed = true
	s.requestSeq++
	s.closeProgressiveMuxesLocked()
	proc, pipe, spool := s.proc, s.pipe, s.spool
	s.proc, s.pipe, s.spool = nil, nil, nil
	s.pipePlayback = nil
	s.mu.Unlock()
	if spool != nil {
		spool.stop()
	}
	if pipe != nil {
		_ = pipe.CloseWithError(errors.New("transcode: session retired"))
	}
	if proc != nil {
		proc.Stop()
	}
	s.m.mu.Lock()
	if s.m.httpSessions[s.id] == s {
		delete(s.m.httpSessions, s.id)
	}
	s.m.mu.Unlock()
	s.m.closeRetiredHardwareIfIdle()
}

// PlaybackDelivered reports output bytes, not source reads by ffmpeg.
func (s *httpSession) PlaybackDelivered() bool { return s.delivered.Load() }
