package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("collections", 30, `
CREATE TABLE collections_watch_order (
 spec_id BIGINT NOT NULL REFERENCES collections_specs(id) ON DELETE CASCADE,
 title_key TEXT NOT NULL,
 next_key TEXT,
 PRIMARY KEY (title_key, spec_id)
);
CREATE INDEX collections_watch_order_spec ON collections_watch_order(spec_id);
`)
	const sqlite = `INSERT INTO collections_watch_order(spec_id,title_key,next_key)
 SELECT NEW.id, k.value, LEAD(k.value) OVER (ORDER BY k.key)
 FROM json_each(NEW.spec_json,'$.sources[0].keys') k
 WHERE NEW.builtin=0 AND NEW.owner_user_id=0 AND json_extract(NEW.spec_json,'$.watchOrder')=1
 ON CONFLICT(title_key,spec_id) DO NOTHING;`
	store.RegisterDialect("collections", 31, store.SQLite, `
CREATE TRIGGER collections_watch_order_insert AFTER INSERT ON collections_specs BEGIN
 `+sqlite+`
END;
CREATE TRIGGER collections_watch_order_update AFTER UPDATE OF spec_json ON collections_specs
 WHEN OLD.spec_json <> NEW.spec_json BEGIN
 DELETE FROM collections_watch_order WHERE spec_id=OLD.id;
 `+sqlite+`
END;
`)
	store.RegisterDialect("collections", 31, store.Postgres, `
CREATE FUNCTION collections_watch_order_sync() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' AND OLD.spec_json=NEW.spec_json THEN RETURN NEW; END IF;
 DELETE FROM collections_watch_order WHERE spec_id=NEW.id;
 IF NEW.builtin=0 AND NEW.owner_user_id=0 AND NEW.spec_json::jsonb->>'watchOrder'='true' THEN
  INSERT INTO collections_watch_order(spec_id,title_key,next_key)
  SELECT NEW.id, k.value, LEAD(k.value) OVER (ORDER BY k.pos)
  FROM jsonb_array_elements_text(NEW.spec_json::jsonb #> '{sources,0,keys}') WITH ORDINALITY k(value,pos)
  ON CONFLICT(title_key,spec_id) DO NOTHING;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER collections_watch_order_sync AFTER INSERT OR UPDATE OF spec_json ON collections_specs
 FOR EACH ROW EXECUTE FUNCTION collections_watch_order_sync();
`)
}

func validateWatchOrder(ve *ValidationError, spec *core.CollectionSpec) {
	if len(spec.Sources) != 1 || spec.Sources[0].Kind != "titles" ||
		spec.MediaType != MediaMixed || !slices.Equal(spec.ContentScope, []string{MediaMovie, MediaShow}) ||
		spec.Sort != "source" || spec.SortDesc || spec.Limit != 0 || spec.Rotate != nil ||
		len(spec.Rules)+len(spec.Exclude) != 0 || spec.RankedTop10 || spec.LocalOnly {
		ve.add("watchOrder", extend.T("Use one list of hand-picked titles in your order.").Source)
		return
	}
	keys := spec.Sources[0].Keys
	if len(keys) == 0 {
		ve.add("sources[0].keys", extend.T("Add at least one title.").Source)
		return
	}
	if len(keys) > maxMembers {
		ve.add("sources[0].keys", extend.T("This list has too many titles.").Source)
		return
	}
	seen := make(map[core.RatingKey]bool, len(keys))
	for _, raw := range keys {
		key, err := core.ParseRatingKey(raw)
		if err != nil || raw != key.String() || (key.Kind() != core.KindMovie && key.Kind() != core.KindEpisode) || seen[key] {
			ve.add("sources[0].keys", extend.T("Pick each movie or episode only once.").Source)
			return
		}
		seen[key] = true
	}
}

// WatchOrderSuccessor reads one indexed edge. A curated order drives Up Next
// whether or not its collection is shown in apps. The oldest watch order
// wins when a title appears in more than one. A terminal item has a null edge.
func (s *Service) WatchOrderSuccessor(ctx context.Context, key core.RatingKey) (core.RatingKey, bool, error) {
	var next, repeatedOrder sql.NullString
	err := s.db.QueryRowContext(ctx, `
SELECT w.next_key, CASE WHEN w.next_key=w.title_key THEN s.spec_json END
FROM collections_watch_order w JOIN collections_specs s ON s.id=w.spec_id
WHERE w.title_key=? ORDER BY w.spec_id LIMIT 1`, key.String()).Scan(&next, &repeatedOrder)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		s.warnWatchOrderQuery(ctx, err)
		return 0, false, err
	}
	if !next.Valid {
		return 0, true, nil
	}
	target, err := core.ParseRatingKey(next.String)
	if err != nil || target != key {
		return target, true, err
	}
	if !repeatedOrder.Valid {
		return 0, true, nil
	}

	// Older or imported specs may contain adjacent duplicates. The index
	// keeps the first edge for each title, so read that order to skip repeats.
	var spec core.CollectionSpec
	if err := json.Unmarshal([]byte(repeatedOrder.String), &spec); err != nil {
		return 0, true, err
	}
	if len(spec.Sources) == 0 {
		return 0, true, nil
	}
	keys := spec.Sources[0].Keys
	at := slices.Index(keys, key.String())
	if at < 0 {
		return 0, true, nil
	}
	for _, raw := range keys[at+1:] {
		target, err := core.ParseRatingKey(raw)
		if err != nil || target != key {
			return target, true, err
		}
	}
	return 0, true, nil
}

// Driver messages can contain request-specific details. Deduplicate by the
// driver code (or the underlying error type) instead of by message.
func (s *Service) warnWatchOrderQuery(ctx context.Context, err error) {
	if ctx.Err() != nil || s.log == nil {
		return
	}
	var state interface{ SQLState() string }
	var code interface{ Code() int }
	var kind string
	switch {
	case errors.As(err, &state):
		kind = "postgres:" + state.SQLState()
	case errors.As(err, &code):
		kind = fmt.Sprintf("sqlite:%d", code.Code())
	default:
		cause := err
		for errors.Unwrap(cause) != nil {
			cause = errors.Unwrap(cause)
		}
		kind = fmt.Sprintf("%T", cause)
	}
	if _, seen := s.watchOrderWarnings.LoadOrStore(kind, struct{}{}); !seen {
		s.log.Warn("watch order query failed", "kind", kind, "err", err)
	}
}
