package trakt

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("trakt", 5, `
ALTER TABLE trakt_tokens ADD COLUMN direction TEXT NOT NULL DEFAULT 'send';
ALTER TABLE trakt_tokens ADD COLUMN progress_attempted BIGINT NOT NULL DEFAULT 0;
ALTER TABLE trakt_tokens ADD COLUMN progress_checked BIGINT NOT NULL DEFAULT 0;
ALTER TABLE trakt_tokens ADD COLUMN progress_lease BIGINT NOT NULL DEFAULT 0;
ALTER TABLE trakt_tokens ADD COLUMN progress_imported INTEGER NOT NULL DEFAULT 0;
ALTER TABLE trakt_tokens ADD COLUMN progress_failed INTEGER NOT NULL DEFAULT 0;
ALTER TABLE trakt_tokens ADD COLUMN progress_retry BIGINT NOT NULL DEFAULT 0;
CREATE TABLE trakt_progress_cursor (
  user_id BIGINT NOT NULL REFERENCES trakt_tokens(user_id) ON DELETE CASCADE,
  section TEXT NOT NULL,
  activity BIGINT NOT NULL,
  observed BIGINT NOT NULL,
  head BIGINT NOT NULL,
  total INTEGER NOT NULL,
  PRIMARY KEY (user_id, section)
);
CREATE TABLE trakt_progress_item (
  user_id BIGINT NOT NULL REFERENCES trakt_tokens(user_id) ON DELETE CASCADE,
  section TEXT NOT NULL,
  trakt_id BIGINT NOT NULL,
  rating_key BIGINT NOT NULL,
  title TEXT NOT NULL,
  event_at BIGINT NOT NULL,
  progress DOUBLE PRECISION NOT NULL,
  PRIMARY KEY (user_id, section, trakt_id)
);
CREATE TABLE trakt_progress_echo (
  user_id BIGINT NOT NULL REFERENCES trakt_tokens(user_id) ON DELETE CASCADE,
  rating_key BIGINT NOT NULL,
  playback INTEGER NOT NULL,
  sent_at BIGINT NOT NULL,
  progress DOUBLE PRECISION NOT NULL,
  PRIMARY KEY (user_id, rating_key, playback)
);
CREATE INDEX trakt_progress_unmatched ON trakt_progress_item(user_id, section, trakt_id) WHERE rating_key=0;
`)
	store.Register("trakt", 6, `
ALTER TABLE trakt_progress_cursor ADD COLUMN overlap_digest TEXT NOT NULL DEFAULT '';
ALTER TABLE trakt_progress_cursor ADD COLUMN audit_attempted BIGINT NOT NULL DEFAULT 0;
ALTER TABLE trakt_progress_cursor ADD COLUMN audit_pending INTEGER NOT NULL DEFAULT 0;
ALTER TABLE trakt_progress_item ADD COLUMN observed BIGINT NOT NULL DEFAULT 0;
`)
	store.Register("trakt", 7, `
ALTER TABLE trakt_progress_item ADD COLUMN match_data TEXT NOT NULL DEFAULT '';
ALTER TABLE trakt_progress_item ADD COLUMN match_attempted BIGINT NOT NULL DEFAULT 0;
CREATE INDEX trakt_progress_match_queue ON trakt_progress_item(user_id, section, match_attempted, event_at, trakt_id)
  WHERE rating_key=0 AND match_data<>'';
`)
	store.Register("trakt", 8, `
ALTER TABLE trakt_progress_item ADD COLUMN provider_fingerprint TEXT NOT NULL DEFAULT '';
ALTER TABLE trakt_progress_item ADD COLUMN binding_rekeyed INTEGER NOT NULL DEFAULT 0;
CREATE INDEX trakt_progress_pending ON trakt_progress_item(user_id, section, match_attempted, event_at, trakt_id)
  WHERE match_data<>'';
CREATE INDEX trakt_progress_binding ON trakt_progress_item(rating_key,user_id);
`)
	store.RegisterViewerTable("trakt", "trakt_progress_cursor", "user_id", store.ViewerMergeDrop)
	store.RegisterViewerTable("trakt", "trakt_progress_item", "user_id", store.ViewerMergeDrop)
	store.RegisterViewerTable("trakt", "trakt_progress_echo", "user_id", store.ViewerMergeDrop)
}

// ProgressCatalog resolves external identities and mirrors missing episodes during a check.
type ProgressCatalog interface {
	KeysByProviderID(context.Context, string, string, []core.MediaType) ([]core.RatingKey, error)
	StoredTitle(context.Context, core.RatingKey) (*core.Title, error)
	MaterializeEpisodeSeason(context.Context, core.RatingKey)
	MaterializeEpisodeIDs(context.Context, core.RatingKey)
}

type Direction string

const (
	DirectionSend    Direction = "send"
	DirectionReceive Direction = "receive"
	DirectionBoth    Direction = "both"
)

type ProgressStatus struct {
	Direction      Direction  `json:"direction"`
	LastCheck      *time.Time `json:"lastCheck,omitempty"`
	Imported       int        `json:"imported"`
	UnmatchedCount int        `json:"unmatchedCount"`
	Unmatched      []string   `json:"unmatched,omitempty"`
	Checking       bool       `json:"checking"`
	Failed         bool       `json:"failed"`
}

var ErrInvalidDirection = errors.New("trakt: invalid sync direction")
var errProgressLinkChanged = errors.New("trakt: progress sync link changed")

const (
	progressInterval = 5 * time.Minute
	progressTimeout  = 3 * time.Minute
)

type progressCheck struct {
	next   time.Time
	cancel context.CancelFunc
}

func (c *Client) SetDirection(ctx context.Context, userID int64, direction Direction) error {
	switch direction {
	case DirectionSend, DirectionReceive, DirectionBoth:
	default:
		return ErrInvalidDirection
	}
	res, err := c.db.ExecContext(ctx, `UPDATE trakt_tokens SET direction=?, progress_attempted=0,
		progress_lease=0 WHERE user_id=? AND direction<>?`, direction, userID, direction)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	c.resetProgressCheck(userID)
	if direction == DirectionReceive {
		c.cancelStops(userID, 0)
	}
	return nil
}

func (c *Client) resetProgressCheck(userID int64) {
	c.progressMu.Lock()
	defer c.progressMu.Unlock()
	if check := c.progressChecks[userID]; check != nil {
		if check.cancel != nil {
			check.cancel()
		}
		delete(c.progressChecks, userID)
	}
}

func (c *Client) progressStatus(ctx context.Context, userID int64) (*ProgressStatus, error) {
	var st ProgressStatus
	var checked, lease int64
	var failed int
	err := c.db.QueryRowContext(ctx, `SELECT direction, progress_checked, progress_lease, progress_imported, progress_failed
		FROM trakt_tokens WHERE user_id=?`, userID).Scan(&st.Direction, &checked, &lease, &st.Imported, &failed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if checked != 0 {
		at := time.Unix(0, checked).UTC()
		st.LastCheck = &at
	}
	st.Checking = lease > c.now().UnixNano()
	c.progressMu.Lock()
	if check := c.progressChecks[userID]; check != nil && check.cancel != nil {
		st.Checking = true
	}
	c.progressMu.Unlock()
	st.Failed = failed != 0
	if st.Direction == DirectionSend {
		return &st, nil
	}
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1`+unmatchedProgress+`) AS unmatched`, userID).Scan(&st.UnmatchedCount); err != nil {
		return nil, err
	}
	if st.UnmatchedCount > 0 {
		st.Unmatched, err = c.ProgressUnmatched(ctx, userID, 0)
	}
	return &st, err
}

// An unmatched title in history and playback is one item.
const unmatchedProgress = ` FROM trakt_progress_item WHERE user_id=? AND rating_key=0
	GROUP BY CASE WHEN section LIKE '%movies' THEN 'movie' ELSE 'episode' END, trakt_id`

func (c *Client) ProgressUnmatched(ctx context.Context, userID int64, offset int) ([]string, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT MIN(title)`+unmatchedProgress+` ORDER BY MIN(title), MIN(section), trakt_id LIMIT 100 OFFSET ?`, userID, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	titles := make([]string, 0)
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err != nil {
			return nil, err
		}
		titles = append(titles, title)
	}
	return titles, rows.Err()
}

// CheckProgress schedules a viewer's check without performing I/O on the caller's
// path. Manual checks bypass the use throttle and read complete history, while respecting the link's lease
// and any server-directed cooldown.
func (c *Client) CheckProgress(userID int64, manual bool) {
	if c == nil || c.progressState == nil || c.progressCatalog == nil || userID <= 0 || !c.Enabled() {
		return
	}
	c.progressMu.Lock()
	defer c.progressMu.Unlock()
	select {
	case <-c.done:
		return
	default:
	}
	now := c.now()
	if check := c.progressChecks[userID]; check != nil && (check.cancel != nil || !manual && now.Before(check.next)) {
		return
	}
	if !now.Before(c.progressPrunedAt.Add(progressInterval)) {
		c.progressPrunedAt = now
		for id, check := range c.progressChecks {
			if check.cancel == nil && !now.Before(check.next) {
				delete(c.progressChecks, id)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), progressTimeout)
	check := &progressCheck{next: now.Add(progressInterval), cancel: cancel}
	c.progressChecks[userID] = check
	c.progressWG.Add(1)
	go func() {
		defer c.progressWG.Done()
		defer cancel()
		if err := c.checkProgress(ctx, userID, manual); err != nil && ctx.Err() == nil && !errors.Is(err, errProgressLinkChanged) && !errors.Is(err, ErrNotConnected) {
			c.log.Debug("trakt progress check failed", "user", userID, "err", err)
		}
		c.progressMu.Lock()
		check.cancel = nil
		c.progressMu.Unlock()
	}()
}
