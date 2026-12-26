package extras

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// Theme containers. Plex's TV theme service answers MP3, stored byte for
// byte as PMS does; the YouTube fallback is normalised into AAC/M4A.
const (
	ThemeMP3 = "mp3"
	ThemeM4A = "m4a"
)

const (
	themeEntryLimit = 16 << 20
	// themeFirstOpenWait bounds how long a show/season detail open waits for a
	// fetch it started or joined. A Plex theme is one ~0.1 s download.
	themeFirstOpenWait = 1500 * time.Millisecond
	themeMaxFlights    = 4
	themeRetryEntries  = 1024

	themeRetryTransient = 15 * time.Minute // network or 5xx from the theme service
	themeRetryAbsent    = 24 * time.Hour   // no theme anywhere for this show
	themeRetryFailed    = 6 * time.Hour    // fallback resolver/encoder failure
	themeBotFirst       = time.Hour        // first YouTube bot-check pause, doubling
	themeBotMax         = 24 * time.Hour
)

// plexThemeBase is Plex's public TV theme service, keyed by TVDB series id.
// It is the source PMS uses for show themes.
var plexThemeBase = "https://tvthemes.plexapp.com"

var (
	errPlexNoTheme = errors.New("plex theme service has no theme for this series")
	errBotCheck    = errors.New("YouTube asked the resolver to sign in (bot check)")
)

type themeInputs struct {
	show            core.RatingKey
	name            string
	tvdb            int64
	resolverPath    string
	resolverTimeout time.Duration
}

type themeFlight struct {
	inputs   themeInputs
	done     chan struct{}
	obsolete bool // guarded by themeMu
}

func (s *Service) themeInputs(t core.Title, c config.Extras) themeInputs {
	id, name := themeShow(t)
	return themeInputs{id, name, themeTVDB(t), s.resolverThemePath(id, c), c.ResolverTimeoutOr(20 * time.Second)}
}

// observeThemeInputs invalidates in-flight work when an open sees new metadata.
// Keep obsolete flights in the set until they finish so the concurrency limit
// still includes work that has been superseded.
func (s *Service) observeThemeInputs(inputs themeInputs) {
	for f := range s.themeFlights {
		if f.inputs.show == inputs.show && f.inputs != inputs {
			f.obsolete = true
		}
	}
}

// Theme reports the cached theme container ("" when none) for a show, or the
// show of a season/episode. With schedule (detail opens only) a miss starts or
// joins one bounded fetch, and show/season opens wait up to themeFirstOpenWait
// for it. Nothing here scans directories or prefetches unopened shows.
func (s *Service) Theme(t core.Title, schedule bool) string {
	return s.theme(t, schedule, true)
}

// ThemeForDetail starts the same fetch while the response uses the cached theme.
func (s *Service) ThemeForDetail(t core.Title) string {
	return s.theme(t, true, false)
}

func (s *Service) theme(t core.Title, schedule, wait bool) string {
	if !s.ThemeEnabled() {
		return ""
	}
	c := s.cfg()
	inputs := s.themeInputs(t, c)
	if inputs.show == 0 || inputs.name == "" {
		return ""
	}
	s.themeMu.Lock()
	s.observeThemeInputs(inputs)
	cached := s.cachedTheme(inputs)
	var f *themeFlight
	if schedule && (cached == "" || (cached == ThemeM4A && inputs.tvdb > 0)) {
		f = s.startThemeLocked(inputs, c, cached == ThemeM4A)
	}
	s.themeMu.Unlock()
	if cached != "" || !wait {
		return cached
	}
	if f == nil || s.themeWait <= 0 {
		return ""
	}
	switch t.Key.Kind() {
	case core.KindShow, core.KindSeason:
	default:
		// Episode metadata is also fetched on the way to playback; never hold it.
		return ""
	}
	timer := time.NewTimer(s.themeWait)
	defer timer.Stop()
	select {
	case <-f.done:
	case <-timer.C:
	case <-s.themeCtx.Done():
	}
	return s.cachedTheme(inputs)
}

// startThemeLocked starts or joins a fetch unless it is cooling down or all
// workers are busy. The caller holds themeMu.
func (s *Service) startThemeLocked(inputs themeInputs, c config.Extras, plexOnly bool) *themeFlight {
	for f := range s.themeFlights {
		if f.inputs == inputs && !f.obsolete {
			return f
		}
	}
	if s.themeCtx.Err() != nil || s.now().Before(s.themeRetry[inputs]) || len(s.themeFlights) >= themeMaxFlights {
		return nil
	}
	if s.themeFlights == nil {
		s.themeFlights = map[*themeFlight]struct{}{}
	}
	f := &themeFlight{inputs: inputs, done: make(chan struct{})}
	s.themeFlights[f] = struct{}{}
	s.themeWG.Add(1)
	go func() {
		defer s.themeWG.Done()
		ctx, cancel := context.WithTimeout(s.themeCtx, 90*time.Second)
		retry, err := s.fetchTheme(ctx, f, c, plexOnly)
		cancel()
		s.themeMu.Lock()
		delete(s.themeFlights, f)
		if retry > 0 && !f.obsolete && !errors.Is(err, context.Canceled) {
			if s.themeRetry == nil || len(s.themeRetry) >= themeRetryEntries {
				s.themeRetry = map[themeInputs]time.Time{}
			}
			s.themeRetry[inputs] = s.now().Add(retry)
		}
		s.themeMu.Unlock()
		close(f.done)
		switch {
		case err == nil, errors.Is(err, context.Canceled), errors.Is(err, errBotCheck):
		case errors.Is(err, errPlexNoTheme):
			s.log.Debug("no theme for show", "show", inputs.show, "tvdb", inputs.tvdb, "reason", err)
		default:
			s.log.Info("theme fetch failed", "show", inputs.show, "tvdb", inputs.tvdb, "retryIn", retry.Round(time.Minute).String(), "error", err)
		}
	}()
	return f
}

func themeShow(t core.Title) (core.RatingKey, string) {
	switch t.Key.Kind() {
	case core.KindShow:
		return t.Key, t.Title
	case core.KindSeason, core.KindEpisode:
		return t.ShowKey, t.ShowTitle
	}
	return 0, ""
}

func themeTVDB(t core.Title) int64 {
	if t.Key.Kind() == core.KindShow {
		return t.IDs.TVDB
	}
	return t.ShowIDs.TVDB
}

func (s *Service) ThemeEnabled() bool {
	c := s.cfg()
	return s.themeCtx.Err() == nil && c.Enabled && (c.ThemeMusic == nil || *c.ThemeMusic) && s.cacheDir != ""
}

func (s *Service) themeDir() string { return filepath.Join(s.cacheDir, "themes") }

// Plex themes follow the TVDB match and survive resolver changes.
func (s *Service) plexThemePath(inputs themeInputs) string {
	hash := sha256.Sum256(fmt.Appendf(nil, "plex-tvthemes:%s:%d", inputs.show, inputs.tvdb))
	return filepath.Join(s.themeDir(), hex.EncodeToString(hash[:])+".mp3")
}

// resolverThemePath is keyed by the resolver, so changing it refetches.
func (s *Service) resolverThemePath(id core.RatingKey, c config.Extras) string {
	b, _ := json.Marshal([]any{id, c.ResolverCommand, c.ResolverArgs})
	hash := sha256.Sum256(b)
	return filepath.Join(s.themeDir(), hex.EncodeToString(hash[:])+".m4a")
}

func themeFileOK(path string) bool {
	f, err := os.Stat(path)
	return err == nil && f.Mode().IsRegular() && f.Size() > 0 && f.Size() <= themeEntryLimit
}

// cachedTheme is at most two stats; the Plex theme wins over a YouTube guess.
func (s *Service) cachedTheme(inputs themeInputs) string {
	if inputs.tvdb > 0 && themeFileOK(s.plexThemePath(inputs)) {
		return ThemeMP3
	}
	if themeFileOK(inputs.resolverPath) {
		return ThemeM4A
	}
	return ""
}

func (s *Service) ServeTheme(w http.ResponseWriter, r *http.Request, t core.Title) {
	inputs := s.themeInputs(t, s.cfg())
	if !s.ThemeEnabled() || inputs.show == 0 || inputs.name == "" {
		http.NotFound(w, r)
		return
	}
	s.themeMu.Lock()
	s.observeThemeInputs(inputs)
	container := s.cachedTheme(inputs)
	path, contentType := s.plexThemePath(inputs), "audio/mpeg"
	switch container {
	case ThemeMP3:
	case ThemeM4A:
		path, contentType = inputs.resolverPath, "audio/mp4"
	default:
		s.themeMu.Unlock()
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(path)
	s.themeMu.Unlock()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, no-store")
	// The cache path identifies the provider generation. The file attributes
	// distinguish subsequent fills of that generation. A date alone cannot
	// distinguish sources published within the same second.
	etag := sha256.Sum256(fmt.Appendf(nil, "%s:%d:%d", filepath.Base(path), info.Size(), info.ModTime().UnixNano()))
	w.Header().Set("ETag", `"`+hex.EncodeToString(etag[:])+`"`)
	core.SetMediaPaced(w, false)
	http.ServeContent(w, r, "theme."+container, time.Time{}, f)
}

// fetchTheme tries Plex's theme service by TVDB id, then (only when Plex has
// no theme, or the series has no TVDB id) the owner's YouTube resolver. It
// returns how long to wait before trying this show again (0 on success).
func (s *Service) fetchTheme(ctx context.Context, f *themeFlight, c config.Extras, plexOnly bool) (time.Duration, error) {
	if f.inputs.tvdb > 0 {
		err := s.fetchPlexTheme(ctx, f)
		switch {
		case err == nil:
			return 0, nil
		case !errors.Is(err, errPlexNoTheme):
			return themeRetryTransient, err
		}
		if plexOnly {
			return themeRetryAbsent, err
		}
	}
	cmd, ok := s.effectiveCommand(c)
	if !ok {
		return themeRetryAbsent, errPlexNoTheme
	}
	s.themeMu.Lock()
	paused := s.themeBotUntil
	s.themeMu.Unlock()
	if s.now().Before(paused) {
		return paused.Sub(s.now()), errBotCheck
	}
	err := s.fetchResolverTheme(ctx, f, c, cmd)
	switch {
	case err == nil:
		s.themeMu.Lock()
		s.themeBotStep = 0
		s.themeMu.Unlock()
		return 0, nil
	case isBotCheck(err):
		return s.pauseForBotCheck(), errBotCheck
	}
	return themeRetryFailed, err
}

// pauseForBotCheck stops every YouTube theme lookup for a doubling period and
// logs the reason once per pause instead of retrying each show silently.
func (s *Service) pauseForBotCheck() time.Duration {
	s.themeMu.Lock()
	defer s.themeMu.Unlock()
	if now := s.now(); now.Before(s.themeBotUntil) {
		return s.themeBotUntil.Sub(now)
	}
	if s.themeBotStep == 0 {
		s.themeBotStep = themeBotFirst
	} else {
		s.themeBotStep = min(2*s.themeBotStep, themeBotMax)
	}
	s.themeBotUntil = s.now().Add(s.themeBotStep)
	s.log.Info("theme fallback paused: YouTube asked the resolver to sign in (bot check); Plex themes are unaffected",
		"retryIn", s.themeBotStep.String())
	return s.themeBotStep
}

func isBotCheck(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not a bot") || strings.Contains(msg, "confirm you're not") || strings.Contains(msg, "confirm you’re not")
}

func (s *Service) fetchPlexTheme(ctx context.Context, f *themeFlight) error {
	src := fmt.Sprintf("%s/%d.mp3", plexThemeBase, f.inputs.tvdb)
	if _, _, _, err := extrasProxyFor(src); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", src, nil)
	if err != nil {
		return err
	}
	resp, err := s.httpClient(30 * time.Second).Do(req)
	if err != nil {
		return scrubProxyErr(err, egress.Current().Proxy)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden:
		return errPlexNoTheme
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("plex theme service: HTTP %d", resp.StatusCode)
	case resp.ContentLength > themeEntryLimit:
		return errors.New("plex theme exceeds bound")
	}
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt != "" && !strings.HasPrefix(mt, "audio/") && mt != "application/octet-stream" {
		return errPlexNoTheme
	}
	dir, err := s.prepareThemeDir()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "plex-*.part")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, themeEntryLimit+1))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if n == 0 || n > themeEntryLimit {
		return errors.New("plex theme exceeds bound")
	}
	if !looksLikeMP3(tmp.Name(), n) {
		return errPlexNoTheme
	}
	return s.publishTheme(ctx, f, tmp.Name(), ThemeMP3)
}

// looksLikeMP3 checks for a complete MPEG Layer III frame at the start of
// the audio, skipping an optional ID3v2 tag.
func looksLikeMP3(path string, size int64) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	var header [10]byte
	var offset int64
	if _, err := f.ReadAt(header[:4], 0); err != nil {
		return false
	}
	if bytes.Equal(header[:3], []byte("ID3")) {
		if _, err := f.ReadAt(header[:], 0); err != nil || header[3] < 2 || header[3] > 4 || header[4] == 0xff {
			return false
		}
		var tagSize int64
		for _, b := range header[6:] {
			if b >= 0x80 {
				return false
			}
			tagSize = (tagSize << 7) | int64(b)
		}
		offset = int64(len(header)) + tagSize
		if header[3] == 4 && header[5]&0x10 != 0 {
			var footer [10]byte
			if _, err := f.ReadAt(footer[:], offset); err != nil || string(footer[:3]) != "3DI" || !bytes.Equal(footer[3:], header[3:]) {
				return false
			}
			offset += int64(len(footer))
		}
		if _, err := f.ReadAt(header[:4], offset); err != nil {
			return false
		}
	}

	version := (header[1] >> 3) & 3
	layer := (header[1] >> 1) & 3
	bitrate := header[2] >> 4
	sampleRate := (header[2] >> 2) & 3
	if header[0] != 0xff || header[1]&0xe0 != 0xe0 || version == 1 || layer != 1 ||
		bitrate == 0 || bitrate == 15 || sampleRate == 3 || header[3]&3 == 2 {
		return false
	}

	rate := [...]int64{44100, 48000, 32000}[sampleRate]
	frameFactor := int64(144000)
	kbps := [...]int64{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}[bitrate]
	if version != 3 {
		frameFactor = 72000
		kbps = [...]int64{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160}[bitrate]
		rate /= 2
		if version == 0 {
			rate /= 2
		}
	}
	padding := int64((header[2] >> 1) & 1)
	return size-offset >= frameFactor*kbps/rate+padding
}

func (s *Service) prepareThemeDir() (string, error) {
	dir := s.themeDir()
	return dir, os.MkdirAll(dir, 0700)
}

// makeThemeRoom budgets for the staged file before the atomic rename.
// The caller holds themeEvictMu through both eviction and publication.
func (s *Service) makeThemeRoom(staged, target string) error {
	incoming, err := os.Stat(staged)
	if err != nil {
		return err
	}
	dir := s.themeDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var files []os.FileInfo
	var used int64
	for _, entry := range entries {
		if !entry.Type().IsRegular() || entry.Name() == filepath.Base(target) {
			continue
		}
		info, e := entry.Info()
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return e
		}
		if strings.HasSuffix(entry.Name(), ".part") {
			if filepath.Join(dir, entry.Name()) != staged && time.Since(info.ModTime()) > 10*time.Minute {
				_ = os.Remove(filepath.Join(dir, entry.Name()))
			}
			continue
		}
		files = append(files, info)
		used += info.Size()
	}
	sort.Slice(files, func(a, b int) bool { return files[a].ModTime().Before(files[b].ModTime()) })
	for len(files) > 0 && (used+incoming.Size() > 64<<20 || len(files)+1 > 256) {
		f := files[0]
		files = files[1:]
		err = os.Remove(filepath.Join(dir, f.Name()))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		used -= f.Size()
	}
	return nil
}

func (s *Service) fetchResolverTheme(ctx context.Context, f *themeFlight, c config.Extras, cmd string) error {
	proxy, policyEnabled, bypass, err := extrasProxyFor("https://www.youtube.com")
	if err != nil {
		return err
	}
	// Use the owner's yt-dlp-compatible resolver and arguments, including its
	// account/network settings. Ether supplies only a bounded search query.
	query := "ytsearch1:" + f.inputs.name + " opening theme song"
	args := c.ResolverArgs
	customArgs := len(args) > 0
	if !customArgs {
		args = []string{"-g", "-f", "bestaudio[ext=m4a]/bestaudio", "--no-playlist", "{url}"}
	}
	sub := strings.NewReplacer("{url}", query, "{site}", "youtube", "{key}", query, "{id}", query)
	out := make([]string, 0, len(args)+2)
	if proxy != nil && !customArgs {
		out = append(out, "--proxy", proxy.String())
	}
	for _, a := range args {
		out = append(out, sub.Replace(a))
	}
	resolveCtx, cancel := context.WithTimeout(ctx, c.ResolverTimeoutOr(20*time.Second))
	resolveCtx = withRunnerProxy(resolveCtx, runnerProxyConfig{proxy: proxy, policyEnabled: policyEnabled, bypass: bypass})
	raw, err := s.runner(resolveCtx, cmd, out)
	cancel()
	if err != nil {
		return scrubProxyErr(err, proxy)
	}
	if len(raw) > maxResolverOutput {
		return errors.New("theme resolver output too large")
	}
	resolved, err := parseResolverOutput(raw, s.now())
	if err != nil {
		return err
	}
	dir, err := s.prepareThemeDir()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", resolved.URL, nil)
	if err != nil {
		return err
	}
	for k, v := range resolved.Headers {
		req.Header.Set(k, v)
	}
	resp, err := s.httpClient(60 * time.Second).Do(req)
	if err != nil {
		return scrubProxyErr(err, egress.Current().Proxy)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.ContentLength > themeEntryLimit {
		return errors.New("theme source exceeds bound or unavailable")
	}
	in, err := os.CreateTemp(dir, "in-*.part")
	if err != nil {
		return err
	}
	input := in.Name()
	defer os.Remove(input)
	n, err := io.Copy(in, io.LimitReader(resp.Body, themeEntryLimit+1))
	if closeErr := in.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if n == 0 || n > themeEntryLimit {
		return errors.New("theme exceeds bound")
	}
	ff := "ffmpeg"
	if s.themeFFmpeg != nil {
		ff = s.themeFFmpeg()
	}
	if ff == "" {
		return errors.New("theme audio encoder unavailable")
	}
	output := strings.TrimSuffix(input, ".part") + ".out.part"
	defer os.Remove(output)
	// Single-thread audio only, capped duration and bytes. One-pass loudness
	// normalization is cheap for this 60-second clip; no video decode/output.
	process := mediaproc.CommandContext(ctx, 30*time.Second, ff, "-nostdin", "-v", "error", "-y", "-threads", "1", "-protocol_whitelist", "file,pipe", "-format_whitelist", "mov,matroska,webm,aac,mp3,ogg,wav", "-i", input, "-t", "60", "-vn", "-sn", "-dn", "-ac", "2", "-ar", "48000", "-map", "0:a:0", "-af", "loudnorm=I=-23:TP=-2:LRA=7", "-c:a", "aac", "-b:a", "128k", "-threads", "1", "-fs", "16777216", "-f", "ipod", output)
	if err = process.Run(); err != nil {
		return err
	}
	if !themeFileOK(output) {
		return errors.New("invalid theme output")
	}
	return s.publishTheme(ctx, f, output, ThemeM4A)
}

func (s *Service) publishTheme(ctx context.Context, f *themeFlight, staged, container string) error {
	inputs := f.inputs
	target := inputs.resolverPath
	if container == ThemeMP3 {
		target = s.plexThemePath(inputs)
	}
	s.themeEvictMu.Lock()
	defer s.themeEvictMu.Unlock()
	if s.themeCurrentShow != nil {
		show, err := s.themeCurrentShow(ctx, inputs.show)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		if show != nil && (themeTVDB(*show) != inputs.tvdb || (container == ThemeM4A && show.Title != inputs.name)) {
			return context.Canceled
		}
	}

	if err := s.makeThemeRoom(staged, target); err != nil {
		return err
	}

	s.themeMu.Lock()
	defer s.themeMu.Unlock()
	if f.obsolete || ctx.Err() != nil || !s.ThemeEnabled() {
		return context.Canceled
	}
	if container == ThemeM4A {
		c := s.cfg()
		if s.resolverThemePath(inputs.show, c) != inputs.resolverPath || c.ResolverTimeoutOr(20*time.Second) != inputs.resolverTimeout {
			return context.Canceled
		}
	}
	if err := os.Rename(staged, target); err != nil {
		return err
	}
	if container == ThemeMP3 {
		_ = os.Remove(inputs.resolverPath)
	}
	return nil
}

// Close cancels and joins background extras work and its media subprocesses.
func (s *Service) Close() {
	s.mu.Lock()
	s.listClosed = true
	s.themeMu.Lock()        // startTheme adds to themeWG only while themeCtx is live
	s.cacheFlightsMu.Lock() // serialize shutdown with new trailer fills
	s.themeCancel()
	s.cacheFlightsMu.Unlock()
	s.themeMu.Unlock()
	s.mu.Unlock()
	s.listWG.Wait()
	s.themeWG.Wait()
	s.cacheFlightsWG.Wait()
}
