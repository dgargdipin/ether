package core

import (
	"context"
	"time"
)

type publishedAvailabilityKey struct{}
type publishedShowPageKey struct{}

// WithPublishedAvailability keeps a browse response on the same published
// availability evidence as its SQL page, including during DTO decoration.
func WithPublishedAvailability(ctx context.Context) context.Context {
	return context.WithValue(ctx, publishedAvailabilityKey{}, true)
}

func PublishedAvailability(ctx context.Context) bool {
	on, _ := ctx.Value(publishedAvailabilityKey{}).(bool)
	return on
}

// PublishedShowPage names the candidate shows of a bounded catalogue page.
// An evidence reader can use them to batch the page's subsequent point reads.
type PublishedShowPage struct {
	Titles []Title
}

// WithPublishedShowPage makes a page's series available to the published
// evidence reader while the caller walks them in order.
func WithPublishedShowPage(ctx context.Context, titles []Title) context.Context {
	if !PublishedAvailability(ctx) {
		return ctx
	}
	var shows []Title
	for _, title := range titles {
		if title.Type == TypeShow && title.Key.Kind() == KindShow && !title.Adult {
			shows = append(shows, title)
		}
	}
	if len(shows) < 2 {
		return ctx
	}
	return context.WithValue(ctx, publishedShowPageKey{}, &PublishedShowPage{Titles: shows})
}

// PublishedShowPageFrom returns the page registered on ctx, if any.
func PublishedShowPageFrom(ctx context.Context) *PublishedShowPage {
	page, _ := ctx.Value(publishedShowPageKey{}).(*PublishedShowPage)
	return page
}

// PublishedDiscoveryEvidence is the stored gate and home-release evidence for
// one key. Its consumer still applies the title's release dates and policy.
type PublishedDiscoveryEvidence struct {
	Admitted     bool
	HomeChecked  bool
	HomeReleased time.Time
	HomeObserved bool
}
