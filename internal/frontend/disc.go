package frontend

import (
	"context"
	"net/http"

	"github.com/braedonsaunders/ether/internal/disc"
)

// DiscSource binds authored playback to the release opened by the menu engine.
type DiscSource struct {
	disc.Binding
	Plan  func(context.Context, disc.PlaybackTarget, PlayIntent) (PlayPlan, error)
	Retry func(context.Context, context.Context) (DiscSource, error)
}

// DiscMenuSessions owns the live menu sessions of a mounted frontend.
type DiscMenuSessions interface {
	Feature() DiscMenusFeature
	Create(context.Context, DiscOwner, DiscSessionRequest, DiscBind) (DiscSession, error)
	Title(DiscOwner, string) (string, error)
	Poll(context.Context, DiscOwner, string, *uint64) (DiscSession, error)
	Input(context.Context, DiscOwner, string, DiscInput) (DiscSession, error)
	Delete(context.Context, DiscOwner, string)
	Asset(context.Context, string, string, string) (DiscAsset, error)
	HasSession(id string) bool
	Stream(context.Context, string, string) (http.Handler, string, error)
	Close()
}

type (
	DiscMenusFeature   = disc.DiscMenusFeature
	DiscSessionRequest = disc.DiscSessionRequest
	DiscSession        = disc.DiscSession
	DiscOwner          = disc.Owner
	DiscBind           = disc.Bind
	DiscBinding        = disc.Binding
	DiscPlaybackTarget = disc.PlaybackTarget
	DiscPlaybackPlan   = disc.PlaybackPlan
	DiscInput          = disc.DiscInput
	DiscAsset          = disc.Asset
	DiscStaleRevision  = disc.StaleRevision
	DiscViewport       = disc.Viewport
	DiscFormat         = disc.DiscFormat
	TitleDisc          = disc.TitleDisc
)

type DiscWarmMenuUnavailable = disc.WarmMenuUnavailable

type DiscNavigationNotReady = disc.NavigationNotReady

const (
	DiscDVD  = disc.DVD
	DiscHDMV = disc.HDMV
	DiscBDJ  = disc.BDJ
)

var (
	ErrDiscNotFound              = disc.ErrNotFound
	ErrDiscUnsupported           = disc.ErrUnsupported
	ErrDiscNeedsBDJ              = disc.ErrNeedsBDJ
	ErrDiscMenuResourcesMissing  = disc.ErrMenuResourcesMissing
	ErrDiscInvalid               = disc.ErrInvalid
	ErrDiscCapacity              = disc.ErrCapacity
	ErrDiscViewerCapacity        = disc.ErrViewerCapacity
	ErrDiscBackgroundUnavailable = disc.ErrBackgroundUnavailable
)
