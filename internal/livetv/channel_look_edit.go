package livetv

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
)

var ErrChannelChanged = errors.New("channel changed")

// ChannelRevision fingerprints a saved channel or its look for an approval.
func ChannelRevision(value any) string {
	data, _ := json.Marshal(value)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func validateChannelLook(look *ChannelLook) error {
	if look == nil {
		return nil
	}
	if err := look.Bug.Validate(); err != nil {
		return err
	}
	if err := validateLookRundown(look); err != nil {
		return err
	}
	if look.BreakPattern != nil {
		if err := look.BreakPattern.Validate(); err != nil {
			return err
		}
		if look.ReelID == "" {
			return fmt.Errorf("commercial pods require a reel")
		}
		look.BreakContent = "reel"
		look.Placement = "insert"
	}
	return nil
}

// SaveChannelLook checks the reviewed revision under the channel writer lock
// and updates just the look on the latest saved channel.
func (s *Service) SaveChannelLook(ctx context.Context, id, revision string, look *ChannelLook) (Channel, error) {
	if look != nil {
		copy := *look
		look = &copy
	}
	if err := validateChannelLook(look); err != nil {
		return Channel{}, err
	}
	tx, err := s.o.DB.BeginTx(ctx, nil)
	if err != nil {
		return Channel{}, err
	}
	defer tx.Rollback()
	if err := s.lockChannelWriter(ctx, tx); err != nil {
		return Channel{}, err
	}

	var raw string
	err = tx.QueryRowContext(ctx, "SELECT data FROM livetv_channels WHERE id=?", id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Channel{}, core.ErrNotFound
	}
	if err != nil {
		return Channel{}, err
	}
	var c Channel
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return Channel{}, err
	}
	if ChannelRevision(c.Look) != revision {
		return Channel{}, ErrChannelChanged
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return Channel{}, err
	}
	if look == nil {
		delete(fields, "look")
	} else {
		data, err := json.Marshal(look)
		if err != nil {
			return Channel{}, err
		}
		fields["look"] = data
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return Channel{}, err
	}
	result, err := tx.ExecContext(ctx, "UPDATE livetv_channels SET data=? WHERE id=? AND CAST(data AS TEXT)=?", string(data), id, raw)
	if err != nil {
		return Channel{}, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return Channel{}, err
	}
	if changed != 1 {
		return Channel{}, ErrChannelChanged
	}
	if err := tx.Commit(); err != nil {
		return Channel{}, err
	}

	c.Look = look
	s.captureBreakOwner(ctx, id)
	s.invalidate(id, "")
	s.RequestGuideRefresh()
	s.wakeBreakLoop()
	s.bumpLineup()
	return c, nil
}
