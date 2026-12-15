package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const calendarRefreshKey = "calendar_refresh"

// CalendarRefreshStatus describes the last completed refresh attempt for the
// shared schedule mirror. Generation changes even when only some shows update.
type CalendarRefreshStatus struct {
	Generation  string    `json:"generation"`
	LastAttempt time.Time `json:"lastAttempt"`
	LastSuccess time.Time `json:"lastSuccess,omitzero"`
	Outcome     string    `json:"outcome"`
}

func (c *Catalog) CalendarRefreshStatus(ctx context.Context) (CalendarRefreshStatus, error) {
	var status CalendarRefreshStatus
	var value string
	err := c.db.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, calendarRefreshKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return status, nil
	}
	if err != nil {
		return status, err
	}
	err = json.Unmarshal([]byte(value), &status)
	return status, err
}

func (c *Catalog) SaveCalendarRefreshStatus(ctx context.Context, status CalendarRefreshStatus) error {
	value, err := json.Marshal(status)
	if err != nil {
		return err
	}
	return c.setMeta(ctx, calendarRefreshKey, string(value))
}
