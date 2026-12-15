package langfeat

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

// TranslatedSubtitleLabel identifies tracks produced by the configured model.
const TranslatedSubtitleLabel = subtitles.TranslatedSubtitleLabel
const (
	maxTranslationJobs     = 16
	maxTranslationAttempts = 3
)

type translationJobs struct {
	mu        sync.Mutex
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	slots     chan struct{}
	active    map[string]*translationJob
	overviews map[string]bool
}

type translationJob struct {
	done chan struct{}
	st   core.StreamInfo
	err  error
}

// Translation input is checkpointed before the first model call, so restart
// does not depend on the original playback session still existing.
type translationInput struct {
	Title    core.Title
	Request  subtitleRequest
	Source   string
	Text     string
	Binding  *subtitles.TranslationSourceBinding
	Attempts int `json:",omitempty"`

	// Older checkpoints kept the unbound request in these fields.
	Language string `json:",omitempty"`
	Viewer   int64  `json:",omitempty"`
	ClientID string `json:",omitempty"`
}

func (s *Service) initTranslationJobs() {
	j := &s.jobs
	j.ctx, j.cancel = context.WithCancel(context.Background())
	j.slots = make(chan struct{}, 1)
	j.active = make(map[string]*translationJob)
	j.overviews = make(map[string]bool)
	if s.o.Dir == "" || s.o.Subtitles == nil || s.o.Translate == nil {
		return
	}
	dir := s.translationDir()
	entries, _ := os.ReadDir(dir)
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		in, err := readTranslationInput(path)
		if err == nil && in.Attempts < maxTranslationAttempts {
			s.startTranslation(path, in)
		}
	}
}

// Close stops model work while retaining interrupted jobs for the next start.
func (s *Service) Close() {
	j := &s.jobs
	j.mu.Lock()
	j.cancel()
	j.mu.Unlock()
	j.wg.Wait()
}

func (s *Service) translationDir() string { return filepath.Join(s.o.Dir, "subtitle-jobs") }

func (s *Service) waitTranslation(ctx context.Context, user *core.User, title *core.Title, request subtitleRequest, clientID string) (core.StreamInfo, error) {
	in := translationInput{Title: core.Title{Key: title.Key, Type: title.Type}, Request: request}
	if err := s.bindTranslation(ctx, user, title, clientID, &in); err != nil {
		return core.StreamInfo{}, err
	}
	if _, ok := s.o.Subtitles.GeneratedText(title, in.Request.Language, TranslatedSubtitleLabel, in.Request.fileID()); ok {
		return s.storeTranslation(in, "")
	}
	g := s.gates()
	if s.o.Dir == "" || s.o.Translate == nil || !g.SubtitleTranslate || !g.TextReady {
		return core.StreamInfo{}, core.ErrNotAvailable
	}
	digest := in.Request.digest()
	path := filepath.Join(s.translationDir(), hex.EncodeToString(digest[:])+".json")
	j := &s.jobs
	j.mu.Lock()
	job := j.active[path]
	if job == nil {
		if j.ctx.Err() != nil || len(j.active) >= maxTranslationJobs {
			j.mu.Unlock()
			return core.StreamInfo{}, core.ErrNotAvailable
		}
		// Picking the track again retries the saved source, even if its
		// playback session has ended.
		if saved, err := readTranslationInput(path); err == nil {
			in.Source, in.Text = saved.Source, saved.Text
		}
		if err := saveTranslationInput(path, in); err != nil {
			j.mu.Unlock()
			return core.StreamInfo{}, err
		}
		job = s.startTranslation(path, in)
	}
	j.mu.Unlock()
	select {
	case <-ctx.Done():
		return core.StreamInfo{}, ctx.Err()
	case <-job.done:
		return job.st, job.err
	}
}

func readTranslationInput(path string) (translationInput, error) {
	var in translationInput
	raw, err := os.ReadFile(path)
	if err != nil {
		return in, err
	}
	err = json.Unmarshal(raw, &in)
	return in, err
}

func saveTranslationInput(path string, in translationInput) error {
	return writeJSON(path, in, 0o700, 0o600)
}

func writeJSON(path string, value any, dirMode, fileMode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), dirMode); err != nil {
		return err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return atomicfile.Write(path, raw, fileMode)
}

// startTranslation requires jobs.mu, or a service that has yet to be published.
func (s *Service) startTranslation(path string, in translationInput) *translationJob {
	j := &s.jobs
	job := &translationJob{done: make(chan struct{})}
	j.active[path] = job
	j.wg.Add(1)
	go func() {
		defer j.wg.Done()
		job.st, job.err = s.runTranslation(j.ctx, path, in)
		j.mu.Lock()
		defer j.mu.Unlock()
		if job.err == nil {
			_ = os.Remove(path)
		}
		delete(j.active, path)
		close(job.done)
	}()
	return job
}

func (s *Service) bindTranslation(ctx context.Context, user *core.User, title *core.Title, clientID string, in *translationInput) error {
	var release string
	if s.o.SourceRelease != nil {
		release = s.o.SourceRelease(user, title, clientID)
	}
	if in.Text == "" {
		in.Source, in.Text, in.Binding = s.o.Subtitles.TranslationSource(ctx, title.Key, in.Request.Language, release)
		if in.Text == "" && s.o.SourceText != nil {
			var err error
			in.Source, in.Text, err = s.o.SourceText(ctx, user, title, in.Request.Language, clientID)
			if err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(in.Text) == "" {
		return errors.New("this title has no subtitle track to translate yet")
	}
	origin := release
	if in.Binding != nil {
		origin = fmt.Sprintf("%s/%s/%s/%x", release, in.Binding.Index, in.Binding.ID, in.Binding.Digest)
	}
	var err error
	in.Request, err = in.Request.withTextRevision(origin, in.Source, in.Text)
	return err
}

func (s *Service) storeTranslation(in translationInput, text string) (core.StreamInfo, error) {
	return s.o.Subtitles.StoreTranslation(&in.Title, in.Request.Language, TranslatedSubtitleLabel, text, in.Request.fileID(), in.Binding)
}

func (s *Service) runTranslation(ctx context.Context, path string, in translationInput) (core.StreamInfo, error) {
	if err := s.takeTranslationSlot(ctx); err != nil {
		return core.StreamInfo{}, err
	}
	defer s.releaseTranslationSlot()
	legacy := in.Request.Revision == ""
	if !legacy {
		if _, ok := s.o.Subtitles.GeneratedText(&in.Title, in.Request.Language, TranslatedSubtitleLabel, in.Request.fileID()); ok {
			return s.storeTranslation(in, "")
		}
	}
	g := s.gates()
	if !g.SubtitleTranslate || !g.TextReady || in.Attempts >= maxTranslationAttempts {
		return core.StreamInfo{}, core.ErrNotAvailable
	}
	in.Attempts++
	if err := saveTranslationInput(path, in); err != nil {
		return core.StreamInfo{}, err
	}
	if legacy {
		in.Request = newSubtitleRequest(translateSubtitle, in.Title.Key, "", in.Language, "")
		if err := s.bindTranslation(ctx, &core.User{ID: in.Viewer}, &in.Title, in.ClientID, &in); err != nil {
			return core.StreamInfo{}, err
		}
		if _, ok := s.o.Subtitles.GeneratedText(&in.Title, in.Request.Language, TranslatedSubtitleLabel, in.Request.fileID()); ok {
			return s.storeTranslation(in, "")
		}
		if err := saveTranslationInput(path, in); err != nil {
			return core.StreamInfo{}, err
		}
	}
	out, err := s.translateText(ctx, in.Source, in.Request.Language, in.Text)
	if err != nil {
		return core.StreamInfo{}, err
	}
	if err := ctx.Err(); err != nil {
		return core.StreamInfo{}, err
	}
	return s.storeTranslation(in, out)
}

func (s *Service) takeTranslationSlot(ctx context.Context) error {
	select {
	case s.jobs.slots <- struct{}{}:
		if err := ctx.Err(); err != nil {
			s.releaseTranslationSlot()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) releaseTranslationSlot() { <-s.jobs.slots }
