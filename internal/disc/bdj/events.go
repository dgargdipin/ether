package bdj

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/bdj/stream"
)

func (p *process) read(r io.Reader) error {
	var sequence uint64
	var ready bool
	for {
		kind, data, err := readFrame(r)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		var notify event
		switch kind {
		case readyFrame:
			if ready || len(data) != 0 {
				return errors.New("invalid BD-J ready frame")
			}
			ready = true
			close(p.ready)
		case pongFrame:
			if !ready || len(data) != 0 {
				return errors.New("invalid BD-J heartbeat")
			}
			select {
			case p.pong <- struct{}{}:
			default:
			}
		case blockFrame:
			blocks, err := readBlocks(p.source, p.sourceSize, data)
			if err != nil {
				return err
			}
			if err := p.send(p.ctx, blockReply, blocks); err != nil {
				return err
			}
		case vfsOpenFrame, vfsReadFrame, vfsCloseFrame, vfsDirFrame:
			if p.virtual == nil {
				return errors.New("unexpected BD-J virtual disc request")
			}
			reply, err := p.virtual.handle(p.ctx, kind, data)
			if err != nil {
				return err
			}
			if err := p.send(p.ctx, blockReply, reply); err != nil {
				return err
			}
		case overlayFrame:
			upd, err := readOverlay(data)
			if err != nil {
				return err
			}
			sequence++
			upd.Seq = sequence
			upd.ProducedAt = time.Now()
			notify.overlay = &upd
		case navigationFrame:
			ev, err := readNavigation(data)
			if err != nil {
				return err
			}
			notify.media = &ev
		case touchFrame:
			if !ready {
				return errors.New("BD-J touch frame before ready")
			}
			touch, err := readTouch(data)
			if err != nil {
				return err
			}
			notify.touch = &touch
		case statsFrame:
			if len(data) != 8 {
				return errors.New("invalid BD-J stats frame")
			}
			p.peakRSS = le.Uint64(data)
		case errorFrame:
			return fmt.Errorf("native BD-J sidecar: %q", data)
		default:
			return fmt.Errorf("unknown BD-J frame %d", kind)
		}
		if notify.overlay == nil && notify.media == nil && notify.touch == nil {
			continue
		}
		select {
		case p.events <- notify:
		case <-p.ctx.Done():
			return p.ctx.Err()
		default:
			return errors.New("BD-J stream consumer fell behind")
		}
	}
}

func readOverlay(data []byte) (stream.OverlayUpdate, error) {
	var upd stream.OverlayUpdate
	if len(data) < 18 || data[1] > 1 {
		return upd, errors.New("invalid BD-J overlay header")
	}
	rect := disc.Rect{
		X: int(le.Uint16(data[2:])), Y: int(le.Uint16(data[4:])),
		Width: int(le.Uint16(data[6:])), Height: int(le.Uint16(data[8:])),
	}
	if rect.X+rect.Width > maxWidth || rect.Y+rect.Height > maxHeight {
		return upd, errors.New("invalid BD-J overlay bounds")
	}
	upd.Plane, upd.Rect = data[1], rect
	upd.PTS = int64(le.Uint64(data[10:]))
	upd.Format = stream.PixelFormatBGRA
	switch data[0] {
	case 0:
		upd.Cmd = stream.OverlayInit
		upd.CanvasWidth, upd.CanvasHeight = rect.Width, rect.Height
		if upd.CanvasWidth == 0 || upd.CanvasHeight == 0 {
			return upd, errors.New("empty BD-J overlay canvas")
		}
	case 1:
		upd.Cmd = stream.OverlayClose
	case 3:
		upd.Cmd = stream.OverlayDraw
		upd.Stride = rect.Width * 4
		upd.Pixels = data[18:]
		if upd.Stride == 0 || rect.Height == 0 || len(upd.Pixels) != upd.Stride*rect.Height {
			return upd, errors.New("invalid BD-J pixel data")
		}
		return upd, nil
	case 6:
		upd.Cmd = stream.OverlayFlush
	default:
		return upd, errors.New("unknown BD-J overlay command")
	}
	if len(data) != 18 {
		return upd, errors.New("unexpected BD-J overlay data")
	}
	return upd, nil
}

func readNavigation(data []byte) (stream.MediaEvent, error) {
	var ev stream.MediaEvent
	if len(data) != 40 {
		return ev, errors.New("invalid BD-J navigation frame")
	}
	ev.Title = int(int32(le.Uint32(data[4:])))
	if ev.Title < 0 || ev.Title == 0xffff {
		ev.Title = 0
	}
	ev.Playlist = int(int32(le.Uint32(data[8:])))
	param := le.Uint32(data[12:])
	ev.PTS = int64(le.Uint64(data[16:]))
	ev.PositionSeconds = float64(ev.PTS) / 90000
	ev.DurationSeconds = float64(le.Uint64(data[24:])) / 90000
	ev.Chapters = int(le.Uint32(data[32:]))
	flags := le.Uint32(data[36:])
	ev.TopMenu = flags&1 != 0
	ev.PopupAvailable = flags&2 != 0
	ev.MenuActive = flags&4 != 0
	switch le.Uint32(data) {
	case 5: // BD_EVENT_TITLE
		ev.Kind = stream.MediaEventTitle
	case 6, 22: // BD_EVENT_PLAYLIST, BD_EVENT_PLAYLIST_STOP
		ev.Kind = stream.MediaEventPlaylist
	case 7: // BD_EVENT_PLAYITEM
		ev.Kind, ev.PlayItem = stream.MediaEventPlayItem, int(param)
	case 10: // BD_EVENT_END_OF_TITLE
		ev.Kind = stream.MediaEventPlaybackEnd
	case 24: // BD_EVENT_SEEK: param carries the event's playlist-relative 45 kHz time.
		ev.Kind, ev.Seek = stream.MediaEventTime, true
		ev.PTS = int64(param) * 2
		ev.PositionSeconds = float64(ev.PTS) / 90000
	case 0xfffe: // effective menu controls
		ev.Kind = stream.MediaEventMenuControls
		ev.TopMenuMasked, ev.PopupMasked = flags&8 != 0, flags&16 != 0
	case 0xfffd: // native menu key result
		ev.Kind = stream.MediaEventMenuInput
		switch param >> 8 {
		case 10:
			ev.MenuKey = "topMenu"
		case 11:
			ev.MenuKey = "popupMenu"
		default:
			return ev, errors.New("unknown BD-J menu key")
		}
		ev.MenuResult = stream.MenuInputResult(param & 0xff)
	case 0xffff: // host clock
		ev.Kind = stream.MediaEventTime
	case 25, 26: // BD_EVENT_STILL, BD_EVENT_STILL_TIME
		ev.Kind = stream.MediaEventStill
		ev.StillSeconds = int(param)
		if le.Uint32(data) == 26 && param == 0 {
			ev.StillSeconds = -1
		}
	case 29: // BD_EVENT_POPUP
		ev.Kind = stream.MediaEventPopup
	case 30: // BD_EVENT_MENU
		ev.Kind = stream.MediaEventMenu
	default:
		return ev, errors.New("unknown BD-J navigation event")
	}
	return ev, nil
}

func readTouch(data []byte) (stream.TouchUpdate, error) {
	var update stream.TouchUpdate
	if len(data) < 1 || len(data) > maxTouchPayload || (len(data)-1)%8 != 0 {
		return update, errors.New("invalid BD-J touch frame")
	}
	switch data[0] {
	case 0: // Periodic target snapshot.
	case 1:
		update.Strategy = disc.TapPointer
	case 2:
		update.Strategy = disc.TapFocusComponent
	case 3:
		update.Strategy = disc.TapUnsupported
	case 4:
		update.Strategy = disc.TapFocusWalk
	default:
		return update, errors.New("invalid BD-J touch strategy")
	}
	for data = data[1:]; len(data) > 0; data = data[8:] {
		bounds := disc.Rect{
			X: int(le.Uint16(data)), Y: int(le.Uint16(data[2:])),
			Width: int(le.Uint16(data[4:])), Height: int(le.Uint16(data[6:])),
		}
		if bounds.Width == 0 || bounds.Height == 0 ||
			bounds.X+bounds.Width > maxWidth || bounds.Y+bounds.Height > maxHeight {
			return update, errors.New("invalid BD-J touch bounds")
		}
		update.Targets = append(update.Targets, bounds)
	}
	return update, nil
}
