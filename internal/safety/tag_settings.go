package safety

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
)

const viewerTagsEnv = "ETHER_VIEWER_TAGS"

// ViewerTags changes one or both owner tag lists. A supplied empty list clears
// that restriction. An omitted list keeps its current value.
type ViewerTags struct {
	AllowedTags  *[]string `json:"allowedTags,omitempty"`
	ExcludedTags *[]string `json:"excludedTags,omitempty"`
}

func (s *Service) SetViewerTags(ctx context.Context, id int64, tags ViewerTags) (Policy, error) {
	current := s.Get(id)
	p := current
	if tags.AllowedTags != nil {
		p.AllowedTags = *tags.AllowedTags
	}
	if tags.ExcludedTags != nil {
		p.ExcludedTags = *tags.ExcludedTags
	}
	if err := p.Validate(); err != nil {
		return Policy{}, err
	}
	p.AllowedTags = normalizePolicyTags(p.AllowedTags)
	p.ExcludedTags = normalizePolicyTags(p.ExcludedTags)
	if slices.Equal(current.AllowedTags, p.AllowedTags) && slices.Equal(current.ExcludedTags, p.ExcludedTags) {
		return current, nil
	}
	if err := s.Put(ctx, id, p); err != nil {
		return Policy{}, err
	}
	return s.Get(id), nil
}

// applyViewerTagsEnv applies explicitly supplied tag lists using the same
// durable policy store as the console. It performs no work unless configured.
func (s *Service) applyViewerTagsEnv(ctx context.Context) error {
	raw := os.Getenv(viewerTagsEnv)
	if raw == "" {
		return nil
	}
	var configured map[int64]ViewerTags
	if err := json.Unmarshal([]byte(raw), &configured); err != nil || configured == nil {
		return fmt.Errorf("%s must be an object keyed by viewer ID", viewerTagsEnv)
	}
	for id, tags := range configured {
		var exists bool
		if err := s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM auth_users WHERE id=?)", id).Scan(&exists); err != nil {
			return err
		}
		if !exists || id <= 0 {
			return fmt.Errorf("%s refers to an unknown viewer", viewerTagsEnv)
		}
		if _, err := s.SetViewerTags(ctx, id, tags); err != nil {
			return fmt.Errorf("%s viewer %d: %w", viewerTagsEnv, id, err)
		}
	}
	return nil
}
