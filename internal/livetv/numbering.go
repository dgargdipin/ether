package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("livetv", 4, `CREATE TABLE IF NOT EXISTS livetv_numbers (source_id TEXT NOT NULL, channel_id TEXT NOT NULL, group_name TEXT NOT NULL, number TEXT NOT NULL, seen_ms BIGINT NOT NULL, PRIMARY KEY(source_id,channel_id));`)
	store.Register("livetv", 38, `ALTER TABLE livetv_numbers ADD COLUMN number_origin TEXT NOT NULL DEFAULT '';
ALTER TABLE livetv_numbers ADD COLUMN owner_number INTEGER NOT NULL DEFAULT 0;
ALTER TABLE livetv_numbers ADD COLUMN playlist_identity TEXT NOT NULL DEFAULT '';`)
}

type numberOrigin string

const (
	numberProvider  numberOrigin = "provider"
	numberGroup     numberOrigin = "groupOrder"
	numberGenerated numberOrigin = "generated"
)

// Refresh sightings at most twice a day. The grace period accounts for a
// channel disappearing just before its next recorded sighting.
const (
	numberReserve     = 7 * 24 * time.Hour
	numberSeenRefresh = 12 * time.Hour
)

type numberReservation struct {
	source, id, group, number string
	seen                      int64
	origin                    numberOrigin
	owner                     bool
	identity                  string
}

func reserveChannelNumber(c Channel, now time.Time) numberReservation {
	r := numberReservation{source: c.SourceID, id: c.ID, group: normGroup(c.Group), number: c.Number, seen: now.UnixMilli(), origin: c.NumberOrigin, owner: c.OwnerNumber}
	if c.PlaylistIdentity != nil {
		b, _ := json.Marshal(c.PlaylistIdentity)
		r.identity = string(b)
	}
	return r
}

func writeNumberReservations(ctx context.Context, tx *sql.Tx, rs []numberReservation) error {
	for start := 0; start < len(rs); start += 100 {
		batch := rs[start:min(start+100, len(rs))]
		args := make([]any, 0, len(batch)*8)
		for _, r := range batch {
			owner := 0
			if r.owner {
				owner = 1
			}
			args = append(args, r.source, r.id, r.group, r.number, r.seen, r.origin, owner, r.identity)
		}
		values := strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?,?),", len(batch)), ",")
		_, err := tx.ExecContext(ctx, `INSERT INTO livetv_numbers(source_id,channel_id,group_name,number,seen_ms,number_origin,owner_number,playlist_identity) VALUES `+values+`
ON CONFLICT(source_id,channel_id) DO UPDATE SET group_name=excluded.group_name,number=excluded.number,seen_ms=excluded.seen_ms,
number_origin=excluded.number_origin,owner_number=excluded.owner_number,playlist_identity=excluded.playlist_identity`, args...)
		if err != nil {
			return err
		}
	}
	return nil
}

// Read only the channels the owner is renumbering. A bulk edit and its
// reservation update are committed with the same source writer lock.
func numberEditChannels(ctx context.Context, tx *sql.Tx, ids []string) (map[string]Channel, error) {
	out := make(map[string]Channel, len(ids))
	for start := 0; start < len(ids); start += 500 {
		batch := ids[start:min(start+500, len(ids))]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		rows, err := tx.QueryContext(ctx, "SELECT data FROM livetv_channels WHERE id IN ("+marks+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var c Channel
			var raw []byte
			if err = rows.Scan(&raw); err == nil {
				err = json.Unmarshal(raw, &c)
			}
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[c.ID] = c
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func readNumberReservations(ctx context.Context, q store.Querier, now time.Time) ([]numberReservation, error) {
	cutoff := now.Add(-numberReserve - numberSeenRefresh).UnixMilli()
	rows, err := q.QueryContext(ctx, `SELECT source_id,channel_id,group_name,number,seen_ms,number_origin,owner_number,playlist_identity
		FROM livetv_numbers WHERE seen_ms>=?`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rs []numberReservation
	for rows.Next() {
		var r numberReservation
		var owner int
		if err := rows.Scan(&r.source, &r.id, &r.group, &r.number, &r.seen, &r.origin, &owner, &r.identity); err != nil {
			return nil, err
		}
		r.owner = owner != 0
		r.group = normGroup(r.group)
		rs = append(rs, r)
	}
	return rs, rows.Err()
}

func ownerNumber(previous Channel, r numberReservation) bool {
	if previous.NumberOrigin != "" {
		return previous.OwnerNumber
	}
	if previous.OwnerNumber || (r.number != "" && r.number != previous.Number) {
		return true
	}
	return previous.ProviderNumber != "" && previous.Number != previous.ProviderNumber
}

type numberSlot struct{ group, number string }

// Active assignments win over historical holds. Allocate retained numbers
// before new provider requests, and provider requests before generated numbers.
func assignImportedNumbers(ctx context.Context, tx *sql.Tx, source string, cs []Channel, old map[string]Channel, all []Channel, now time.Time, lineupUnique bool) error {
	if len(cs) == 0 {
		return nil
	}
	reservations, err := planImportedNumbers(ctx, tx, source, cs, old, all, now, lineupUnique)
	if err != nil {
		return err
	}
	return saveImportedNumbers(ctx, tx, now, reservations)
}

func saveImportedNumbers(ctx context.Context, tx *sql.Tx, now time.Time, reservations []numberReservation) error {
	cutoff := now.Add(-numberReserve - numberSeenRefresh).UnixMilli()
	if _, err := tx.ExecContext(ctx, `DELETE FROM livetv_numbers WHERE seen_ms < ?`, cutoff); err != nil {
		return err
	}
	return writeNumberReservations(ctx, tx, reservations)
}

func (s *Service) pruneImportedNumbers(ctx context.Context, now time.Time) error {
	cutoff := now.Add(-numberReserve - numberSeenRefresh).UnixMilli()
	_, err := deleteGuideImportBatches(ctx, s.o.DB, "livetv_numbers", "seen_ms<?", cutoff)
	return err
}

func planImportedNumbers(ctx context.Context, q store.Querier, source string, cs []Channel, old map[string]Channel, all []Channel, now time.Time, lineupUnique bool) ([]numberReservation, error) {
	if len(cs) == 0 {
		return nil, nil
	}
	reservations, err := readNumberReservations(ctx, q, now)
	if err != nil {
		return nil, err
	}
	bucket := func(group string) string {
		if lineupUnique {
			return ""
		}
		return normGroup(group)
	}
	saved := make(map[string]numberReservation)
	history := make(map[string]*playlistIdentity)
	holds := make(map[numberSlot]bool)
	for _, r := range reservations {
		if r.source == source {
			saved[r.id] = r
			if r.identity != "" && cs[0].playlistFresh {
				var identity playlistIdentity
				if err := json.Unmarshal([]byte(r.identity), &identity); err != nil {
					return nil, err
				}
				history[r.id] = &identity
			}
		}
		if !lineupUnique || r.source == source {
			holds[numberSlot{bucket(r.group), r.number}] = true
		}
	}
	matchPlaylistChannels(cs, old, history)
	active := make(map[numberSlot]bool)
	for _, c := range all {
		if c.SourceID != source && c.Number != "" {
			active[numberSlot{bucket(c.Group), c.Number}] = true
		}
	}
	assigned := make([]bool, len(cs))
	assign := func(i int, number string) {
		c := &cs[i]
		c.Number, assigned[i] = number, true
		active[numberSlot{bucket(c.Group), number}] = true
	}
	for i := range cs {
		c := &cs[i]
		if c.NumberOrigin == "" {
			c.NumberOrigin = numberProvider
			if c.Number == "" || c.numberMissing {
				c.NumberOrigin = numberGenerated
			}
		}
		if previous, ok := old[c.ID]; ok {
			if previous.CustomGroup {
				c.Group, c.CustomGroup = previous.Group, true
			}
			c.OwnerNumber = ownerNumber(previous, saved[c.ID])
			if c.OwnerNumber && previous.Number != "" {
				assign(i, previous.Number)
			}
		}
	}
	for i, c := range cs {
		if assigned[i] || !lineupUnique {
			continue
		}
		if previous, ok := old[c.ID]; ok && previous.Number != "" && !active[numberSlot{"", previous.Number}] {
			assign(i, previous.Number)
		}
	}
	for i, c := range cs {
		r := saved[c.ID]
		if _, present := old[c.ID]; !present && r.owner && r.group == normGroup(c.Group) && r.number != "" && !active[numberSlot{bucket(c.Group), r.number}] {
			cs[i].OwnerNumber = true
			assign(i, r.number)
		}
	}
	for i, c := range cs {
		if !assigned[i] && c.NumberOrigin != numberGenerated && (!lineupUnique || !active[numberSlot{"", c.Number}]) {
			assign(i, c.Number)
		}
	}
	// Keep a present generated channel's number before letting an absent
	// station reclaim its hold. A group-order number is a different origin.
	for i, c := range cs {
		if assigned[i] || c.NumberOrigin != numberGenerated {
			continue
		}
		previous, ok := old[c.ID]
		generated := previous.NumberOrigin == numberGenerated || (previous.NumberOrigin == "" && previous.ProviderNumber == "")
		if ok && generated && previous.Number != "" && !active[numberSlot{bucket(c.Group), previous.Number}] {
			assign(i, previous.Number)
		}
	}
	for i, c := range cs {
		if assigned[i] {
			continue
		}
		r := saved[c.ID]
		if r.number != "" && r.origin != numberGroup && r.group == normGroup(c.Group) && !active[numberSlot{bucket(c.Group), r.number}] {
			assign(i, r.number)
		}
	}
	next := make(map[numberSlot]int)
	for i, c := range cs {
		if assigned[i] {
			continue
		}
		group := bucket(c.Group)
		start := 1
		if lineupUnique && c.NumberOrigin != numberGenerated {
			if requested, err := strconv.Atoi(c.Number); err == nil && requested < int(^uint(0)>>1) {
				start = max(1, requested+1)
			}
		}
		key := numberSlot{group, strconv.Itoa(start)}
		for n := max(start, next[key]); ; n++ {
			value := strconv.Itoa(n)
			slot := numberSlot{group, value}
			if !active[slot] && !holds[slot] {
				assign(i, value)
				next[key] = n + 1
				break
			}
		}
	}
	var writes []numberReservation
	for _, c := range cs {
		r := reserveChannelNumber(c, now)
		r.source = source // Use the same source scope used to read reservations.
		previous := saved[c.ID]
		seen := previous.seen
		previous.seen = r.seen
		if previous != r || r.seen-seen >= numberSeenRefresh.Milliseconds() {
			writes = append(writes, r)
		}
	}
	return writes, nil
}
