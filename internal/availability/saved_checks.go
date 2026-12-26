package availability

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const (
	positiveCheckAge = 6 * time.Hour
	negativeCheckAge = time.Hour
)

// A source check belongs to the connection that ran it. Quality and release
// rules can change independently of that connection.
type checkScopes struct {
	usenet, torrent string
}

func releaseCheckScopes(c config.Config) checkScopes {
	digest := func(settings any) string {
		raw, _ := json.Marshal(settings)
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:])
	}
	return checkScopes{
		usenet:  digest(c.Usenet.WithoutStreamParallelism()),
		torrent: digest(c.Debrid),
	}
}

func (s checkScopes) forProtocol(protocol string) string {
	switch protocol {
	case core.ProtocolTorrent:
		return s.torrent
	case core.ProtocolHTTP:
		return "http"
	default:
		return s.usenet
	}
}

// Source identity tracks changes that can replace the checked file. Search
// ranking, grab counts and cache hints may change without replacing that file.
func releaseCheckIdentity(r core.Release, protocol string) string {
	raw, _ := json.Marshal([]any{
		cmp.Or(r.Protocol, protocol, core.ProtocolUsenet), r.IndexerID, r.GUID, r.NZBURL,
		r.InfoHash, r.MagnetURL, r.Private, r.Target, r.FileName, r.StreamURL, r.StreamOrigin,
		r.StreamHeaders, r.StreamOnDemand, r.AddonStream,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (s *Service) reuseCheck(ctx context.Context, q queued, r core.Release, input discoverySnapshot) (bool, error) {
	var reason string
	var verified, expiry int64
	switch q.checkResult {
	case "verified":
		verified = q.checkAt
		expiry = q.checkAt + int64(positiveCheckAge.Seconds())
		reason = "Source passed a saved check"
	case "unavailable":
		expiry = q.checkAt + int64(negativeCheckAge.Seconds())
		reason = "Source was unavailable at the last check"
	default:
		return false, nil
	}
	if expiry <= input.now.Unix() {
		return false, nil
	}
	res, err := s.execPolicyWrite(ctx, input.policy, `UPDATE availability_releases
 SET state=?,reason=?,verified_at=?,policy=?,next_check=?,
 first_verified=CASE WHEN first_verified=0 AND ?>0 THEN ? ELSE first_verified END
 WHERE id=? AND rating_key=? AND source_id=? AND generation=? AND revision=? AND check_at=? AND check_result=? AND check_scope=?`,
		q.checkResult, reason, verified, input.policy, expiry, verified, verified,
		q.id, q.key, q.source, q.generation, q.revision, q.checkAt, q.checkResult, q.checkScope)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	r.ID = q.id
	s.publishConsoleEvidence(ctx, q.key, r, q.source, input.policy, -1)
	if verified > 0 {
		return true, s.openGate(ctx, input.gatePolicy, q.key, q.source, input.now.Unix())
	}
	return true, nil
}
