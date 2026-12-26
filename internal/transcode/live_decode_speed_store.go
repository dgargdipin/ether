package transcode

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("transcode", 8, `CREATE TABLE transcode_live_decode_speed (
 node TEXT NOT NULL, backend TEXT NOT NULL, device TEXT NOT NULL,
 identity TEXT NOT NULL, build TEXT NOT NULL, format TEXT NOT NULL, expires_at BIGINT NOT NULL,
 PRIMARY KEY(node, backend, device, identity, build, format));`)
}

const (
	slowLiveDecodeReason = "Live video decoding could not keep up"
	slowLiveDecodeTTL    = 7 * 24 * time.Hour
)

type liveDecodeSpeedKey struct {
	hardware *hardwareState
	format   string
}

func liveSpeedKey(st *hardwareState, r DecoderRequest) liveDecodeSpeedKey {
	v := r.InputVideo
	if v == nil || v.Codec == "" || v.Width <= 0 || v.Height <= 0 {
		return liveDecodeSpeedKey{}
	}
	scan := liveScan(v)
	source := sourceDecodeKey(st.hw, v)
	facts := []any{source.codec, source.profile, source.pixel, source.depth, v.Width, v.Height, scan, r.Format}
	if scan == "" {
		if r.LiveInputKey == "" {
			return liveDecodeSpeedKey{}
		}
		// A short live probe can identify the format without knowing its scan
		// type. Reuse this decision on the same input with the same facts.
		facts = append(facts, r.LiveInputKey)
	}
	format, _ := json.Marshal(facts)
	if st.liveSpeedIdentity != nil {
		st = st.liveSpeedIdentity
	}
	return liveDecodeSpeedKey{hardware: st, format: string(format)}
}

type liveDecodeSpeeds struct {
	mu     sync.Mutex
	slow   map[liveDecodeSpeedKey]int64
	diskMu sync.Mutex // Serialize writes, including a trial clearing an earlier failure.
}

func (s *liveDecodeSpeeds) expiry(key liveDecodeSpeedKey) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.slow[key]
}

func (s *liveDecodeSpeeds) wasSlow(key liveDecodeSpeedKey) bool {
	return key.hardware != nil && time.Now().UnixNano() < s.expiry(key)
}

func (s *liveDecodeSpeeds) set(key liveDecodeSpeedKey, until int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.slow == nil {
		s.slow = make(map[liveDecodeSpeedKey]int64)
	}
	s.slow[key] = until
}

func (s *liveDecodeSpeeds) remember(key liveDecodeSpeedKey) {
	if key.hardware != nil {
		until := time.Now().Add(slowLiveDecodeTTL).UnixNano()
		s.mu.Lock()
		now := time.Now().UnixNano()
		for previous, expiry := range s.slow {
			if expiry <= now {
				delete(s.slow, previous)
			}
		}
		s.mu.Unlock()
		s.set(key, until)
		s.persist(key, until, 0)
	}
}

func (s *liveDecodeSpeeds) forget(key liveDecodeSpeedKey, trialExpiry int64) {
	s.mu.Lock()
	if s.slow[key] != trialExpiry {
		s.mu.Unlock()
		return
	}
	delete(s.slow, key)
	s.mu.Unlock()
	s.persist(key, 0, trialExpiry)
}

func (s *liveDecodeSpeeds) persist(key liveDecodeSpeedKey, until, trialExpiry int64) {
	c, ok := key.hardware.feat.decode.(*decodeProbeCache)
	if !ok || c.db == nil || c.identity == nil {
		return
	}
	// Build and driver identification can take seconds. Keep it off playout.
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return
	}
	if c.nonblocking && (c.build == "" || c.deviceIdentity == "") {
		return // The playback path never runs identity probes.
	}
	c.wg.Go(func() {
		c.buildOnce.Do(c.identifyBuild)
		if c.build == "" || c.deviceIdentity == "" {
			return
		}
		s.diskMu.Lock()
		defer s.diskMu.Unlock()
		if s.expiry(key) != until {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		scope := liveDecodeStoreScope(c, key.hardware)
		var err error
		if until == 0 {
			_, err = c.db.ExecContext(ctx, `DELETE FROM transcode_live_decode_speed
 WHERE node=? AND backend=? AND device=? AND identity=? AND build=? AND format=? AND expires_at<=?`, append(scope, key.format, trialExpiry)...)
		} else {
			_, err = c.db.ExecContext(ctx, `INSERT INTO transcode_live_decode_speed
 (node, backend, device, identity, build, format, expires_at) VALUES (?,?,?,?,?,?,?)
 ON CONFLICT(node, backend, device, identity, build, format) DO UPDATE SET expires_at=excluded.expires_at
 WHERE excluded.expires_at > transcode_live_decode_speed.expires_at`,
				append(scope, key.format, until)...)
		}
		if err != nil && c.log != nil {
			c.log.Warn("Live video decoder speed could not be saved", "err", err)
		}
	})
}

func liveDecodeStoreScope(c *decodeProbeCache, st *hardwareState) []any {
	return []any{c.node, st.hw.Name, st.hw.Device, c.deviceIdentity, c.build}
}

func (s *liveDecodeSpeeds) load(ctx context.Context, st *hardwareState, c *decodeProbeCache) error {
	if c == nil || c.db == nil || c.identity == nil {
		return nil
	}
	read, cancel := context.WithTimeout(ctx, 2*time.Second)
	var found int
	err := c.db.QueryRowContext(read, `SELECT 1 FROM transcode_live_decode_speed
 WHERE node=? AND backend=? AND device=? LIMIT 1`, c.node, st.hw.Name, st.hw.Device).Scan(&found)
	cancel()
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	c.buildOnce.Do(c.identifyBuild)
	if c.build == "" || c.deviceIdentity == "" {
		return nil
	}
	s.diskMu.Lock()
	defer s.diskMu.Unlock()
	read, cancel = context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	scope := liveDecodeStoreScope(c, st)
	now := time.Now().UnixNano()
	if _, err := c.db.ExecContext(read, `DELETE FROM transcode_live_decode_speed
 WHERE node=? AND backend=? AND device=? AND (identity<>? OR build<>? OR expires_at<=?)`, append(scope, now)...); err != nil {
		return err
	}
	rows, err := c.db.QueryContext(read, `SELECT format, expires_at FROM transcode_live_decode_speed
 WHERE node=? AND backend=? AND device=? AND identity=? AND build=? AND expires_at>?`, append(scope, now)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		key := liveDecodeSpeedKey{hardware: st}
		var until int64
		if err := rows.Scan(&key.format, &until); err != nil {
			return err
		}
		s.set(key, until)
	}
	return rows.Err()
}
