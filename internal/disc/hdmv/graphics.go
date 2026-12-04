package hdmv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/hdmv/ig"
)

func (e *Engine) loadMenu(ctx context.Context, ref igRef, reset bool) error {
	if ref == e.igKey && !reset {
		return nil
	}
	if ref.clip == "" {
		e.menu, e.igKey = nil, ref
		return nil
	}
	if len(ref.clip) != 5 {
		return fmt.Errorf("hdmv: invalid IG clip identifier %q", ref.clip)
	}
	for _, c := range ref.clip {
		if c < '0' || c > '9' {
			return fmt.Errorf("hdmv: invalid IG clip identifier %q", ref.clip)
		}
	}
	f, err := e.disc.Source.Open(ctx, ig.ClipPath(ref.clip))
	if err != nil {
		return err
	}
	defer f.Close()
	// Initial ICS/PDS/ODS are normally near the start of a menu clip.
	// Bound the read so a feature-length mux cannot stall menu admission.
	const scanLimit = 64 << 20
	stream, err := ig.DemuxPID(io.LimitReader(contextReader{ctx, f}, scanLimit), ref.pid)
	if err != nil {
		return err
	}
	var set *ig.DisplaySet
	pts := int64(e.vm.PSR[psrTime]) * 2
	inMux := e.timeline.playlist.PlayItems[e.item].ClipName == ref.clip
	for _, candidate := range stream.DisplaySets {
		if len(candidate.Pages) == 0 {
			continue
		}
		if set == nil || (inMux && candidate.PTS >= 0 && candidate.PTS <= pts) {
			set = candidate
		}
	}
	if set == nil {
		return fmt.Errorf("hdmv: no interactive composition for clip %s PID %04x", ref.clip, ref.pid)
	}
	if !e.soundsLoaded {
		data, err := e.readMetadata(ctx, ig.SoundBDMVPath, "")
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err == nil {
			e.sounds, err = ig.ParseSoundBDMV(data)
			if err != nil {
				return err
			}
		}
		e.soundsLoaded = true
	}
	e.menu, e.igKey = &menuState{composition: convertMenu(set, e.sounds, e.disc.Asset, pts)}, ref
	if !e.menu.composition.popup {
		e.openMenu()
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func convertMenu(set *ig.DisplaySet, sounds *ig.SoundData, assets ig.AssetFunc, pts int64) *menuComposition {
	composition := &menuComposition{popup: set.Popup()}
	if set.StreamModel == 0 {
		composition.timeout = ptsDelay(set.CompositionTimeoutPTS, max(pts, set.PTS))
		composition.selectionTimeout = ptsDelay(set.SelectionTimeoutPTS, max(pts, set.PTS))
	}
	if composition.popup && set.UserTimeoutDuration != 0 {
		composition.timeout = time.Duration(set.UserTimeoutDuration) * time.Second / 90000
	}
	for _, p := range set.Pages {
		page := menuPage{id: p.ID, focus: p.DefaultSelectedButtonIDRef, auto: p.DefaultActivatedButtonIDRef, mask: p.UOMask}
		for _, bog := range p.BOGs {
			group := buttonGroup{initial: bog.DefaultValidButtonIDRef}
			for _, b := range bog.Buttons {
				button := menuButton{
					id: b.ID, number: b.NumericSelectValue, auto: b.AutoAction,
					neighbours: [4]uint16{b.Neighbours.Upper, b.Neighbours.Lower, b.Neighbours.Left, b.Neighbours.Right},
					commands:   make([]Command, len(b.Commands)),
				}
				for i, raw := range b.Commands {
					button.commands[i] = DecodeCommand(raw)
				}
				group.buttons = append(group.buttons, button)
			}
			page.groups = append(page.groups, group)
		}
		composition.pages = append(composition.pages, page)
	}
	var cached *disc.MenuScene
	var cachedPage uint8
	var cachedButtons []uint16
	composition.render = func(page uint8, focus uint16, visible []uint16) (*disc.MenuScene, error) {
		if cached == nil || cachedPage != page || !slices.Equal(cachedButtons, visible) {
			enabled := make(map[int]uint16, len(visible))
			for n, button := range visible {
				enabled[n] = button
			}
			rendered, err := ig.RenderPage(set, page, ig.RenderOptions{EnabledButton: enabled, Sounds: sounds, Assets: assets})
			if err != nil {
				return nil, err
			}
			for i := range rendered.Scene.Buttons {
				b := &rendered.Scene.Buttons[i]
				strip := func(s string) string {
					id, err := ig.ParseButtonIDString(s)
					if err != nil || !slices.Contains(visible, id) {
						return ""
					}
					return s
				}
				b.Neighbours.Up = strip(b.Neighbours.Up)
				b.Neighbours.Down = strip(b.Neighbours.Down)
				b.Neighbours.Left = strip(b.Neighbours.Left)
				b.Neighbours.Right = strip(b.Neighbours.Right)
			}
			cached, cachedPage, cachedButtons = &rendered.Scene, page, slices.Clone(visible)
		}
		scene := *cached
		scene.Focus = ""
		if focus != noButton {
			scene.Focus = ig.ButtonIDString(focus)
		}
		return &scene, nil
	}
	return composition
}

func ptsDelay(deadline, pts int64) time.Duration {
	if deadline <= 0 || deadline == (1<<33)-1 {
		return 0
	}
	const period = 1 << 33
	delay := (deadline - pts) % period
	if delay < -period/2 {
		delay += period
	}
	// An elapsed timeout must run on the next advance.
	return max(time.Nanosecond, time.Duration(delay)*time.Second/90000)
}
