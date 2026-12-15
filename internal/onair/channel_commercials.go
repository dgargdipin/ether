package onair

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"
)

// ImportChannelCommercials is called only from an approved channel proposal.
// Each download is sequential and bounded by the existing shared downloader.
func (s *Service) ImportChannelCommercials(ctx context.Context, name string, links []string) (Reel, error) {
	return s.ResumeChannelCommercials(ctx, newID(), name, links)
}

// ResumeChannelCommercials uses a reel ID assigned before approval. One
// stored clip per position records progress even if saving the channel fails.
func (s *Service) ResumeChannelCommercials(ctx context.Context, reelID, name string, links []string) (Reel, error) {
	if len(links) == 0 || len(links) > 30 {
		return Reel{}, fmt.Errorf("commercial reel requires 1 to 30 clips")
	}
	r, err := s.Reel(ctx, reelID)
	if errors.Is(err, ErrNotFound) {
		r, err = s.SaveReel(ctx, Reel{ID: reelID, Name: name, Order: "shuffle", LoudnessMatch: true})
	}
	if err != nil {
		return r, err
	}
	stored := make(map[string]ReelClip, len(r.Clips))
	for _, clip := range r.Clips {
		stored[clip.ID] = clip
	}
	for i, link := range links {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", reelID, i)))
		clipID := hex.EncodeToString(sum[:16])
		if clip, ok := stored[clipID]; ok {
			if clip.Status == "error" && clip.Error == "render queue full" {
				if _, err := s.requestLocalClip(ctx, clipRef{r.ID, clip.ID}, true); err != nil {
					return r, err
				}
			}
			continue
		}
		if err := s.importChannelCommercial(ctx, r.ID, clipID, link); err != nil {
			return r, fmt.Errorf("commercial import stopped (reel %s): %w", r.ID, err)
		}
	}
	return s.Reel(ctx, r.ID)
}

func (s *Service) importChannelCommercial(ctx context.Context, reelID, clipID, link string) error {
	client, closeClient := s.importHTTPClient()
	defer closeClient()
	clipCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	dl, e := s.downloadViaExtractor(clipCtx, client, link, "video", true, 64<<20, 2*time.Minute, nil)
	if e == nil {
		if s.o.Probe == nil {
			e = fmt.Errorf("media probe unavailable")
		} else {
			info, err := s.o.Probe(clipCtx, dl.path)
			if err != nil {
				e = err
			} else if info.Duration <= 0 || info.Duration > 2*time.Minute {
				e = fmt.Errorf("commercial clips must be at most two minutes")
			}
		}
		var f *os.File
		if e == nil {
			f, e = os.Open(dl.path)
		}
		if e == nil {
			_, e = s.stageClip(clipCtx, reelID, ReelClip{ID: clipID, Name: dl.title, Source: link, Attribution: dl.attribution}, f, false)
			f.Close()
		}
		dl.cleanup()
	}
	return e
}
