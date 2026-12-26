package livetv

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_channel_guid", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		id, _ := args[0].(string)
		guid, _ := ids.StringGUID(ids.Channel, id)
		return guid, nil
	})
	const index = "CREATE INDEX livetv_channel_guid ON livetv_channels(ether_channel_guid(id));"
	prefix, _ := ids.StringGUID(ids.Channel, "channel")
	store.Register("livetv_channel_guid", 1, index)
	store.RegisterDialect("livetv_channel_guid", 1, store.Postgres, `
		CREATE FUNCTION ether_channel_guid(text) RETURNS text LANGUAGE sql IMMUTABLE STRICT AS $$
			SELECT '`+prefix[:16]+`' || substr(encode(sha256(convert_to($1,'UTF8')), 'hex'), 1, 16)
		$$;
	`+index)
	store.RegisterAfter("livetv_channel_guid", "livetv")
}

// ChannelsByGUID reads at most two enabled channel rows per normalized GUID.
// A two-row result lets callers reject ambiguous channel identities.
func (s *Service) ChannelsByGUID(ctx context.Context, guid string) ([]Channel, error) {
	rows, err := s.o.DB.QueryContext(ctx, `SELECT data FROM livetv_channels WHERE ether_channel_guid(id)=? AND `+s.channelGUIDEnabledSQL()+` LIMIT 2`, guid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var channels []Channel
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var channel Channel
		if err := json.Unmarshal(raw, &channel); err != nil {
			return nil, err
		}
		channels = append(channels, channel)
	}
	return channels, rows.Err()
}

func (s *Service) channelGUIDEnabledSQL() string {
	if store.DialectOf(s.o.DB) == store.Postgres {
		return "(data::jsonb->>'enabled')='true'"
	}
	return "json_extract(data,'$.enabled')=1"
}

// GuideChannelIDsByGUID resolves requested identities in input order.
// The correlated limit bounds each index probe and lets ambiguous IDs drop out.
func (s *Service) GuideChannelIDsByGUID(ctx context.Context, guids []string) ([]string, error) {
	var out []string
	for part := range store.Chunks(guids, 200) {
		marks := make([]string, 0, len(part))
		args := make([]any, 0, len(part)*2)
		for i, guid := range part {
			marks = append(marks, "(CAST(? AS INTEGER),CAST(? AS TEXT))")
			args = append(args, i, guid)
		}
		rows, err := s.o.DB.QueryContext(ctx, `WITH requested(pos,guid) AS (VALUES `+strings.Join(marks, ",")+`)
			SELECT (SELECT CASE WHEN COUNT(*)=1 THEN MIN(id) END FROM (
				SELECT id FROM livetv_channels WHERE ether_channel_guid(id)=r.guid AND `+s.channelGUIDEnabledSQL()+` LIMIT 2
			) matches) FROM requested r ORDER BY r.pos`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id sql.NullString
			if err = rows.Scan(&id); err != nil {
				break
			}
			if id.Valid {
				out = append(out, id.String)
			}
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
