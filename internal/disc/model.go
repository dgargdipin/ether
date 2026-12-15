// Package disc hosts disc navigation engines and the Vela disc menu protocol.
package disc

import (
	"fmt"
	"math"
)

// PlaybackPlan is the ordinary Vela wire plan provided by the playback broker.
type PlaybackPlan = map[string]any

type DiscFormat string

const (
	DVD  DiscFormat = "dvd"
	HDMV DiscFormat = "hdmv"
	BDJ  DiscFormat = "bdj"
)

type DiscMenusFeature struct {
	Available bool         `json:"available"`
	Reason    string       `json:"reason,omitempty"`
	Version   int          `json:"version"`
	Formats   []DiscFormat `json:"formats"`
}

type TitleDisc struct {
	VersionID  string     `json:"versionId,omitempty"`
	Format     string     `json:"format"`
	Menus      string     `json:"menus"`
	MenuFormat DiscFormat `json:"menuFormat,omitempty"`
}

type Viewport struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type DiscSessionRequest struct {
	IdempotencyKey string   `json:"idempotencyKey"`
	TitleID        string   `json:"titleId"`
	VersionID      string   `json:"versionId,omitempty"`
	Start          string   `json:"start"`
	Viewport       Viewport `json:"viewport"`
	Pointer        bool     `json:"pointer"`
	Language       string   `json:"language,omitempty"`
	// FormatHint lets a frontend project the selected offer onto the preparing
	// revision. It is not accepted from the wire and the prepared binding
	// replaces it with the detected engine format.
	FormatHint DiscFormat `json:"-"`
	ClientID   string     `json:"-"`
	// StartTitle is set only when an HDMV session transfers control to a
	// numbered BD-J title. It is never accepted from the wire.
	StartTitle *uint16 `json:"-"`
}

// BDJTransferError reports an authored HDMV title transfer that must continue
// in the Blu-ray Java engine.
type BDJTransferError struct {
	Title  uint16
	Object string
}

func (e *BDJTransferError) Error() string {
	return fmt.Sprintf("hdmv: title %d transfers control to BD-J object %q", e.Title, e.Object)
}

type DiscSession struct {
	ID       string     `json:"id"`
	TitleID  string     `json:"titleId"`
	Format   DiscFormat `json:"format"`
	Revision uint64     `json:"revision"`
	State    DiscState  `json:"state"`
	Title    *DiscTitle `json:"title,omitempty"`
}

// DiscTitle carries the chapter count. Chapter positions are on the
// playlist-relative PlaybackPlan timeline.
type DiscTitle struct {
	Number   int    `json:"number"`
	Chapters int    `json:"chapters"`
	Name     string `json:"name,omitempty"`
}

type Mode string

const (
	Scene  Mode = "scene"
	Stream Mode = "stream"
	Play   Mode = "play"
	Ended  Mode = "ended"
)

// DiscState is discriminated by Mode. Title is projected onto DiscSession.
type DiscState struct {
	Mode         Mode           `json:"mode"`
	Scene        *MenuScene     `json:"scene,omitempty"`
	Stream       *DiscStream    `json:"stream,omitempty"`
	Plan         PlaybackPlan   `json:"plan,omitempty"`
	Menus        *DiscMenus     `json:"menus,omitempty"`
	Reason       string         `json:"reason,omitempty"`
	Message      string         `json:"message,omitempty"`
	Preparing    bool           `json:"preparing,omitempty"`
	ProgressHint string         `json:"progressHint,omitempty"`
	Progress     *float64       `json:"progress,omitempty"`
	Error        map[string]any `json:"error,omitempty"`
	Title        *DiscTitle     `json:"-"`

	NavigationReady bool `json:"navigationReady"`

	// PreparationError is projected into Error by the protocol frontend. It is
	// deliberately not placed on the wire so each frontend can preserve its
	// established error codes, messages and retry policy.
	PreparationError error `json:"-"`
}

type DiscMenus struct {
	Top   bool `json:"top"`
	Popup bool `json:"popup"`
}

type Rect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

type Sprite struct {
	Atlas  string        `json:"atlas"`
	Frames []SpriteFrame `json:"frames"`
	Loop   bool          `json:"loop"`
}

type SpriteFrame struct {
	Rect       Rect `json:"rect"`
	DurationMS int  `json:"durationMs"`
}

type MenuScene struct {
	ID         string            `json:"id"`
	Width      int               `json:"width"`
	Height     int               `json:"height"`
	Aspect     string            `json:"aspect"`
	Overlay    bool              `json:"overlay"`
	Background *MenuBackground   `json:"background,omitempty"`
	Audio      *MenuAudio        `json:"audio,omitempty"`
	Layers     []MenuLayer       `json:"layers"`
	Buttons    []MenuButton      `json:"buttons"`
	Focus      string            `json:"focus,omitempty"`
	Sounds     map[string]string `json:"sounds,omitempty"`
}

type MenuBackground struct {
	Kind  string       `json:"kind"`
	Plan  PlaybackPlan `json:"plan,omitempty"`
	Loop  *bool        `json:"loop,omitempty"`
	Still string       `json:"still,omitempty"`
	URL   string       `json:"url,omitempty"`
}

type MenuAudio struct {
	URL  string `json:"url"`
	Loop bool   `json:"loop"`
}

type MenuLayer struct {
	ID     string `json:"id"`
	Rect   Rect   `json:"rect"`
	Sprite Sprite `json:"sprite"`
}

type MenuButton struct {
	ID            string     `json:"id"`
	Rect          Rect       `json:"rect"`
	Normal        *Sprite    `json:"normal,omitempty"`
	Selected      *Sprite    `json:"selected,omitempty"`
	Activated     *Sprite    `json:"activated,omitempty"`
	Neighbours    Neighbours `json:"neighbours"`
	AutoActivate  bool       `json:"autoActivate,omitempty"`
	Disabled      bool       `json:"disabled,omitempty"`
	SelectSound   string     `json:"selectSound,omitempty"`
	ActivateSound string     `json:"activateSound,omitempty"`
	Number        int        `json:"number,omitempty"`
	Label         string     `json:"label,omitempty"`
}

type Neighbours struct {
	Up    string `json:"up,omitempty"`
	Down  string `json:"down,omitempty"`
	Left  string `json:"left,omitempty"`
	Right string `json:"right,omitempty"`
}

type DiscStream struct {
	Plan    PlaybackPlan `json:"plan"`
	Width   int          `json:"width"`
	Height  int          `json:"height"`
	Pointer bool         `json:"pointer"`
	// Touch is present when the negotiated BD-J runtime reports touch outcomes.
	Touch *DiscTouchState `json:"touch,omitempty"`
}

// DiscTouchState describes the latest authored targets and completed tap.
type DiscTouchState struct {
	PlaneWidth         int      `json:"planeWidth"`
	PlaneHeight        int      `json:"planeHeight"`
	Targets            []Rect   `json:"targets,omitempty"`
	PointerUnsupported bool     `json:"pointerUnsupported"`
	LastTap            *DiscTap `json:"lastTap,omitempty"`
}

type DiscTap struct {
	Number   uint64          `json:"number"`
	Strategy DiscTapStrategy `json:"strategy"`
}

type DiscTapStrategy string

const (
	TapPointer        DiscTapStrategy = "pointer"
	TapFocusComponent DiscTapStrategy = "focus-component"
	TapFocusWalk      DiscTapStrategy = "focus-walk"
	TapUnsupported    DiscTapStrategy = "unsupported"
)

type DiscKey string

type DiscInput struct {
	IdempotencyKey string  `json:"idempotencyKey"`
	Revision       uint64  `json:"revision"`
	Action         string  `json:"action"`
	Button         string  `json:"button,omitempty"`
	Key            DiscKey `json:"key,omitempty"`
	// Pointer coordinates are normalized to the displayed picture after fitting it in the view.
	X               *float64 `json:"x,omitempty"`
	Y               *float64 `json:"y,omitempty"`
	Kind            string   `json:"kind,omitempty"`
	Event           string   `json:"event,omitempty"`
	PositionSeconds *float64 `json:"positionSeconds,omitempty"`
}

// PlaybackPosition returns the optional native playback position carried by
// key and playback inputs. Zero is a valid position after a seek.
func (in DiscInput) PlaybackPosition() (float64, bool) {
	if (in.Action != "key" && in.Action != "playback") || in.PositionSeconds == nil {
		return 0, false
	}
	seconds := *in.PositionSeconds
	return seconds, seconds >= 0 && !math.IsInf(seconds, 0)
}
