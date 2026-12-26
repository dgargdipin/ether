package identity

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *ImageGrantService) IssueProfileAvatar(ctx context.Context, credential string, device core.Device, target int64) (frontend.Image, string, error) {
	if s.surface != profileSurface || s.artwork == nil || device.ID == "" || target <= 0 {
		return frontend.Image{}, "", core.ErrNotAvailable
	}
	viewer, source, err := s.resolveCredential(ctx, credential)
	if err != nil {
		return frontend.Image{}, "", err
	}
	profile, err := s.profileAvatarViewer(ctx, viewer.ID, source, device.ID, target)
	if err != nil {
		return frontend.Image{}, "", err
	}
	img, ok := frontend.ViewerAvatarImage(profile)
	if !ok {
		return frontend.Image{}, "", core.ErrNotFound
	}
	claims := artworkClaims(viewer.ID, frontend.ImageGrantRequest{Image: img, Device: device})
	claims.ProfileSource, claims.ProfileDevice = source, device.ID
	secret, err := s.sealClaims(claims)
	return img, secret, err
}

func (s *ImageGrantService) profileAvatarViewer(ctx context.Context, viewer int64, source, device string, target int64) (*core.Viewer, error) {
	now := s.grants.now().UnixMilli()
	query := profileCandidates + ` AND u.id=? AND u.id<>s.active_id AND s.active_id=?`
	if _, err := scanProfileCandidate(s.db.QueryRowContext(ctx, query, source, device, now, now, now, target, viewer)); err != nil {
		return nil, err
	}
	return s.grants.viewers.ActiveUser(ctx, target)
}

func (s *ImageGrantService) serveProfileAvatar(w http.ResponseWriter, r *http.Request, claims imageClaims, img frontend.Image) {
	raw, ok := strings.CutPrefix(img.Subject, "viewer:")
	target, err := strconv.ParseInt(raw, 10, 64)
	if s.surface != profileSurface || s.artwork == nil || !ok || err != nil || target <= 0 {
		http.NotFound(w, r)
		return
	}
	loadProfile := func() (*core.Viewer, bool) {
		profile, err := s.profileAvatarViewer(r.Context(), claims.Viewer, claims.ProfileSource, claims.ProfileDevice, target)
		current, ok := frontend.ViewerAvatarImage(profile)
		return profile, err == nil && ok && frontend.SameImage(current, img)
	}
	profile, allowed := loadProfile()
	if !allowed {
		http.NotFound(w, r)
		return
	}
	s.writeAuthorizedImage(w, r, profile, core.Device{Language: claims.Language}, 0, "", img, func() bool {
		_, allowed := loadProfile()
		return allowed
	})
}

var _ frontend.ProfileAvatarIssuer = (*ImageGrantService)(nil)
