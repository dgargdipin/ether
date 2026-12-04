package langfeat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/core"
)

// TranslatedSubtitleLabel identifies tracks produced by the configured model.
const TranslatedSubtitleLabel = "Translated (AI)"
const maxTranslationJobs = 16

type translationJobs struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	slots  chan struct{}
	active map[string]*translationJob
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
	Viewer   int64
	ClientID string
	Language string
	Source   string
	Text     string
}

func (s *Service) initTranslationJobs() {
	j := &s.jobs
	j.ctx, j.cancel = context.WithCancel(context.Background())
	j.slots = make(chan struct{}, 1)
	j.active = make(map[string]*translationJob)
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
		raw, err := os.ReadFile(path)
		var in translationInput
		if err == nil && json.Unmarshal(raw, &in) == nil {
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

func (s *Service) waitTranslation(ctx context.Context, user *core.User, title *core.Title, lang, clientID string) (core.StreamInfo, error) {
	if s.o.Dir == "" {
		return core.StreamInfo{}, core.ErrNotAvailable
	}
	in := translationInput{Title: core.Title{Key: title.Key, Type: title.Type}, Language: lang, ClientID: clientID}
	if user != nil {
		in.Viewer = user.ID
	}
	path := filepath.Join(s.translationDir(), fmt.Sprintf("%d.%s.json", title.Key, lang))
	j := &s.jobs
	j.mu.Lock()
	job := j.active[path]
	if job == nil {
		if j.ctx.Err() != nil || len(j.active) >= maxTranslationJobs {
			j.mu.Unlock()
			return core.StreamInfo{}, core.ErrNotAvailable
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

func saveTranslationInput(path string, in translationInput) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return atomicfile.Write(path, raw, 0o600)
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
		if j.ctx.Err() == nil {
			_ = os.Remove(path)
		}
		delete(j.active, path)
		close(job.done)
	}()
	return job
}

func (s *Service) runTranslation(ctx context.Context, path string, in translationInput) (core.StreamInfo, error) {
	if err := s.takeTranslationSlot(ctx); err != nil {
		return core.StreamInfo{}, err
	}
	defer s.releaseTranslationSlot()
	if _, ok := s.o.Subtitles.GeneratedText(&in.Title, in.Language, TranslatedSubtitleLabel, TranslateOfferID); ok {
		return s.o.Subtitles.StoreText(&in.Title, in.Language, TranslatedSubtitleLabel, "", TranslateOfferID)
	}
	g := s.gates()
	if !g.SubtitleTranslate || !g.TextReady {
		return core.StreamInfo{}, core.ErrNotAvailable
	}
	if in.Text == "" {
		in.Source, in.Text, _ = s.o.Subtitles.SourceText(in.Title.Key, in.Language)
		if in.Text == "" && s.o.SourceText != nil {
			var err error
			in.Source, in.Text, err = s.o.SourceText(ctx, &core.User{ID: in.Viewer}, &in.Title, in.Language, in.ClientID)
			if err != nil {
				return core.StreamInfo{}, err
			}
		}
		if strings.TrimSpace(in.Text) == "" {
			return core.StreamInfo{}, errors.New("this title has no subtitle track to translate yet")
		}
		if err := saveTranslationInput(path, in); err != nil {
			return core.StreamInfo{}, err
		}
	}
	out, err := s.translateText(ctx, in.Source, in.Language, in.Text)
	if err != nil {
		return core.StreamInfo{}, err
	}
	return s.o.Subtitles.StoreText(&in.Title, in.Language, TranslatedSubtitleLabel, out, TranslateOfferID)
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
