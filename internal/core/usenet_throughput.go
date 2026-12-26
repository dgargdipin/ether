package core

import (
	"context"
	"errors"
)

// UsenetThroughputRoute describes how a playback fetch may borrow capacity.
// The provider router still chooses a pool and admits the request normally.
type UsenetThroughputRoute struct {
	PreferBackup  bool
	Starting      bool // the router can start with the first available tier
	AllowBackfill bool
	AllowBlock    bool
	UseBackup     func(primary, backup string, tier UsenetAssistTier) bool
	// Consult on dispatch, including hedges started after the original route.
	PrimaryOnly func() bool
}

type UsenetAssistTier uint8

const (
	UsenetAssistRegular UsenetAssistTier = iota
	UsenetAssistBackfill
	UsenetAssistMetered
)

type usenetThroughputRouteKey struct{}

func WithUsenetThroughputRoute(ctx context.Context, route UsenetThroughputRoute) context.Context {
	return context.WithValue(ctx, usenetThroughputRouteKey{}, route)
}

func UsenetThroughputRouteFrom(ctx context.Context) UsenetThroughputRoute {
	route, _ := ctx.Value(usenetThroughputRouteKey{}).(UsenetThroughputRoute)
	return route
}

// UsenetThroughputEvent is a change in backup usage for the current play.
type UsenetThroughputEvent struct {
	Recovered       bool
	Ineffective     bool
	DeliveredBefore float64 // bytes per second
	Delivered       float64 // bytes per second
	Needed          float64 // bytes per second
}

// UsenetPlaybackDemand is attached to playback reads. EncoderSpeed is the
// encoder's input consumption in media seconds per wall-clock second.
type UsenetPlaybackDemand struct {
	EncoderSpeed func() float64
	Report       func(UsenetThroughputEvent)
}

type usenetPlaybackDemandKey struct{}

func WithUsenetPlaybackDemand(ctx context.Context, demand UsenetPlaybackDemand) context.Context {
	return context.WithValue(ctx, usenetPlaybackDemandKey{}, demand)
}

func UsenetPlaybackDemandFrom(ctx context.Context) UsenetPlaybackDemand {
	demand, _ := ctx.Value(usenetPlaybackDemandKey{}).(UsenetPlaybackDemand)
	return demand
}

// ErrUnmeteredArticleUnavailable leaves release health undecided when a cache
// fill checked only providers that do not use a block account.
var ErrUnmeteredArticleUnavailable = errors.New("article unavailable from regular Usenet providers")

type usenetCacheFillKey struct{}

func WithUsenetCacheFill(ctx context.Context) context.Context {
	return context.WithValue(ctx, usenetCacheFillKey{}, true)
}

func IsUsenetCacheFill(ctx context.Context) bool {
	return ctx.Value(usenetCacheFillKey{}) == true
}
