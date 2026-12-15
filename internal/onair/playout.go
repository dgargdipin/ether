package onair

import (
	"context"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/onair/raster"
	"github.com/braedonsaunders/ether/internal/onair/scene"
)

// Overlay prepares an immutable scene and decoded resources for the playout
// background planner. It never renders; frame ticks evaluate the pure renderer.
func (s *Service) Overlay(ctx context.Context, r core.ClipRequest) (scene.Document, raster.Bindings, bool) {
	j, ok := s.planRaw(r)
	if !ok {
		return scene.Document{}, raster.Bindings{}, false
	}
	if e := s.loadAssets(ctx, &j); e != nil {
		return scene.Document{}, raster.Bindings{}, false
	}
	if r.Moment == "bug" {
		s.mu.Lock()
		look := s.looks[r.LookID]
		s.mu.Unlock()
		b := core.ResolveBug(look.Bug, r.Bug)
		logo := r.Art["channel.logo"]
		if logo == "" || j.Bind.Assets[logo] == nil {
			logo = look.Brand.Logo
		}
		if logo == "" || j.Bind.Assets[logo] == nil {
			logo = showcaseBugSrc(look.ID)
		}
		if im := showcaseBugImage(logo); im != nil {
			if b.Style == "monochrome" {
				j.Bind.Assets[logo] = showcaseBugSilhouette(logo)
			} else {
				j.Bind.Assets[logo] = im
			}
		} else if j.Bind.Assets[logo] == nil {
			logo = ""
		} else if logo != "" && b.Style == "monochrome" {
			j.Bind.Assets[logo] = raster.Silhouette(j.Bind.Assets[logo])
		}
		configureBug(&j.Doc, b, logo)
		j.Bind.Tokens["bug.fadeBreaks"] = *b.FadeBreaks
		j.Bind.Tokens["bug.fadeCredits"] = *b.FadeCredits
	}
	return j.Doc, j.Bind, true
}

// LiveStatic reports readiness without requiring a rendered clip for a scene
// whose analogue background is supplied continuously by the Signal engine.
func (s *Service) LiveStatic(ctx context.Context, r core.ClipRequest) bool {
	j, ok := s.planRaw(r)
	if !ok {
		return false
	}
	_, live := j.Doc.StaticForeground()
	return live
}

// ReelSnapshot reads the durable owner clip ordering and conversion states.
func (s *Service) ReelSnapshot(ctx context.Context, id string) (Reel, error) { return s.Reel(ctx, id) }

// PlayablePath is the file paired with this snapshot's duration.
func (c ReelClip) PlayablePath() string { return c.playablePath }

// HasReelClip identifies clips whose normalized paths are managed by On Air.
func (s *Service) HasReelClip(reelID, clipID string) bool {
	_, ok := s.lookupReelClipMeta(reelID, clipID)
	return ok
}

// ReelClipPath is the in-memory readiness check for playout planning.
func (s *Service) ReelClipPath(_ context.Context, reelID, clipID string) (string, bool) {
	if path, _, ok := s.PeekCachedReelClip(reelID, clipID); ok {
		return path, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	meta, ok := s.reelClipIndex[reelID][clipID]
	if !ok || meta.Link {
		return "", false
	}
	path := s.reelReady[clipID]
	return path, path != ""
}
