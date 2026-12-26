package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

// streamArchive retains the original channel's sealing context when its input
// is attached to another channel. Only the window is serialized for clients.
type streamArchive struct {
	ChannelArchive
	ChannelID string `json:"channelId"`
	SourceID  string `json:"sourceId,omitempty"`
	Timezone  string `json:"timezone,omitempty"`
}

func (a *streamArchive) days() int {
	if a == nil {
		return 0
	}
	return a.Days
}

func (src *StreamSource) setArchive(archive *streamArchive) {
	src.archive, src.ArchiveDays = archive, archive.days()
}

func (ch Channel) nativeArchive(timezone string) *streamArchive {
	if ch.Archive == nil {
		return nil
	}
	return &streamArchive{ChannelArchive: *ch.Archive, ChannelID: ch.ID, SourceID: ch.SourceID, Timezone: timezone}
}

func (ch Channel) archiveForInput(src StreamSource) *streamArchive {
	if src.archive != nil {
		return src.archive
	}
	if ch.Archive == nil || src.MergedFrom != "" || src.AutoFrom != "" {
		return nil
	}
	if src.ID == stableID(ch.ID, "playlist") || src.ID == stableID(ch.ID, "primary") {
		return ch.nativeArchive("")
	}
	return nil
}

type storedStreamSource struct {
	StreamSource
	Archive *streamArchive `json:"archive,omitempty"`
}

func (src *StreamSource) UnmarshalJSON(data []byte) error {
	type fields StreamSource
	var stored struct {
		fields
		Archive *streamArchive `json:"archive,omitempty"`
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	*src = StreamSource(stored.fields)
	src.archive = stored.Archive
	return nil
}

func marshalStoredChannel(ch Channel) ([]byte, error) {
	type fields Channel
	var inputs []storedStreamSource
	if len(ch.StreamSources) > 0 {
		inputs = make([]storedStreamSource, len(ch.StreamSources))
		for i, src := range ch.StreamSources {
			inputs[i] = storedStreamSource{StreamSource: src, Archive: src.archive}
		}
	}
	return json.Marshal(struct {
		fields
		StreamSources []storedStreamSource `json:"streamSources,omitempty"`
		ArchiveDays   *int                 `json:"archiveWindowDays,omitempty"`
	}{fields: fields(ch), StreamSources: inputs, ArchiveDays: archiveWindowForStorage(ch)})
}

func archiveWindowForStorage(ch Channel) *int {
	days := ch.ArchiveDays()
	if days == 0 && ch.Archive == nil {
		return nil
	}
	return &days
}

func (s *Service) streamArchiveURL(ctx context.Context, src StreamSource, archive streamArchive, start time.Time, duration time.Duration) (string, error) {
	if archive.Source != "" {
		origin := Channel{ID: archive.ChannelID, SourceID: archive.SourceID}
		plain, _, err := config.OpenWith(s.o.Sealer, archive.Source, archiveSourceContext(origin)...)
		if err != nil {
			return "", errArchiveURL
		}
		archive.Source = plain
	}
	// Old records didn't carry the timezone. The source lookup shares the
	// same cache as headers and provider admission.
	if archive.Timezone == "" && archive.Mode == "xtream" && archive.SourceID != "" {
		entry, err := s.sourceEntry(ctx, archive.SourceID)
		if err != nil {
			return "", errArchiveURL
		}
		archive.Timezone = entry.archiveTimezone
	}
	return archive.urlForStream(src.URL, archive.Timezone, start, duration, s.o.Now())
}

const (
	sqliteStreamArchive   = `json_extract(data,'$.kind')='iptv' AND COALESCE(json_extract(data,'$.archiveWindowDays'),json_extract(data,'$.archive.days'))>0`
	postgresStreamArchive = `data::jsonb->>'kind'='iptv' AND COALESCE((data::jsonb->>'archiveWindowDays')::integer,(data::jsonb->'archive'->>'days')::integer)>0`
)

func init() {
	// The inputs of existing channels are given their archives after the
	// server listens, a page of channels at a time (streamArchiveChunk).
	// Until then a channel read derives them (derivedStreamArchives).
	const index = `CREATE INDEX IF NOT EXISTS livetv_stream_archive_channels ON livetv_channels(id) WHERE `
	pending := store.BackfillPending(streamArchiveBackfill)
	store.Register("livetv", 43, index+sqliteStreamArchive+";"+pending)
	store.RegisterDialect("livetv", 43, store.Postgres, index+postgresStreamArchive+";"+pending)
	store.RegisterBackfill(streamArchiveBackfill, "livetv", 43, streamArchiveChunk(store.SQLite), streamArchiveChunk(store.Postgres))
}

const streamArchiveBackfill = "livetv_stream_archive_backfill"

// streamArchiveChunk gives the inputs of the next page of channels, in id
// order, the archives they had before inputs carried their own, with no
// provider requests. The cursor is the last channel id of the page.
func streamArchiveChunk(dialect store.Dialect) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, after string) (string, bool, error) {
		if err := store.LockKey(ctx, dialect, tx, channelWriterLockKey); err != nil {
			return "", false, err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id,data FROM livetv_channels WHERE id>? ORDER BY id LIMIT ?`, after, store.ChunkRows(ctx, 200))
		if err != nil {
			return "", false, err
		}
		page, err := decodeChannelRows(rows)
		if err != nil || len(page) == 0 {
			return after, err == nil, err
		}
		derived, err := deriveStoredArchives(ctx, tx, page)
		if err != nil {
			return "", false, err
		}
		for _, ch := range derived {
			if ch == nil {
				continue
			}
			if err := writeMergeChannel(ctx, tx, *ch); err != nil {
				return "", false, fmt.Errorf("backfill stream archives: %w", err)
			}
		}
		return page[len(page)-1].ID, false, nil
	}
}

// derivedStreamArchives is the channels with the archives the backfill gives
// their inputs while it has not finished (store.Applied), read from q: what
// a reader of the channels sees then.
func derivedStreamArchives(ctx context.Context, db *sql.DB, q store.Querier, list []Channel) ([]Channel, error) {
	if done, err := store.Applied(ctx, db, streamArchiveBackfill, 1); err != nil || done {
		return list, err
	}
	derived, err := deriveStoredArchives(ctx, q, list)
	if err != nil {
		return nil, err
	}
	var out []Channel
	for i, ch := range derived {
		if ch == nil {
			continue
		}
		if out == nil {
			out = slices.Clone(list)
		}
		out[i] = *ch
	}
	if out == nil {
		return list, nil
	}
	return out, nil
}

// deriveStoredArchives works out, for each of page, the channel with the
// archives its inputs had before inputs carried their own, or nil when it
// gains none. The channels an input was merged or copied from are read from
// q when page does not hold them, and the sources' archive time zones.
func deriveStoredArchives(ctx context.Context, q store.Querier, page []Channel) ([]*Channel, error) {
	byID := make(map[string]Channel, len(page))
	var missing []any
	hasIPTV := false
	for _, ch := range page {
		byID[ch.ID] = ch
		hasIPTV = hasIPTV || ch.Kind == "iptv"
	}
	out := make([]*Channel, len(page))
	if !hasIPTV {
		return out, nil
	}
	wanted := map[string]bool{}
	for _, ch := range page {
		if ch.Kind != "iptv" {
			continue
		}
		for _, input := range ch.StreamSources {
			donor := input.MergedFrom
			if donor == "" {
				donor = input.AutoFrom
			}
			if input.archive == nil && donor != "" && !wanted[donor] {
				if _, ok := byID[donor]; !ok {
					wanted[donor] = true
					missing = append(missing, donor)
				}
			}
		}
	}
	for part := range slices.Chunk(missing, 500) {
		rows, err := store.QueryRead(ctx, q, `SELECT id,data FROM livetv_channels WHERE id IN (`+store.Placeholders(len(part))+`)`, part...)
		if err != nil {
			return nil, err
		}
		donors, err := decodeChannelRows(rows)
		if err != nil {
			return nil, err
		}
		for _, ch := range donors {
			byID[ch.ID] = ch
		}
	}
	zones := make(map[string]string)
	rows, err := store.QueryRead(ctx, q, `SELECT data FROM livetv_sources`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var raw []byte
		var src Source
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, err
		}
		if err := json.Unmarshal(raw, &src); err != nil {
			rows.Close()
			return nil, err
		}
		zones[src.ID] = src.ArchiveTimezone
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, ch := range page {
		if derived, ok := deriveInputArchives(ch, byID, zones); ok {
			out[i] = &derived
		}
	}
	return out, nil
}

// deriveInputArchives gives ch's inputs the archive each had before inputs
// carried their own: the channel's own for its first input, and for an
// input merged or copied from another channel the archive of that
// channel's native stream with the same URL. ok reports a change.
func deriveInputArchives(ch Channel, byID map[string]Channel, zones map[string]string) (Channel, bool) {
	if ch.Kind != "iptv" {
		return ch, false
	}
	ch.StreamSources = slices.Clone(ch.StreamSources)
	if len(ch.StreamSources) == 0 && ch.Archive != nil {
		ch.StreamSources = channelOwnBaseStreams(ch)
		if len(ch.StreamSources) != 0 {
			ch.StreamSources[0].setArchive(ch.nativeArchive(zones[ch.SourceID]))
		}
	}
	changed := ch.Archive != nil && len(ch.StreamSources) != 0
	for i := range ch.StreamSources {
		input := &ch.StreamSources[i]
		if input.archive != nil {
			continue
		}
		origin := ch
		donorID := input.MergedFrom
		if donorID == "" {
			donorID = input.AutoFrom
		}
		if donorID != "" {
			origin = byID[donorID]
		}
		for _, native := range channelOwnBaseStreams(origin) {
			if native.URL != input.URL {
				continue
			}
			archive := origin.archiveForInput(native)
			if archive != nil {
				stored := *archive
				if stored.Timezone == "" {
					stored.Timezone = zones[origin.SourceID]
				}
				input.setArchive(&stored)
				changed = true
			}
			break
		}
	}
	return ch, changed
}
