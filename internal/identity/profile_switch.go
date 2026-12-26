package identity

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

const profileSurface = "vela"
const profileReplayLifetime = 2 * time.Minute

// family, then session state, then grant authorization. The same view of
// eligibility is used for both discovery and the locked switch transaction.
const profileSession = `
WITH s AS (
 SELECT f.id AS family_id, COALESCE(p.id,'') AS session_id, COALESCE(p.generation,0) AS generation,
 COALESCE(p.anchor_id,f.viewer_id) AS anchor_id, f.viewer_id AS active_id,f.absolute_expiry
 FROM identity_refresh_families f JOIN identity_grants g ON g.hash=f.access_hash
 LEFT JOIN vela_profile_sessions p ON p.family_id=f.id
 JOIN auth_users a ON a.id=COALESCE(p.anchor_id,f.viewer_id)
 JOIN auth_users b ON b.id=f.viewer_id
 WHERE f.access_hash=? AND f.device_id=? AND f.surface='vela' AND f.revoked=0 AND g.revoked=0
 AND f.absolute_expiry>? AND f.idle_expiry>? AND g.expires>? AND a.active=1 AND b.active=1
 AND NOT EXISTS (
  SELECT 1 FROM identity_refresh_families other
  WHERE other.access_hash=f.access_hash AND other.surface=f.surface AND other.device_id=f.device_id
  AND other.revoked=0 AND other.id<>f.id
 )
)
`

const profileCandidateColumns = `
SELECT u.id,u.username,u.title,u.profile_name,p.password_hash,p.revision,s.active_id,s.anchor_id,s.family_id,s.session_id,s.generation,s.absolute_expiry
`

const profileCandidateEligibility = `
LEFT JOIN vela_profile_pins p ON p.viewer_id=u.id
WHERE u.active=1 AND u.origin<>'dlna_guest'
AND (u.id=s.active_id OR ((p.viewer_id IS NOT NULL OR NOT ` + profileRequiresPIN + ` )
 AND (u.id=s.anchor_id OR ` + profileCommonGroup + `)))
`

const profileCandidates = profileSession + profileCandidateColumns +
	` FROM s CROSS JOIN auth_users u ` + profileCandidateEligibility

type profileCandidate struct {
	profile                              frontend.Profile
	sortName                             string
	pin                                  sql.NullString
	pinRevision                          sql.NullInt64
	active, anchor, generation, deadline int64
	family, session                      string
}

type profileScanner interface{ Scan(...any) error }

func scanProfileCandidate(row profileScanner) (profileCandidate, error) {
	var c profileCandidate
	var u core.Viewer
	err := row.Scan(&u.ID, &u.Username, &u.Title, &u.ProfileName, &c.pin, &c.pinRevision, &c.active, &c.anchor, &c.family, &c.session, &c.generation, &c.deadline)
	if errors.Is(err, sql.ErrNoRows) {
		err = core.ErrNotFound
	}
	c.profile = frontend.Profile{ID: u.ID, Name: frontend.ViewerDisplayName(&u), PINRequired: c.pin.Valid}
	c.sortName = cmp.Or(u.ProfileName, u.Username, u.Title)
	return c, err
}

func (g *Grants) ProfileSwitchingAvailable() bool { return g.sealer != nil }

func (g *Grants) Profiles(ctx context.Context, credential string, device core.Device) (frontend.Profile, []frontend.Profile, error) {
	prior, ok := grantHash(credential)
	if !g.ProfileSwitchingAvailable() || !ok || device.ID == "" {
		return frontend.Profile{}, nil, core.ErrUnauthorized
	}
	viewer, _, err := g.ResolveDevice(ctx, profileSurface, credential, device)
	if err != nil {
		return frontend.Profile{}, nil, err
	}
	now := g.now().UnixMilli()
	// Drive the list from the active profile, its anchor, and their shared
	// groups. Unrelated accounts cannot contribute a candidate.
	query := profileSession + `, candidates(viewer_id) AS (
		SELECT active_id FROM s UNION SELECT anchor_id FROM s UNION
		SELECT c.viewer_id FROM s JOIN vela_profile_group_members a ON a.viewer_id=s.anchor_id
		JOIN vela_profile_group_members b ON b.group_id=a.group_id AND b.viewer_id=s.active_id
		JOIN vela_profile_group_members c ON c.group_id=a.group_id
	)` + profileCandidateColumns + `
	FROM candidates CROSS JOIN auth_users u CROSS JOIN s
	` + profileCandidateEligibility + ` AND u.id=candidates.viewer_id`
	sqlite := store.DialectOf(g.db) == store.SQLite
	if !sqlite {
		query += ` ORDER BY LOWER(COALESCE(NULLIF(u.profile_name,''),NULLIF(u.username,''),u.title)),u.id`
	}
	rows, err := g.db.QueryContext(ctx, query, prior, device.ID, now, now, now)
	if err != nil {
		return frontend.Profile{}, nil, err
	}
	defer rows.Close()
	active := frontend.Profile{}
	candidates := []profileCandidate{}
	for rows.Next() {
		c, err := scanProfileCandidate(rows)
		if err != nil {
			return frontend.Profile{}, nil, err
		}
		if c.profile.ID == c.active {
			active = c.profile
		} else {
			candidates = append(candidates, c)
		}
	}
	if err := rows.Err(); err != nil {
		return frontend.Profile{}, nil, err
	}
	if sqlite {
		// SQLite LOWER folds ASCII only. Keep the previous wire order.
		for i := range candidates {
			candidates[i].sortName = strings.Map(func(r rune) rune {
				if r >= 'A' && r <= 'Z' {
					return r + ('a' - 'A')
				}
				return r
			}, candidates[i].sortName)
		}
		slices.SortFunc(candidates, func(a, b profileCandidate) int {
			return cmp.Or(cmp.Compare(a.sortName, b.sortName), cmp.Compare(a.profile.ID, b.profile.ID))
		})
	}
	alternatives := make([]frontend.Profile, 0, len(candidates))
	for _, c := range candidates {
		alternatives = append(alternatives, c.profile)
	}
	if active.ID == 0 {
		// Older grants can still show their signed-in profile. Alternatives
		// require a current refresh family so switching can retire its scope.
		var hasFamily bool
		if err := g.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM identity_refresh_tokens WHERE access_hash=?)`, prior).Scan(&hasFamily); err != nil {
			return frontend.Profile{}, nil, err
		}
		if !hasFamily {
			pin, err := g.ProfilePINSet(ctx, viewer.ID)
			return frontend.Profile{ID: viewer.ID, Name: frontend.ViewerDisplayName(viewer), PINRequired: pin}, alternatives, err
		}
	}
	if active.ID != viewer.ID {
		return frontend.Profile{}, nil, core.ErrUnauthorized
	}
	return active, alternatives, nil
}

func (g *Grants) SwitchProfile(ctx context.Context, req frontend.ProfileSwitchRequest) (frontend.ProfileSwitchResult, error) {
	var result frontend.ProfileSwitchResult
	prior, ok := grantHash(req.Credential)
	if !g.ProfileSwitchingAvailable() || !ok || req.Device.ID == "" {
		return result, core.ErrUnauthorized
	}
	now := g.now().UnixMilli()
	query := profileCandidates + ` AND u.id=? AND u.id<>s.active_id`
	candidate, err := scanProfileCandidate(g.db.QueryRowContext(ctx, query, prior, req.Device.ID, now, now, now, req.TargetID))
	var viewerJSON []byte
	if err == nil {
		if err = g.RecheckSignIn(ctx, candidate.anchor); err != nil {
			return result, err
		}
		if err = g.RecheckSignIn(ctx, req.TargetID); err != nil {
			return result, err
		}
		viewer, err := g.viewers.ActiveUser(ctx, req.TargetID)
		if err != nil {
			return result, err
		}
		if viewerJSON, err = req.ProjectViewer(viewer); err != nil {
			return result, err
		}
	} else if !errors.Is(err, core.ErrNotFound) {
		return result, err
	} else {
		var known bool
		err = g.db.QueryRowContext(ctx, `SELECT EXISTS (
		 SELECT 1 FROM identity_grants WHERE hash=? AND surface='vela' AND device_id=? AND revoked=0
		 UNION ALL
		 SELECT 1 FROM vela_profile_switch_replays WHERE prior_hash=? AND device_id=? AND request_key=? AND expires>?
		)`, prior, req.Device.ID, prior, req.Device.ID, req.Key, now).Scan(&known)
		if err != nil {
			return result, err
		}
		if !known {
			return result, core.ErrUnauthorized
		}
	}

	// Reserve a KDF slot before the write lock. Rate limits and the version
	// check still run under the lock, before the password hash comparison.
	if candidate.pin.Valid && req.PIN != "" {
		select {
		case loginKDFSlots <- struct{}{}:
			defer func() { <-loginKDFSlots }()
		case <-ctx.Done():
			return result, ctx.Err()
		}
	}
	tx, err := g.beginProfiles(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	now = g.now().UnixMilli()
	if replay, found, err := g.replayProfileSwitch(ctx, tx, prior, req.Device.ID, req.Key, req.Body, now); found || err != nil {
		return replay, err
	}
	current, err := scanProfileCandidate(tx.QueryRowContext(ctx, query, prior, req.Device.ID, now, now, now, req.TargetID))
	if errors.Is(err, core.ErrNotFound) {
		var live bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS (`+profileCandidates+` AND u.id=s.active_id)`, prior, req.Device.ID, now, now, now).Scan(&live); err != nil {
			return result, err
		}
		if live {
			return result, core.ErrNotFound
		}
		return result, core.ErrUnauthorized
	}
	if err != nil {
		return result, err
	}
	if viewerJSON == nil || current.family != candidate.family || current.pinRevision != candidate.pinRevision || current.pin != candidate.pin {
		return result, core.ErrUnauthorized
	}
	if current.pin.Valid {
		if req.PIN == "" {
			return result, frontend.ErrProfilePINRequired
		}
		if err := countProfileAttempts(ctx, tx, req.TargetID, req.Device.ID, now); err != nil {
			return result, err
		}
		if !validProfilePIN(req.PIN) || !verifyPassword(current.pin.String, req.PIN) {
			if err := tx.Commit(); err != nil {
				return result, err
			}
			return result, frontend.ErrProfilePINIncorrect
		}
	}
	if err := lockRefreshViewer(ctx, tx, current.active); err != nil {
		return result, err
	}
	credentials, err := g.replaceProfileFamily(ctx, tx, current, req.TargetID, req.Device, prior, now, false)
	if err != nil {
		return result, err
	}
	result = frontend.ProfileSwitchResult{
		AccessToken: credentials.access, RefreshToken: credentials.refresh, ExpiresAt: time.UnixMilli(credentials.expires).UTC().Truncate(time.Second),
		Viewer: viewerJSON, RetiredScope: current.family,
	}
	digestKey, err := randomCredential("pd_")
	if err != nil {
		return frontend.ProfileSwitchResult{}, err
	}
	bytes, err := json.Marshal(profileReplayPayload{Key: digestKey, Result: result})
	if err != nil {
		return frontend.ProfileSwitchResult{}, err
	}
	sealed, err := g.sealer.SealField(string(bytes), "vela_profile_switch_replays", "sealed_response", prior, req.Device.ID, req.Key)
	if err != nil || !config.IsSealed(sealed) {
		return frontend.ProfileSwitchResult{}, config.ErrSealedWithoutKey
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO vela_profile_switch_replays(prior_hash,device_id,request_key,request_digest,session_id,generation,access_hash,sealed_response,expires)
	VALUES(?,?,?,?,?,?,?,?,?)`, prior, req.Device.ID, req.Key, profileRequestDigest(digestKey, req.Body), credentials.session, current.generation+1, credentials.hash, sealed, now+profileReplayLifetime.Milliseconds()); err != nil {
		return frontend.ProfileSwitchResult{}, err
	}
	if err := g.commitProfiles(tx); err != nil {
		return frontend.ProfileSwitchResult{}, err
	}
	g.notifyProfileRevocations([]string{current.family})
	g.emitRevoked(current.active, "device", "profile_switch")
	return result, nil
}

type profileReplayPayload struct {
	Key    string                       `json:"key"`
	Result frontend.ProfileSwitchResult `json:"result"`
}

// The replay MAC key lives only inside the sealed payload. Neither a database
// reader nor someone holding the prior credential can verify PIN guesses.
func profileRequestDigest(key string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func (g *Grants) replayProfileSwitch(ctx context.Context, tx *sql.Tx, prior, device, key string, body []byte, now int64) (frontend.ProfileSwitchResult, bool, error) {
	var result frontend.ProfileSwitchResult
	var stored, sealed string
	err := tx.QueryRowContext(ctx, `SELECT r.request_digest,r.sealed_response FROM vela_profile_switch_replays r
	JOIN vela_profile_sessions s ON s.id=r.session_id AND s.generation=r.generation
	JOIN identity_refresh_families f ON f.id=s.family_id AND f.access_hash=r.access_hash
	JOIN identity_grants g ON g.hash=f.access_hash
	WHERE r.prior_hash=? AND r.device_id=? AND r.request_key=? AND r.expires>? AND f.revoked=0
	AND f.idle_expiry>? AND f.absolute_expiry>? AND g.revoked=0 AND g.expires>?`, prior, device, key, now, now, now, now).Scan(&stored, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return result, false, nil
	}
	if err != nil {
		return result, false, err
	}
	plain, legacy, err := g.sealer.OpenField(sealed, "vela_profile_switch_replays", "sealed_response", prior, device, key)
	if err != nil {
		return result, true, err
	}
	if legacy {
		return result, true, core.ErrUnauthorized
	}
	var payload profileReplayPayload
	if err := json.Unmarshal([]byte(plain), &payload); err != nil {
		return result, true, err
	}
	if !hmac.Equal([]byte(stored), []byte(profileRequestDigest(payload.Key, body))) {
		return result, true, frontend.ErrProfileRequestConflict
	}
	return payload.Result, true, nil
}

type profileCredentials struct {
	access, refresh, hash, session string
	expires                        int64
}

func (g *Grants) replaceProfileFamily(ctx context.Context, tx *sql.Tx, c profileCandidate, target int64, d core.Device, prior string, now int64, returning bool) (profileCredentials, error) {
	result := profileCredentials{session: c.session, expires: min(c.deadline, now+g.ttl.Milliseconds())}
	var err error
	result.access, err = randomCredential(grantPrefix)
	if err != nil {
		return result, err
	}
	result.hash, _ = grantHash(result.access)
	result.refresh, err = randomCredential(refreshPrefix)
	if err != nil {
		return result, err
	}
	rh, _ := refreshHash(result.refresh)
	family, err := randomCredential("f_")
	if err != nil {
		return result, err
	}
	err = tx.QueryRowContext(ctx, `UPDATE identity_refresh_families SET revoked=1 WHERE id=? AND access_hash=? AND revoked=0 RETURNING id`, c.family, prior).Scan(&c.family)
	if errors.Is(err, sql.ErrNoRows) {
		return result, core.ErrUnauthorized
	}
	if err != nil {
		return result, err
	}
	if !returning {
		err = tx.QueryRowContext(ctx, `UPDATE identity_grants SET revoked=1 WHERE hash=? AND revoked=0 RETURNING hash`, prior).Scan(&prior)
		if errors.Is(err, sql.ErrNoRows) {
			return result, core.ErrUnauthorized
		}
		if err != nil {
			return result, err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO identity_grants(hash,viewer_id,surface,device_id,client,product,version,created,last_used,expires)
	SELECT ?,?,'vela',device_id,COALESCE(NULLIF(?,''),client),COALESCE(NULLIF(?,''),product),COALESCE(NULLIF(?,''),version),?,?,?
	FROM identity_grants WHERE hash=?`, result.hash, target, d.Client, d.Product, d.Version, now, now, result.expires, prior); err != nil {
		return result, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO identity_refresh_families(id,viewer_id,surface,device_id,current_hash,access_hash,absolute_expiry,idle_expiry)
	VALUES(?,?,'vela',?,?,?,?,?)`, family, target, d.ID, rh, result.hash, c.deadline, min(c.deadline, now+refreshIdle.Milliseconds())); err != nil {
		return result, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO identity_refresh_tokens(hash,family_id,access_hash) VALUES(?,?,?)`, rh, family, result.hash); err != nil {
		return result, err
	}
	if result.session == "" {
		result.session, err = randomCredential("ps_")
		if err != nil {
			return result, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO vela_profile_sessions(id,anchor_id,viewer_id,family_id,device_id,generation,absolute_expiry)
		VALUES(?,?,?,?,?,1,?)`, result.session, c.anchor, target, family, d.ID, c.deadline)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE vela_profile_sessions SET viewer_id=?,family_id=?,generation=generation+1,return_pending=0 WHERE id=?`, target, family, result.session)
	}
	return result, err
}

func countProfileAttempts(ctx context.Context, tx *sql.Tx, target int64, device string, now int64) error {
	type limit struct {
		key string
		max int
	}
	sum := sha256.Sum256([]byte(device))
	keys := []limit{{"target:" + strconv.FormatInt(target, 10), 5}, {"device:" + hex.EncodeToString(sum[:]), 10}}
	if ip, ok := frontend.ClientIP(ctx); ok {
		keys = append(keys, limit{"source:" + ip.Unmap().String(), 30})
	}
	for _, bucket := range keys {
		var count int
		var expires int64
		err := tx.QueryRowContext(ctx, `INSERT INTO vela_profile_pin_attempts(bucket,attempts,expires) VALUES(?,1,?)
		ON CONFLICT(bucket) DO UPDATE SET attempts=CASE WHEN vela_profile_pin_attempts.expires<=? THEN 1 ELSE vela_profile_pin_attempts.attempts+1 END,
		expires=CASE WHEN vela_profile_pin_attempts.expires<=? THEN excluded.expires ELSE vela_profile_pin_attempts.expires END
		RETURNING attempts,expires`, bucket.key, now+30000, now, now).Scan(&count, &expires)
		if err != nil {
			return err
		}
		if count > bucket.max {
			return &frontend.IdentityRateLimitError{RetryAfter: time.Duration(expires-now) * time.Millisecond}
		}
	}
	return nil
}

// A pending return can use only the current refresh token. The previous
// access grant was already revoked in the membership transaction.
func (g *Grants) returnProfileOnRefresh(ctx context.Context, tx *sql.Tx, refresh string, d core.Device) (profileCredentials, bool, error) {
	var c profileCandidate
	var access string
	now := g.now().UnixMilli()
	err := tx.QueryRowContext(ctx, `SELECT s.id,s.anchor_id,s.viewer_id,s.generation,s.absolute_expiry,f.id,f.access_hash
	FROM vela_profile_sessions s JOIN identity_refresh_families f ON f.id=s.family_id JOIN auth_users a ON a.id=s.anchor_id
	WHERE s.return_pending=1 AND s.device_id=? AND a.active=1 AND a.origin<>'dlna_guest'
	AND f.current_hash=? AND f.revoked=0 AND f.absolute_expiry>? AND f.idle_expiry>?`, d.ID, refresh, now, now).
		Scan(&c.session, &c.anchor, &c.active, &c.generation, &c.deadline, &c.family, &access)
	if errors.Is(err, sql.ErrNoRows) {
		return profileCredentials{}, false, nil
	}
	if err != nil {
		return profileCredentials{}, true, err
	}
	result, err := g.replaceProfileFamily(ctx, tx, c, c.anchor, d, access, now, true)
	if err != nil {
		return profileCredentials{}, true, err
	}
	if err := g.commitProfiles(tx); err != nil {
		return profileCredentials{}, true, err
	}
	return result, true, nil
}

// A switched viewer can use Vela but cannot mint an independent sign-in that
// bypasses the original anchor or the absolute refresh deadline.
func (g *Grants) ProfileCredentialCanSignIn(ctx context.Context, access string, d core.Device) (bool, error) {
	h, ok := grantHash(access)
	if !ok || d.ID == "" {
		return false, core.ErrUnauthorized
	}
	var derived bool
	err := g.db.QueryRowContext(ctx, `SELECT EXISTS (
	 SELECT 1 FROM identity_refresh_families f JOIN vela_profile_sessions s ON s.family_id=f.id
	 WHERE f.access_hash=g.hash AND s.anchor_id<>s.viewer_id
	) FROM identity_grants g JOIN auth_users u ON u.id=g.viewer_id
	WHERE g.hash=? AND g.surface='vela' AND g.device_id=? AND g.revoked=0 AND u.active=1`, h, d.ID).Scan(&derived)
	if errors.Is(err, sql.ErrNoRows) {
		return false, core.ErrUnauthorized
	}
	return !derived, err
}
