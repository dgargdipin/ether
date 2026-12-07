package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/core"

	"github.com/braedonsaunders/ether/internal/store"
)

func guideKeySet(db *sql.DB) string {
	if store.DialectOf(db) == store.Postgres {
		return `SELECT value->>0, value->>1 FROM json_array_elements(CAST(? AS json))`
	}
	return `SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]') FROM json_each(?)`
}

func guideStringSet(db *sql.DB) string {
	if store.DialectOf(db) == store.Postgres {
		return `SELECT value FROM json_array_elements_text(CAST(? AS json))`
	}
	return `SELECT value FROM json_each(?)`
}

type exportSourcesKey struct{}

// Load the source policy once for the lineup, including alternate streams.
func (s *Service) withExportSources(ctx context.Context, channels []Channel) (context.Context, error) {
	idsByName := make(map[string]bool)
	for _, c := range channels {
		idsByName[c.SourceID] = true
		for _, stream := range c.StreamSources {
			idsByName[stream.AuthSourceID] = true
		}
	}
	delete(idsByName, "")
	if len(idsByName) == 0 {
		return ctx, nil
	}
	ids := make([]string, 0, len(idsByName))
	for id := range idsByName {
		ids = append(ids, id)
	}
	payload, err := json.Marshal(ids)
	if err != nil {
		return ctx, err
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT id, data FROM livetv_sources WHERE id IN (`+guideStringSet(s.o.DB)+`)`, string(payload))
	if err != nil {
		return ctx, err
	}
	defer rows.Close()
	now := s.o.Now()
	sources := make(map[string]authEntry, len(ids))
	for rows.Next() {
		var id string
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			return ctx, err
		}
		src, _, err := s.decodeSource(data)
		if err != nil {
			return ctx, err
		}
		sources[id] = authEntryFromSource(src, now)
	}
	return context.WithValue(ctx, exportSourcesKey{}, sources), rows.Err()
}

type exportPersonalGuideKey struct{}

type exportPersonalGuide struct {
	viewerID int64
	channels map[string][]Programme
}

func (s *Service) withExportPersonalGuide(ctx context.Context, u *core.User, cs []Channel, from, until time.Time) (context.Context, error) {
	if u == nil || u.ID <= 0 || s.o.Picker == nil {
		return ctx, nil
	}
	channels := make(map[string]Channel)
	var ids []string
	for _, c := range cs {
		if c.Personal != nil && s.audienceAllowed(ctx, u, c) {
			channels[c.ID] = c
			ids = append(ids, c.ID)
		}
	}
	if len(ids) == 0 {
		return ctx, nil
	}
	payload, err := json.Marshal(ids)
	if err != nil {
		return ctx, err
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT channel_id,day,cursor_ms FROM (
		SELECT channel_id,day,cursor_ms,ROW_NUMBER() OVER (PARTITION BY channel_id ORDER BY built_at DESC) AS rank
		FROM livetv_personal WHERE viewer_id=? AND channel_id IN (`+guideStringSet(s.o.DB)+`)) latest WHERE rank=1`, u.ID, string(payload))
	if err != nil {
		return ctx, err
	}
	defer rows.Close()
	shifts := make(map[string]time.Duration, len(ids))
	windows := make([][4]any, 0, len(ids))
	for rows.Next() {
		var id, day string
		var cursor int64
		if err := rows.Scan(&id, &day, &cursor); err != nil {
			return ctx, err
		}
		shift := s.personalGuideShift(channels[id], u, cursor)
		shifts[id] = shift
		windows = append(windows, [4]any{id, day, from.Add(-shift).UnixMilli(), until.Add(-shift).UnixMilli()})
	}
	if err := rows.Err(); err != nil {
		return ctx, err
	}
	rows.Close()

	guide := exportPersonalGuide{viewerID: u.ID, channels: make(map[string][]Programme, len(ids))}
	for id := range shifts {
		guide.channels[id] = nil
	}
	if len(windows) == 0 {
		return context.WithValue(ctx, exportPersonalGuideKey{}, guide), nil
	}
	payload, err = json.Marshal(windows)
	if err != nil {
		return ctx, err
	}
	set := `SELECT json_extract(value, '$[0]'), json_extract(value, '$[1]'), json_extract(value, '$[2]'), json_extract(value, '$[3]') FROM json_each(?)`
	if store.DialectOf(s.o.DB) == store.Postgres {
		set = `SELECT value->>0, value->>1, CAST(value->>2 AS BIGINT), CAST(value->>3 AS BIGINT) FROM json_array_elements(CAST(? AS json))`
	}
	rows, err = s.o.DB.QueryContext(ctx, `WITH windows(channel,day,lo,hi) AS (`+set+`)
		SELECT w.channel,p.data FROM windows w JOIN livetv_personal_programmes p
		ON p.channel_id=w.channel AND p.day=w.day AND p.viewer_id=?
		WHERE p.start_ms>=COALESCE((SELECT MAX(prior.start_ms) FROM livetv_personal_programmes prior
			WHERE prior.viewer_id=p.viewer_id AND prior.channel_id=w.channel AND prior.day=w.day AND prior.start_ms<=w.lo),w.lo)
		AND p.start_ms<w.hi ORDER BY w.channel,p.start_ms`, string(payload), u.ID)
	if err != nil {
		return ctx, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var data []byte
		if err := rows.Scan(&id, &data); err != nil {
			return ctx, err
		}
		p, err := decodePersonalProgramme(data, id, u.ID, shifts[id])
		if err != nil {
			return ctx, err
		}
		guide.channels[id] = append(guide.channels[id], p)
	}
	return context.WithValue(ctx, exportPersonalGuideKey{}, guide), rows.Err()
}
