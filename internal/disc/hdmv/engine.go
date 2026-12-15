package hdmv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/hdmv/ig"
	"github.com/braedonsaunders/ether/internal/iso"
)

var _ disc.Engine = (*Engine)(nil)
var _ disc.Advancer = (*Engine)(nil)

// Engine translates VM playback selections and graphics into Vela states.
type Engine struct {
	disc  disc.Disc
	vm    *VM
	timer *time.Timer

	playlists    map[uint32]timeline
	timeline     timeline
	sequence     uint64
	menu         *menuState
	scene        *disc.MenuScene
	plan         disc.PlaybackPlan
	menuBg       *disc.MenuBackground
	menuAudio    *disc.MenuAudio
	item         int
	startTicks   int64
	startTime    time.Time
	still        bool
	finished     bool
	igKey        igRef
	sounds       *ig.SoundData
	soundsLoaded bool
	autoActions  int
}

func New() disc.Engine { return &Engine{} }

func (e *Engine) Start(ctx context.Context, d disc.Disc) (disc.DiscState, error) {
	e.disc = d
	indexData, err := e.readMetadata(ctx, "BDMV/index.bdmv", "BDMV/BACKUP/index.bdmv")
	if err != nil {
		return disc.DiscState{}, err
	}
	index, err := ParseIndex(indexData)
	if err != nil {
		return disc.DiscState{}, err
	}
	mobjData, err := e.readMetadata(ctx, "BDMV/MovieObject.bdmv", "BDMV/BACKUP/MovieObject.bdmv")
	if err != nil {
		return disc.DiscState{}, err
	}
	objects, err := ParseMovieObjects(mobjData)
	if err != nil {
		return disc.DiscState{}, err
	}
	e.vm = NewVM(index, objects)
	if language := languageCode(d.Request.Language); language != 0 {
		e.vm.PSR[16], e.vm.PSR[17], e.vm.PSR[18] = language, language, language
	}
	e.playlists = make(map[uint32]timeline)
	if d.Request.Start == "topMenu" {
		if err := e.startAtTopMenu(ctx, index, objects); err != nil {
			return disc.DiscState{}, err
		}
		return e.publish(ctx)
	}
	title := uint32(FirstPlayTitle)
	if !index.FirstPlay.Present() {
		if index.TopMenu.Present() {
			title = TopMenuTitle
		} else {
			title = 1
		}
	}
	if err := e.vm.Start(ctx, title); err != nil {
		return disc.DiscState{}, err
	}
	return e.publish(ctx)
}

const (
	// An insertion sequence that has not reached the top menu after this many
	// playlists, or that starts a playlist longer than introTicks, is treated
	// as content rather than intro material.
	maxIntroPlaylists = 16
	introTicks        = 5 * 60 * ticksPerSecond
)

// startAtTopMenu opens the disc at its top menu the way a player does when
// the viewer skips the insertion sequence: First Play still runs, so the
// disc's own register setup (for example "warning shown" and "play the menu
// intro" flags) is in place, and its short intro playlists count as played.
// Discs commonly gate titles on those registers; entering the top menu
// without them sends a chapter selection back through the warning and menu.
func (e *Engine) startAtTopMenu(ctx context.Context, index *Index, objects []MovieObject) error {
	language := [3]uint32{e.vm.PSR[16], e.vm.PSR[17], e.vm.PSR[18]}
	if index.FirstPlay.Type == ObjectHDMV && index.FirstPlay.Present() {
		if err := e.vm.Start(ctx, FirstPlayTitle); err == nil {
			for range maxIntroPlaylists {
				if e.vm.ended || e.vm.PSR[psrTitle] == TopMenuTitle {
					break
				}
				selection, playing := e.vm.Playback()
				if !playing {
					break
				}
				t, err := e.getTimeline(ctx, selection.Playlist)
				if err != nil || t.length() > introTicks {
					break
				}
				if err := e.vm.PlaybackFinished(ctx); err != nil {
					break
				}
			}
			if !e.vm.ended && e.vm.PSR[psrTitle] == TopMenuTitle {
				return nil
			}
			// Content or an unbounded loop: keep First Play's registers and
			// enter the top menu as the Top Menu key would.
			e.vm.saved = nil
			e.vm.resetBackup()
			e.vm.deadline = time.Time{}
			if err := e.vm.enterTitle(TopMenuTitle); err == nil {
				if err := e.vm.run(ctx, nil, false); err == nil {
					return nil
				}
			}
		}
		// A First Play that cannot run here (BD-J transfer, broken program)
		// leaves the top menu with fresh registers, as before.
		e.vm = NewVM(index, objects)
		e.vm.PSR[16], e.vm.PSR[17], e.vm.PSR[18] = language[0], language[1], language[2]
	}
	return e.vm.Start(ctx, TopMenuTitle)
}

func (e *Engine) Input(ctx context.Context, input disc.DiscInput) (disc.DiscState, error) {
	defer e.schedule()
	if e.vm == nil {
		return disc.DiscState{}, fmt.Errorf("hdmv: session has not started")
	}
	position := e.position()
	if seconds, ok := input.PlaybackPosition(); ok && e.plan != nil {
		position = e.timeline.secondsToTicks(seconds)
		e.startTicks, e.startTime = position, time.Now()
	}
	e.autoActions = 0
	stopped := input.Action == "playback" && input.Event == "stopped"
	var graphicsChanged bool
	if e.plan != nil && !stopped {
		before := e.item
		e.updatePlayerStatus(position)
		if before != e.item {
			selection, _ := e.vm.Playback()
			ref, err := e.interactiveStream(selection.Playlist)
			if err != nil {
				return disc.DiscState{}, err
			}
			graphicsChanged = ref != e.igKey
			if graphicsChanged {
				e.scene = nil
				if err := e.loadMenu(ctx, ref, false); err != nil {
					return disc.DiscState{}, err
				}
			}
		}
	}
	if graphicsChanged && (input.Action == "select" || input.Action == "activate" || input.Action == "pointer") {
		return e.publish(ctx)
	}
	switch {
	case input.Action == "key" && input.Key == "topMenu":
		if !e.canTopMenu() {
			return disc.DiscState{}, nil
		}
		if err := e.vm.TopMenu(ctx, position); err != nil {
			return disc.DiscState{}, err
		}
	case input.Action == "key" && (input.Key == "popupMenu" || input.Key == "back"):
		if e.menu == nil || !e.menu.composition.popup || (input.Key == "back" && !e.menu.visible) {
			return disc.DiscState{}, nil
		}
		if e.menu.visible {
			if e.prohibits(ig.UOPopupOff) {
				return disc.DiscState{}, nil
			}
			e.menu.visible = false
		} else {
			if e.prohibits(ig.UOPopupOn) {
				return disc.DiscState{}, nil
			}
			e.openMenu()
		}
	case stopped || (input.Action == "key" && input.Key == "stop"):
		if !stopped && e.prohibits(ig.UOStop) {
			return disc.DiscState{}, nil
		}
		e.vm.clearPlayback()
		e.vm.ended = true
		e.vm.deadline = time.Time{}
	case input.Action == "playback" && input.Event == "ended":
		if e.still {
			e.finished = true
			return disc.DiscState{}, nil
		}
		if err := e.vm.PlaybackFinished(ctx); err != nil {
			return disc.DiscState{}, err
		}
	default:
		changed, err := e.menuInput(ctx, input)
		if err != nil || (!changed && !graphicsChanged) {
			return disc.DiscState{}, err
		}
	}
	return e.publish(ctx)
}

func (e *Engine) Close() error {
	if e.timer != nil {
		e.timer.Stop()
	}
	return nil
}

func (e *Engine) Advance(ctx context.Context) (disc.DiscState, error) {
	defer e.schedule()
	now := time.Now()
	before, item := e.vm.sequence, e.item
	e.updatePlayerStatus(e.position())
	if err := e.vm.Advance(ctx, now); err != nil {
		return disc.DiscState{}, err
	}
	if before != e.vm.sequence || item != e.item {
		return e.publish(ctx)
	}
	m := e.menu
	if m == nil || !m.visible {
		return disc.DiscState{}, nil
	}
	if !m.compositionDeadline.IsZero() && !now.Before(m.compositionDeadline) {
		m.visible = false
		return e.publish(ctx)
	}
	if m.autoPending {
		m.autoPending = false
		if e.autoActions >= 64 {
			return disc.DiscState{}, fmt.Errorf("hdmv: automatic button action budget exceeded")
		}
		e.autoActions++
		if err := e.runButton(ctx, m.button(uint16(e.vm.PSR[PSRButton])), true); err != nil {
			return disc.DiscState{}, err
		}
		return e.publish(ctx)
	}
	if !m.selectionDeadline.IsZero() && !now.Before(m.selectionDeadline) {
		m.selectionDeadline = time.Time{}
		if m.page != nil {
			id := m.page.auto
			if id == 0 {
				id = uint16(e.vm.PSR[PSRButton])
			}
			if err := e.runButton(ctx, m.button(id), true); err != nil {
				return disc.DiscState{}, err
			}
			return e.publish(ctx)
		}
	}
	return disc.DiscState{}, nil
}

func (e *Engine) schedule() {
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
	if e.disc.Notify == nil || e.vm == nil || e.vm.ended {
		return
	}
	next := e.vm.deadline
	if e.plan != nil && !e.still && e.item+1 < len(e.timeline.playlist.PlayItems) {
		toNext := e.timeline.starts[e.item+1] - e.position()
		boundary := time.Now().Add(time.Duration(toNext) * time.Second / ticksPerSecond)
		if next.IsZero() || boundary.Before(next) {
			next = boundary
		}
	}
	if e.menu != nil && e.menu.visible {
		if e.menu.autoPending {
			next = time.Now()
		}
		for _, candidate := range []time.Time{e.menu.compositionDeadline, e.menu.selectionDeadline} {
			if !candidate.IsZero() && (next.IsZero() || candidate.Before(next)) {
				next = candidate
			}
		}
	}
	if !next.IsZero() {
		e.timer = time.AfterFunc(time.Until(next), e.disc.Notify)
	}
}

func (e *Engine) position() int64 {
	if e.plan == nil || e.still {
		return e.startTicks
	}
	return min(e.timeline.length(), e.startTicks+time.Since(e.startTime).Microseconds()*ticksPerSecond/1_000_000)
}

func (e *Engine) setStill(still bool) {
	e.startTicks, e.startTime = e.position(), time.Now()
	e.still = still
	if e.menuAudio != nil {
		audio := *e.menuAudio
		audio.Loop = !still
		e.menuAudio = &audio
	}
}

func (e *Engine) updatePlayerStatus(position int64) {
	if e.plan != nil {
		e.item = e.timeline.itemAt(position)
		e.timeline.updateStatus(e.vm, e.item, position)
	}
}

func (e *Engine) publish(ctx context.Context) (disc.DiscState, error) {
	defer e.schedule()
	selection, playing := e.vm.Playback()
	if !playing {
		e.plan, e.menu, e.scene, e.menuBg, e.menuAudio = nil, nil, nil, nil, nil
		return disc.DiscState{Mode: disc.Ended, Reason: "stopped"}, nil
	}
	newPlayback := e.sequence != e.vm.sequence
	if newPlayback {
		t, err := e.getTimeline(ctx, selection.Playlist)
		if err != nil {
			return disc.DiscState{}, err
		}
		item, ticks, err := t.locate(selection)
		if err != nil {
			return disc.DiscState{}, err
		}
		e.plan, e.menuBg, e.menuAudio, e.timeline, e.item = nil, nil, nil, t, item
		e.startTicks = ticks
		e.still, e.finished = false, false
		e.vm.PSR[psrPlaylist] = selection.Playlist
		t.updateStatus(e.vm, item, ticks)
		// Interactive effects belong to the composition being replaced.
		e.vm.graphics = e.vm.graphics[:0]
	} else {
		e.updateGraphics()
	}
	if e.finished && !e.still {
		if err := e.vm.PlaybackFinished(ctx); err != nil {
			return disc.DiscState{}, err
		}
		return e.publish(ctx)
	}

	ref, err := e.interactiveStream(selection.Playlist)
	if err != nil {
		return disc.DiscState{}, err
	}
	if newPlayback || ref != e.igKey {
		if err := e.loadMenu(ctx, ref, newPlayback); err != nil {
			return disc.DiscState{}, err
		}
	}
	if newPlayback {
		playlist := int(selection.Playlist)
		background := e.menu != nil && e.menu.visible && e.menu.page != nil && !e.menu.composition.popup
		target := disc.PlaybackTarget{
			Playlist: &playlist, StartSeconds: float64(e.startTicks) / ticksPerSecond,
			Menu: background,
		}
		for _, item := range e.timeline.playlist.PlayItems {
			target.BluRayPlayItems = append(target.BluRayPlayItems, disc.BluRayPlayItem{Clip: item.ClipName, STCID: item.STCID, InTime: item.InTime, OutTime: item.OutTime})
		}
		plan, err := e.disc.Playback(ctx, target)
		if err != nil {
			if background && errors.Is(err, disc.ErrBackgroundUnavailable) {
				if bg, audio, ok := e.fallbackMenuBackground(ctx, target); ok {
					e.plan, e.menuBg, e.menuAudio = nil, bg, audio
					e.startTime, e.sequence = time.Now(), e.vm.sequence
				} else {
					return disc.DiscState{}, err
				}
			} else {
				return disc.DiscState{}, err
			}
		} else {
			if plan == nil {
				return disc.DiscState{}, fmt.Errorf("hdmv: empty playback plan for playlist %d", playlist)
			}
			if len(e.timeline.chapters) > 0 {
				plan = maps.Clone(plan)
				plan["chapters"] = e.timeline.wireChapters()
			}
			e.plan, e.menuBg, e.menuAudio = plan, nil, nil
			e.startTime, e.sequence = time.Now(), e.vm.sequence
		}
	}
	title := &disc.DiscTitle{Number: int(e.vm.PSR[psrTitle]), Chapters: len(e.timeline.chapters)}
	if e.menu != nil && e.menu.visible && e.menu.page != nil {
		focus := uint16(e.vm.PSR[PSRButton])
		scene, err := e.menu.composition.render(e.menu.page.id, focus, e.menu.valid)
		if err != nil {
			return disc.DiscState{}, err
		}
		scene.ID = fmt.Sprintf("%05d-%s-%04x-%d", selection.Playlist, ref.clip, ref.pid, e.menu.page.id)
		scene.Overlay = e.menu.composition.popup
		if !scene.Overlay {
			if e.menuBg != nil {
				scene.Background = e.menuBg
				scene.Audio = e.menuAudio
			} else {
				loop := !e.still
				scene.Background = &disc.MenuBackground{Kind: "video", Plan: e.plan, Loop: &loop}
			}
		}
		e.scene = scene
		return disc.DiscState{Mode: disc.Scene, Scene: scene, Title: title}, nil
	}
	if e.plan == nil {
		playlist := int(selection.Playlist)
		plan, err := e.disc.Playback(ctx, disc.PlaybackTarget{
			Playlist: &playlist, StartSeconds: float64(e.position()) / ticksPerSecond,
		})
		if err != nil {
			return disc.DiscState{}, err
		}
		if plan == nil {
			return disc.DiscState{}, fmt.Errorf("hdmv: empty playback plan for playlist %d", playlist)
		}
		if len(e.timeline.chapters) > 0 {
			plan = maps.Clone(plan)
			plan["chapters"] = e.timeline.wireChapters()
		}
		e.plan, e.menuBg, e.menuAudio, e.startTime = plan, nil, nil, time.Now()
	}
	e.scene = nil
	return disc.DiscState{
		Mode: disc.Play, Plan: e.plan, Title: title,
		Menus: &disc.DiscMenus{Top: e.canTopMenu(), Popup: e.menu != nil && e.menu.composition.popup && !e.prohibits(ig.UOPopupOn)},
	}, nil
}

type igRef struct {
	playlist uint32
	clip     string
	pid      uint16
}

func (e *Engine) interactiveStream(id uint32) (igRef, error) {
	pl := e.timeline.playlist
	streams := pl.IGStreams[e.item]
	ref := igRef{playlist: id}
	number := e.vm.PSR[psrIG]
	if number == 0 || number > uint32(len(streams)) {
		return ref, nil
	}
	stream := streams[number-1]
	ref.pid = stream.PID
	if stream.Type == 1 {
		ref.clip = pl.PlayItems[e.item].ClipName
		return ref, nil
	}
	if int(stream.SubPath) < len(pl.SubPaths) {
		items := pl.SubPaths[stream.SubPath].Items
		if int(stream.SubClip) < len(items) && len(items[stream.SubClip].Clips) > 0 {
			ref.clip = items[stream.SubClip].Clips[0]
			return ref, nil
		}
	}
	return ref, fmt.Errorf("hdmv: unavailable IG subpath %d clip %d for PlayItem %d", stream.SubPath, stream.SubClip, e.item)
}

func (e *Engine) getTimeline(ctx context.Context, id uint32) (timeline, error) {
	if t, ok := e.playlists[id]; ok {
		return t, nil
	}
	if id > 99999 {
		return timeline{}, fmt.Errorf("hdmv: playlist %d is out of range", id)
	}
	name := fmt.Sprintf("%05d.mpls", id)
	data, err := e.readMetadata(ctx, "BDMV/PLAYLIST/"+name, "BDMV/BACKUP/PLAYLIST/"+name)
	if err != nil {
		return timeline{}, err
	}
	pl, err := iso.ParseMPLSNavigation(data)
	if err != nil {
		return timeline{}, fmt.Errorf("hdmv: playlist %s: %w", name, err)
	}
	t := newTimeline(pl)
	if len(e.playlists) >= 32 {
		clear(e.playlists)
	}
	e.playlists[id] = t
	return t, nil
}

func (e *Engine) readMetadata(ctx context.Context, path, backup string) ([]byte, error) {
	file, err := e.disc.Source.Open(ctx, path)
	if backup != "" && errors.Is(err, fs.ErrNotExist) {
		file, err = e.disc.Source.Open(ctx, backup)
	}
	if err != nil {
		return nil, fmt.Errorf("hdmv: open %s: %w", path, err)
	}
	defer file.Close()
	const maxMetadata = 4 << 20
	data, err := io.ReadAll(io.LimitReader(file, maxMetadata+1))
	if len(data) > maxMetadata {
		return nil, fmt.Errorf("hdmv: %s exceeds metadata limit", path)
	}
	return data, err
}

func languageCode(code string) uint32 {
	code = strings.ToLower(code)
	switch code {
	case "en":
		code = "eng"
	case "fr":
		code = "fra"
	case "es":
		code = "spa"
	case "de":
		code = "deu"
	case "ja":
		code = "jpn"
	case "zh":
		code = "zho"
	case "it":
		code = "ita"
	case "pt":
		code = "por"
	case "ko":
		code = "kor"
	}
	if len(code) == 3 {
		for _, c := range code {
			if c < 'a' || c > 'z' {
				return 0
			}
		}
		return uint32(code[0])<<16 | uint32(code[1])<<8 | uint32(code[2])
	}
	return 0
}

func (e *Engine) fallbackMenuBackground(ctx context.Context, target disc.PlaybackTarget) (*disc.MenuBackground, *disc.MenuAudio, bool) {
	if e.disc.MenuStill == nil || e.disc.Asset == nil {
		return nil, nil, false
	}
	contentType, data, err := e.disc.MenuStill(ctx, target)
	if err != nil || len(data) == 0 {
		return nil, nil, false
	}
	stillURL, err := e.disc.Asset(contentType, data)
	if err != nil {
		return nil, nil, false
	}
	bg := &disc.MenuBackground{Kind: "still", URL: stillURL}
	var audio *disc.MenuAudio
	if e.disc.Playback != nil {
		audioTarget := target
		audioTarget.AudioOnly = true
		if audioPlan, err := e.disc.Playback(ctx, audioTarget); err == nil {
			if u := disc.PrimaryPlanURL(audioPlan); u != "" {
				audio = &disc.MenuAudio{URL: u, Loop: !e.still}
			}
		}
	}
	return bg, audio, true
}
