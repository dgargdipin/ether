package plexguid

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (s *Service) allocatedExternalIDs(ctx context.Context, key core.RatingKey, imdb string) []string {
	var tvdb int64
	_ = s.db.QueryRowContext(ctx, `SELECT tvdb FROM catalog_titles WHERE key=?`, key).Scan(&tvdb)
	var ids []string
	if validIMDBID(imdb) {
		ids = append(ids, "imdb://"+imdb)
	}
	if tvdb > 0 {
		ids = append(ids, fmt.Sprintf("tvdb://%d", tvdb))
	}
	return ids
}

func (s *Service) resolveAllocatedTitle(ctx context.Context, key core.RatingKey, kind, typ string, li localIdentity) (identityRecord, string, error) {
	for _, externalID := range s.allocatedExternalIDs(ctx, key, li.imdb) {
		q := url.Values{"type": {typ}, "guid": {externalID}, "includeGuids": {"1"}}
		proof, guid, err := s.matchMovieOrShow(ctx, key, kind, li, q, externalID)
		if err != nil || guid != "" {
			return proof, guid, err
		}
	}
	return identityRecord{}, "", nil
}

func (s *Service) resolveAllocatedChild(ctx context.Context, key core.RatingKey) (string, error) {
	_, parent, season, _, err := store.ChildCoordinates(ctx, s.db, key)
	if err != nil || parent == 0 {
		return "", err
	}
	parentKind, childKind := "show", "season"
	var ids []string
	if key.Kind() == core.KindEpisode {
		parentKind, childKind = "season", "episode"
		var imdb string
		_ = s.db.QueryRowContext(ctx, `SELECT imdb FROM catalog_titles WHERE key=?`, key).Scan(&imdb)
		ids = s.allocatedExternalIDs(ctx, key, imdb)
		if len(ids) == 0 {
			return "", nil
		}
	}
	parentGUID, err := s.Resolve(ctx, parent)
	if err != nil || parentGUID == "" {
		return "", err
	}
	hex := guidHex(parentGUID, parentKind)
	if hex == "" {
		return "", nil
	}
	children, err := s.getChildren(ctx, hex, parent, parentGUID)
	if err != nil {
		return "", err
	}
	var proof identityRecord
	for _, item := range children {
		if item.Type != childKind || !validKindGUID(item.GUID, childKind) {
			continue
		}
		if childKind == "season" {
			if item.Index == nil || *item.Index != season {
				continue
			}
		} else if !hasExternalID(item, ids...) {
			// An allocated provider can number episodes differently from Plex.
			// A matching episode number alone does not prove the identity.
			continue
		}
		if proof.GUID != "" && proof.GUID != item.GUID {
			return "", ErrAmbiguous
		}
		proof = identityRecord{GUID: item.GUID, Allocated: true}
	}
	return proof.GUID, s.storeMappingIdentity(ctx, key, proof, time.Now().Unix(), parent, parentGUID, false)
}
