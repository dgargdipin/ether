package resolver

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/vault"
)

// RecordVaultPlaybackHealth stores observations already made by playback.
func (s *Service) RecordVaultPlaybackHealth(ctx context.Context, title *core.Title, rel core.Release, data []byte, err error) {
	health := vault.HealthOK
	switch {
	case errors.Is(err, core.ErrArticleMissing), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		health = vault.HealthIncomplete
	case err != nil:
		health = vault.HealthFailed
	}
	if s.vault == nil {
		return
	}
	if p, decodeErr := debrid.DecodePayload(data); decodeErr == nil && p.InfoHash != "" {
		rel.InfoHash = p.InfoHash
	}
	write := func(ctx context.Context) error { return s.writeVaultHealth(ctx, rel, health) }
	debrid.StagePlayVault(ctx, rel.InfoHash, "health", func(ctx context.Context) { _ = write(ctx) })
	if health == vault.HealthOK {
		bind := func(ctx context.Context) { _ = s.recordLibraryTitle(ctx, title, rel, nil) }
		if !debrid.StagePlayVault(ctx, rel.InfoHash, "title", bind) {
			s.queueBookkeeping(bookkeepingJob{write: func(ctx context.Context) error {
				return s.recordLibraryTitle(ctx, title, rel, nil)
			}})
		}
	}
	s.queueBookkeeping(bookkeepingJob{write: write})
}

func (s *Service) writeVaultHealth(ctx context.Context, rel core.Release, health vault.Health) error {
	key := vault.KeyOf(rel)
	if key == "" && rel.Protocol == core.ProtocolTorrent && rel.InfoHash != "" {
		key = vault.TorrentKey(strings.ToLower(rel.InfoHash))
	}
	if key == "" {
		id := rel.ID
		if rel.Target != nil && rel.Target.PackID != "" {
			id = rel.Target.PackID
		}
		var err error
		key, _, err = s.vault.ByAlias(ctx, rel.IndexerID, id)
		if err != nil {
			return err
		}
	}
	if key == "" {
		return nil
	}
	err := s.vault.MarkHealth(ctx, key, health)
	if errors.Is(err, vault.ErrNotFound) {
		return nil
	}
	return err
}
