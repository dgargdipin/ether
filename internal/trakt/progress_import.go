package trakt

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/retryafter"
	"github.com/braedonsaunders/ether/internal/state"
)

type progressActivities struct {
	Movies   activityTimes `json:"movies"`
	Episodes activityTimes `json:"episodes"`
}

type activityTimes struct {
	Watched                   time.Time `json:"watched_at"`
	Paused                    time.Time `json:"paused_at"`
	watchedKnown, pausedKnown bool
}

func (a *activityTimes) UnmarshalJSON(data []byte) error {
	var fields struct {
		Watched *time.Time `json:"watched_at"`
		Paused  *time.Time `json:"paused_at"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*a = activityTimes{}
	if fields.Watched != nil {
		a.Watched, a.watchedKnown = *fields.Watched, true
	}
	if fields.Paused != nil {
		a.Paused, a.pausedKnown = *fields.Paused, true
	}
	return nil
}

type progressSection struct {
	media         string
	playback      bool
	activity      time.Time
	activityKnown bool
}

func (s progressSection) path() string {
	if s.playback {
		return "playback/" + s.media
	}
	return "history/" + s.media
}

const progressAuditInterval = time.Hour

type historyCursor struct {
	activity       int64
	observed       int64 // last complete snapshot
	head           int64
	total          int
	overlapDigest  string
	auditAttempted int64
	auditPending   bool
}

type progressImport struct {
	client  *Client
	userID  int64
	link    string
	lease   int64
	retry   int64
	playing map[core.RatingKey]time.Time
	seasons map[core.RatingKey]bool
}

func (c *Client) checkProgress(ctx context.Context, userID int64, manual bool) (err error) {
	now := c.now()
	imp := progressImport{client: c, userID: userID, lease: now.Add(progressTimeout + time.Minute).UnixNano()}
	err = c.db.QueryRowContext(ctx, `UPDATE trakt_tokens SET progress_attempted=?, progress_lease=?
		WHERE user_id=? AND direction IN ('receive','both') AND progress_lease<=? AND progress_retry<=?
		AND (?=1 OR progress_attempted<=?) RETURNING link_id`, now.UnixNano(), imp.lease, userID, now.UnixNano(), now.UnixNano(),
		boolInt(manual), now.Add(-progressInterval).UnixNano()).Scan(&imp.link)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	imported := 0
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, finishErr := c.db.ExecContext(cleanup, `UPDATE trakt_tokens SET progress_lease=0, progress_checked=?,
			progress_imported=?, progress_failed=?, progress_retry=? WHERE user_id=? AND link_id=? AND progress_lease=?`,
			c.now().UnixNano(), imported, boolInt(err != nil), imp.retry, userID, imp.link, imp.lease)
		err = errors.Join(err, finishErr)
	}()
	ctx = state.WithRemoteWatchGuard(ctx, imp.guard)
	var activities *progressActivities
	if _, err := imp.get(ctx, "last_activities", &activities); err != nil {
		return err
	}
	if activities == nil {
		return errors.New("trakt: missing progress activity")
	}
	sections := []progressSection{
		{media: "movies", activity: activities.Movies.Watched, activityKnown: activities.Movies.watchedKnown},
		{media: "episodes", activity: activities.Episodes.Watched, activityKnown: activities.Episodes.watchedKnown},
		{media: "movies", playback: true, activity: activities.Movies.Paused, activityKnown: activities.Movies.pausedKnown},
		{media: "episodes", playback: true, activity: activities.Episodes.Paused, activityKnown: activities.Episodes.pausedKnown},
	}
	var sectionErr error
	var retrySections []progressSection
	for _, section := range sections {
		n, err := imp.readSection(ctx, section, now, manual)
		imported += n
		if err == nil {
			retrySections = append(retrySections, section)
		} else {
			sectionErr = errors.Join(sectionErr, fmt.Errorf("%s: %w", section.path(), err))
			if ctx.Err() != nil || imp.retry != 0 || errors.Is(err, errProgressLinkChanged) ||
				errors.Is(err, ErrNotConnected) || errors.Is(err, ErrRevoked) || errors.Is(err, ErrNotConfigured) {
				break
			}
		}
	}
	// Apply retries after fetching so a complete snapshot discards deleted
	// history and stopped playback before either can be imported.
	imp.seasons = make(map[core.RatingKey]bool)
	for _, section := range retrySections {
		n, err := imp.retryUnmatched(ctx, section, now)
		imported += n
		if err != nil {
			return errors.Join(sectionErr, fmt.Errorf("%s unmatched: %w", section.path(), err))
		}
	}
	return sectionErr
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// A no-op write locks the same token row as disconnect, relink and SetDirection.
// It fences writes on both SQLite and Postgres, including from other nodes.
func (imp *progressImport) guard(ctx context.Context, tx *sql.Tx) error {
	if !imp.client.Enabled() {
		return ErrNotConfigured
	}
	res, err := tx.ExecContext(ctx, `UPDATE trakt_tokens SET progress_lease=progress_lease
		WHERE user_id=? AND link_id=? AND progress_lease=? AND direction IN ('receive','both')`, imp.userID, imp.link, imp.lease)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return errProgressLinkChanged
	}
	return err
}

func (imp *progressImport) get(ctx context.Context, path string, out any) (http.Header, error) {
	c := imp.client
	if !c.Enabled() {
		return nil, ErrNotConfigured
	}
	var headers http.Header
	status, body, err := c.authedRequest(ctx, imp.userID, &imp.link, http.MethodGet, "/sync/"+path, nil, &headers)
	if status == http.StatusTooManyRequests {
		now := c.now()
		wait, ok := retryafter.Parse(headers.Get("Retry-After"), now, 0)
		if !ok {
			wait = progressInterval
		}
		imp.retry = now.Add(wait).UnixNano()
	}
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, traktStatus(status)
	}
	return headers, json.Unmarshal(body, out)
}

type progressItem struct {
	ID              int64     `json:"id"`
	Watched         time.Time `json:"watched_at"`
	Paused          time.Time `json:"paused_at"`
	Progress        float64   `json:"progress"`
	progressPresent bool
	Movie           traktTitle `json:"movie"`
	Show            traktTitle `json:"show"`
	Episode         struct {
		traktTitle
		Season int `json:"season"`
		Number int `json:"number"`
	} `json:"episode"`
}

// Keep zero as a valid percentage while rejecting absent and null values.
func (it *progressItem) UnmarshalJSON(data []byte) error {
	type fields progressItem
	row := struct {
		*fields
		Progress *float64 `json:"progress"`
	}{fields: (*fields)(it)}
	if err := json.Unmarshal(data, &row); err != nil {
		return err
	}
	it.progressPresent = row.Progress != nil
	if row.Progress != nil {
		it.Progress = *row.Progress
	}
	return nil
}

func (it progressItem) eventTime(playback bool) time.Time {
	if playback {
		return it.Paused
	}
	return it.Watched
}

type remoteItem struct {
	key         core.RatingKey
	title       string
	at          int64
	progress    float64
	observed    int64
	matchData   string
	fingerprint string
	pending     bool
	rekeyed     int
}

func (imp *progressImport) liveClock(ctx context.Context, key core.RatingKey) time.Time {
	if imp.client.playbackActivity == nil {
		return time.Time{}
	}
	if imp.playing == nil {
		imp.refreshActivity(ctx)
	}
	return imp.playing[key]
}

func (imp *progressImport) refreshActivity(ctx context.Context) {
	if imp.client.playbackActivity != nil {
		imp.playing = imp.client.playbackActivity(ctx, imp.userID)
		if imp.playing == nil {
			imp.playing = map[core.RatingKey]time.Time{}
		}
	}
}

func (imp *progressImport) readSection(ctx context.Context, section progressSection, observed time.Time, manual bool) (int, error) {
	db, path := imp.client.db, section.path()
	var prior historyCursor
	var pending int
	err := db.QueryRowContext(ctx, `SELECT activity,observed,head,total,overlap_digest,audit_attempted,audit_pending
		FROM trakt_progress_cursor WHERE user_id=? AND section=?`, imp.userID, path).
		Scan(&prior.activity, &prior.observed, &prior.head, &prior.total, &prior.overlapDigest, &prior.auditAttempted, &pending)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	prior.auditPending = pending != 0
	lastAudit := time.Unix(0, max(prior.observed, prior.auditAttempted))
	forceHistory := manual && !section.playback
	var audit bool
	if !observed.Before(lastAudit.Add(progressAuditInterval)) {
		audit = prior.observed == 0 && !section.activityKnown || prior.observed != 0 && (section.playback || !manual && prior.auditPending)
		if !audit && !manual {
			// Rows stored before match data existed need one complete read to
			// recover their provider IDs. After that the retry queue handles
			// them, so history that can never match does not force hourly reads.
			err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM trakt_progress_item
				WHERE user_id=? AND section=? AND rating_key=0 AND match_data='')`, imp.userID, path).Scan(&audit)
			if err != nil {
				return 0, err
			}
		}
	}
	activity := prior.activity
	if !section.activity.IsZero() {
		activity = max(activity, section.activity.UnixNano())
	}
	if !forceHistory && !audit && activity == prior.activity {
		return 0, nil
	}
	if audit {
		// Persist the attempt before contacting Trakt. Failed snapshots and
		// process restarts must still respect the hourly audit interval.
		if err := imp.markAudit(ctx, path, observed); err != nil {
			return 0, err
		}
	}
	snapshot, err := imp.fetchSection(ctx, section, prior, audit || forceHistory)
	if err != nil {
		return 0, err
	}
	remote, full := snapshot.items, snapshot.full
	old, err := imp.previousItems(ctx, path, remote, full)
	if err != nil {
		return 0, err
	}
	// Changed evidence can displace an existing binding. Only a complete
	// read can tell whether another remote row still points at that title.
	if !full {
		for id, prev := range old {
			if prev.key != 0 && prev.fingerprint != remote[id].providerFingerprint(section.media) {
				snapshot, err = imp.fetchSection(ctx, section, prior, true)
				if err != nil {
					return 0, err
				}
				remote, full = snapshot.items, snapshot.full
				old, err = imp.previousItems(ctx, path, remote, full)
				if err != nil {
					return 0, err
				}
				break
			}
		}
	}
	imp.refreshActivity(ctx)
	changed := make(map[int64]remoteItem)
	present := make(map[core.RatingKey]bool)
	displaced := make(map[core.RatingKey]int64)
	imported := 0
	for id, item := range remote {
		prev := old[id]
		delete(old, id)
		at := item.eventTime(section.playback).UnixNano()
		fingerprint := item.providerFingerprint(section.media)
		sameBinding := prev.key != 0 && prev.fingerprint == fingerprint
		if !full && prev.at > at || sameBinding && !prev.pending && prev.at == at && prev.progress == item.Progress {
			present[prev.key] = true
			continue
		}

		var title *core.Title
		var label string
		if sameBinding && prev.rekeyed != 0 {
			// A local rematch moves the binding transactionally. Keep using
			// it while Trakt reports the same identity.
			title, err = imp.client.progressCatalog.StoredTitle(ctx, prev.key)
			if errors.Is(err, core.ErrNotFound) {
				err = nil
			}
			label = prev.title
		} else {
			title, label, err = imp.client.resolveProgress(ctx, section.media, item)
		}
		if err != nil {
			return imported, err
		}
		cur := remoteItem{title: label, at: at, progress: item.Progress, observed: observed.UnixNano(), fingerprint: fingerprint}
		if sameBinding {
			cur.rekeyed = prev.rekeyed
		}
		deferred := title == nil
		if title != nil {
			cur.key = title.Key
			present[cur.key] = true
			// Keep the flag when a deleted repeat play exposes an older one.
			if cur.at >= prev.at || cur.key != prev.key {
				result, err := imp.applyItem(ctx, section, item, title)
				imported += result.count()
				if err != nil {
					return imported, err
				}
				deferred = result == progressDeferred
			}
		}
		if full && prev.key != 0 && prev.key != cur.key && (title != nil || !sameBinding) {
			displaced[prev.key] = max(displaced[prev.key], prev.at)
		}
		if deferred {
			data, err := json.Marshal(item)
			if err != nil {
				return imported, err
			}
			cur.matchData = string(data)
		}
		changed[id] = cur
	}

	if full && prior.observed != 0 {
		removedAt := section.activity
		if activity == prior.activity {
			removedAt = observed
		}
		for _, item := range old {
			if item.key != 0 {
				displaced[item.key] = max(displaced[item.key], prior.observed, item.observed)
			}
		}
		if len(displaced) > 0 {
			imp.refreshActivity(ctx)
		}
		for key, previous := range displaced {
			if present[key] {
				continue
			}
			n, err := imp.removeItem(ctx, section, key, removedAt, time.Unix(0, previous))
			imported += n
			if err != nil {
				return imported, err
			}
		}
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return imported, err
	}
	defer tx.Rollback()
	if err := imp.guard(ctx, tx); err != nil {
		return imported, err
	}
	for id := range old {
		if _, err := tx.ExecContext(ctx, `DELETE FROM trakt_progress_item WHERE user_id=? AND section=? AND trakt_id=?`, imp.userID, path, id); err != nil {
			return imported, err
		}
	}
	for id, item := range changed {
		var attempted int64
		if item.key != 0 && item.matchData != "" {
			attempted = observed.UnixNano()
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO trakt_progress_item(user_id,section,trakt_id,rating_key,title,event_at,progress,observed,match_data,provider_fingerprint,binding_rekeyed,match_attempted)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(user_id,section,trakt_id) DO UPDATE SET rating_key=excluded.rating_key,
			title=excluded.title,event_at=excluded.event_at,progress=excluded.progress,observed=excluded.observed,match_data=excluded.match_data,
			provider_fingerprint=excluded.provider_fingerprint,binding_rekeyed=excluded.binding_rekeyed,
			match_attempted=excluded.match_attempted`,
			imp.userID, path, id, item.key, item.title, item.at, item.progress, item.observed, item.matchData, item.fingerprint, item.rekeyed, attempted); err != nil {
			return imported, err
		}
	}
	lastFull := prior.observed
	if full {
		lastFull = observed.UnixNano()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO trakt_progress_cursor(user_id,section,activity,observed,head,total,overlap_digest,audit_pending)
		VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(user_id,section) DO UPDATE SET activity=excluded.activity,observed=excluded.observed,
		head=excluded.head,total=excluded.total,overlap_digest=excluded.overlap_digest,audit_pending=excluded.audit_pending`,
		imp.userID, path, activity, lastFull, snapshot.head, snapshot.total, snapshot.overlapDigest, boolInt(!full))
	if err != nil {
		return imported, err
	}
	return imported, tx.Commit()
}

func (imp *progressImport) markAudit(ctx context.Context, path string, observed time.Time) error {
	tx, err := imp.client.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := imp.guard(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO trakt_progress_cursor(user_id, section, activity, observed, head, total, audit_attempted) VALUES(?,?,0,0,0,0,?)
		ON CONFLICT(user_id,section) DO UPDATE SET audit_attempted=excluded.audit_attempted`,
		imp.userID, path, observed.UnixNano()); err != nil {
		return err
	}
	return tx.Commit()
}

const (
	progressPageSize      = 250
	historyOverlap        = progressPageSize
	historySnapshotPages  = 100
	playbackSnapshotPages = 20
)

type progressSnapshot struct {
	items         map[int64]progressItem
	head          int64
	total         int
	full          bool
	overlapDigest string
}

func historyDigest(items []progressItem, media string) string {
	digest := sha256.New()
	for _, item := range items {
		_, _ = fmt.Fprintf(digest, "%d:%d:%d:%s\n", item.ID, item.mediaID(media), item.Watched.UnixNano(), item.providerFingerprint(media))
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// Validate the overlap before using the append shortcut. A matching count and
// head alone can hide compensating edits. A matching window proves only that
// window, so active viewers also reconcile the unverified tail periodically.
// Only a complete snapshot is allowed to remove missing items.
func (imp *progressImport) fetchSection(ctx context.Context, section progressSection, prior historyCursor, forceFull bool) (progressSnapshot, error) {
	snapshot := progressSnapshot{items: make(map[int64]progressItem)}
	seen := make(map[int64]struct{})
	var window []progressItem
	var overlap []progressItem
	overlapSize := min(historyOverlap, prior.total)
	tryAppend := !section.playback && !forceFull && prior.overlapDigest != "" && overlapSize > 0
	maxPages := historySnapshotPages
	if section.playback {
		maxPages = playbackSnapshotPages
	}
	count, total, last := 0, -1, 0
	for page := 1; ; page++ {
		if page > maxPages && (section.playback || page > maxPages+1 || count != maxPages*progressPageSize) {
			return progressSnapshot{}, errors.New("trakt: progress snapshot exceeds page limit")
		}
		var batch []progressItem
		h, err := imp.get(ctx, fmt.Sprintf("%s?page=%d&limit=%d", section.path(), page, progressPageSize), &batch)
		if err != nil {
			return progressSnapshot{}, err
		}
		if batch == nil || len(batch) > progressPageSize {
			return progressSnapshot{}, errors.New("trakt: invalid progress snapshot page")
		}
		if page > maxPages && len(batch) > 0 {
			return progressSnapshot{}, errors.New("trakt: progress snapshot exceeds item limit")
		}
		if n, err := strconv.Atoi(h.Get("X-Pagination-Page-Count")); err == nil {
			last = max(last, n)
		}
		if n, err := strconv.Atoi(h.Get("X-Pagination-Item-Count")); err == nil {
			if total >= 0 && n != total {
				if section.playback {
					return progressSnapshot{}, errors.New("trakt: progress snapshot changed during pagination")
				}
				// History pages can report stale lower totals. A conflicting
				// count cannot establish that the change was append-only.
				tryAppend = false
			}
			total = max(total, n)
		}
		var overlapMatched bool
		for _, item := range batch {
			if _, duplicate := seen[item.ID]; duplicate {
				return progressSnapshot{}, errors.New("trakt: progress snapshot changed during pagination")
			}
			seen[item.ID] = struct{}{}
			id, at := item.mediaID(section.media), item.eventTime(section.playback)
			if id <= 0 || item.ID <= 0 || at.IsZero() || section.playback && (!item.progressPresent || math.IsNaN(item.Progress) || math.IsInf(item.Progress, 0) || item.Progress < 0 || item.Progress > 100) {
				return progressSnapshot{}, errors.New("trakt: invalid progress item")
			}
			if count == 0 {
				snapshot.head = item.ID
			}
			if !section.playback && len(window) < historyOverlap {
				window = append(window, item)
			}
			if tryAppend && (len(overlap) > 0 || item.ID == prior.head && count > 0 && total == prior.total+count) {
				overlap = append(overlap, item)
				if len(overlap) == overlapSize {
					overlapMatched = historyDigest(overlap, section.media) == prior.overlapDigest
					tryAppend = false
				}
			}
			count++
			if prev, exists := snapshot.items[id]; !exists || at.After(prev.eventTime(section.playback)) ||
				at.Equal(prev.eventTime(section.playback)) && item.ID > prev.ID {
				snapshot.items[id] = item
			}
		}
		if section.playback && total >= 0 && count > total || len(batch) == 0 && page < last {
			return progressSnapshot{}, errors.New("trakt: progress snapshot changed during pagination")
		}
		// History counts are advisory. Read through a short or empty final
		// page before treating the plays actually returned as authoritative.
		complete := len(batch) < progressPageSize && page >= last
		if section.playback {
			complete = len(batch) == 0 || last > 0 && page >= last ||
				last == 0 && (len(batch) < progressPageSize || count == total)
		}
		if complete {
			if total >= 0 && count != total {
				if section.playback {
					return progressSnapshot{}, errors.New("trakt: progress snapshot changed during pagination")
				}
				imp.client.log.DebugContext(ctx, "trakt history item count differs from pagination header",
					"user", imp.userID, "section", section.path(), "count", count,
					"reported_count", total, "reported_count_delta", total-count, "page", page, "reported_pages", last)
			}
			snapshot.full, snapshot.total = true, count
			break
		}
		if overlapMatched && count <= total {
			snapshot.total = total
			break
		}
	}
	if !section.playback {
		snapshot.overlapDigest = historyDigest(window, section.media)
	}
	return snapshot, nil
}

func (it progressItem) mediaID(media string) int64 {
	if media == "movies" {
		return it.Movie.IDs.Trakt
	}
	return it.Episode.IDs.Trakt
}

func (it progressItem) providerFingerprint(media string) string {
	ids := it.Movie.IDs
	if media == "episodes" {
		ids = it.Episode.IDs
		// Show identity and coordinates are also used by episode retries.
		return fmt.Sprintf("%d:%d:%q/%d:%d:%q/%d/%d", ids.TMDB, ids.TVDB, ids.IMDB,
			it.Show.IDs.TMDB, it.Show.IDs.TVDB, it.Show.IDs.IMDB, it.Episode.Season, it.Episode.Number)
	}
	return fmt.Sprintf("%d:%d:%q", ids.TMDB, ids.TVDB, ids.IMDB)
}

func (imp *progressImport) previousItems(ctx context.Context, path string, remote map[int64]progressItem, full bool) (map[int64]remoteItem, error) {
	db := imp.client.db
	old := make(map[int64]remoteItem)
	const query = `SELECT trakt_id,rating_key,title,event_at,progress,observed,provider_fingerprint,match_data<>'',binding_rekeyed FROM trakt_progress_item WHERE user_id=? AND section=?`
	if !full {
		for id := range remote {
			var it remoteItem
			err := db.QueryRowContext(ctx, query+` AND trakt_id=?`, imp.userID, path, id).Scan(&id, &it.key, &it.title, &it.at, &it.progress, &it.observed, &it.fingerprint, &it.pending, &it.rekeyed)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			old[id] = it
		}
		return old, nil
	}
	rows, err := db.QueryContext(ctx, query, imp.userID, path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var it remoteItem
		if err := rows.Scan(&id, &it.key, &it.title, &it.at, &it.progress, &it.observed, &it.fingerprint, &it.pending, &it.rekeyed); err != nil {
			return nil, err
		}
		old[id] = it
	}
	return old, rows.Err()
}
