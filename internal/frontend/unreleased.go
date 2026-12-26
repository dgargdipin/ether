package frontend

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"golang.org/x/text/language"
)

type UnreleasedError = core.UnreleasedError

type releaseSummaryPageKey struct{}

type releaseSummaryPage struct {
	awaiting map[RatingKey]bool
	bypass   map[RatingKey]bool
}

// WithReleaseSummaryPage joins current release evidence and source
// exceptions once before the caller shapes a list of items.
func (h *Host) WithReleaseSummaryPage(ctx context.Context, titles []Title, now time.Time) context.Context {
	prepared, _ := h.PrepareReleaseSummaryPage(ctx, titles, now)
	return prepared
}

// PrepareReleaseSummaryPage allows read paths with a fixed statement budget
// to surface a batch failure instead of retrying individual titles.
func (h *Host) PrepareReleaseSummaryPage(ctx context.Context, titles []Title, now time.Time) (context.Context, error) {
	if h.AwaitingDigitalReleases == nil || len(titles) == 0 {
		return ctx, nil
	}
	awaiting, err := h.AwaitingDigitalReleases(ctx, titles)
	if err != nil {
		return ctx, err
	}
	page := releaseSummaryPage{awaiting: awaiting, bypass: make(map[RatingKey]bool)}
	if h.Experience != nil {
		catalog := h.Experience.CatalogSource()
		pins, _ := catalog.(PlaybackPinsCatalog)
		var keys []RatingKey
		for _, title := range titles {
			if title.Key.IsPluginKey() || (!title.IsFutureRelease(now) && !awaiting[title.Key]) {
				continue
			}
			if pins != nil && pins.HasPlaybackPin(title.Key) {
				page.bypass[title.Key] = true
			} else {
				keys = append(keys, title.Key)
			}
		}
		if len(keys) > 0 {
			batch, ok := catalog.(interface {
				ArrLibraryDownloadedMany(context.Context, []RatingKey) (map[RatingKey]bool, error)
			})
			if !ok {
				return ctx, core.ErrNotAvailable
			}
			downloaded, err := batch.ArrLibraryDownloadedMany(ctx, keys)
			if err != nil {
				return ctx, err
			}
			for key := range downloaded {
				page.bypass[key] = true
			}
		}
	}
	return context.WithValue(ctx, releaseSummaryPageKey{}, page), nil
}

// FutureRelease reports the date used for playback admission, honoring sources
// that can already be played despite the catalogue premiere date.
func (h *Host) FutureRelease(ctx context.Context, t Title, now time.Time) time.Time {
	if !t.IsFutureRelease(now) {
		return time.Time{}
	}
	if h.releaseDateBypass(ctx, t) {
		return time.Time{}
	}
	return t.Released
}

func (h *Host) releaseDateBypass(ctx context.Context, t Title) bool {
	if page, ok := ctx.Value(releaseSummaryPageKey{}).(releaseSummaryPage); ok {
		return page.bypass[t.Key]
	}
	if !t.Key.IsPluginKey() && h.Experience != nil {
		source := h.Experience.CatalogSource()
		if pins, ok := source.(PlaybackPinsCatalog); ok && pins.HasPlaybackPin(t.Key) {
			return true
		}
		if arr, ok := source.(interface {
			ArrLibraryDownloaded(context.Context, RatingKey) bool
		}); ok && arr.ArrLibraryDownloaded(ctx, t.Key) {
			return true
		}
	}
	return false
}

// ReleaseSummary adds the status to rendered metadata. An expected digital
// release is advisory because playback can still find a source.
func (h *Host) ReleaseSummary(ctx context.Context, t Title, now time.Time, languages ...string) (summary string, future time.Time) {
	future = h.FutureRelease(ctx, t, now)
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	var line string
	if !future.IsZero() {
		line = fmt.Sprintf(unreleasedText[locale].coming, releaseDateText(future, locale))
	} else if t.AwaitingEpisodeRelease {
		line = unreleasedText[locale].unconfirmed
	} else if h.awaitingDigitalRelease(ctx, t) && !h.releaseDateBypass(ctx, t) {
		if t.HomeReleased.After(now) {
			line = fmt.Sprintf(unreleasedText[locale].expected, releaseDateText(t.HomeReleased, locale)) + " · " + unreleasedText[locale].unconfirmed
		} else {
			line = unreleasedText[locale].unconfirmed
		}
	}
	if line == "" {
		return t.Summary, future
	}
	if t.Summary != "" {
		line += "\n\n" + t.Summary
	}
	return line, future
}

func (h *Host) awaitingDigitalRelease(ctx context.Context, title Title) bool {
	if page, ok := ctx.Value(releaseSummaryPageKey{}).(releaseSummaryPage); ok {
		return page.awaiting[title.Key]
	}
	return h.AwaitingDigitalRelease != nil && h.AwaitingDigitalRelease(ctx, title)
}

func UnreleasedLabel(languages ...string) string {
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	return unreleasedText[locale].unaired
}

func UnconfirmedReleaseNotice(languages ...string) string {
	_, locale := language.MatchStrings(playbackErrorLocaleMatcher, languages...)
	return unreleasedText[locale].unconfirmed
}

func unreleasedMessage(err error, locale int) string {
	var release *UnreleasedError
	if errors.As(err, &release) && release.Title != "" {
		if release.Date.IsZero() {
			return release.Title + " · " + unreleasedText[locale].unconfirmed
		}
		date := releaseDateText(release.Date, locale)
		if release.ExpectedDigital {
			return release.Title + " · " + fmt.Sprintf(unreleasedText[locale].expected, date)
		}
		return fmt.Sprintf(unreleasedText[locale].play, release.Title, date)
	}
	return unreleasedText[locale].unconfirmed
}

func releaseDateText(date time.Time, locale int) string {
	return date.Format(unreleasedText[locale].date)
}

// UnreleasedPlaybackError recovers the date of a viewer-visible placeholder
// when playback lookup rejects it before loading its metadata.
func (h *Host) UnreleasedPlaybackError(ctx context.Context, req ItemRequest, now time.Time, err error) error {
	if req.Key == 0 || !errors.Is(err, ErrNotFound) {
		return err
	}
	source, ok := h.Experience.(interface {
		ReleasePlaceholder(context.Context, ItemRequest) *Title
	})
	if !ok {
		return err
	}
	if t := source.ReleasePlaceholder(ctx, req); t != nil {
		if date := h.FutureRelease(ctx, *t, now); !date.IsZero() {
			return &UnreleasedError{Title: t.Title, Date: date}
		}
	}
	return err
}
