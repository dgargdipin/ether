package auth

import (
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// Legacy friend rows did not record title provenance. Infer the old
	// fallbacks from the stored profile and preserve other titles.
	store.Register("auth", 11, `ALTER TABLE auth_users ADD COLUMN plex_title_derived INTEGER NOT NULL DEFAULT 0;
UPDATE auth_users SET plex_title_derived=1
WHERE origin IN ('friend','validated') AND plex_id IS NOT NULL
  AND (title='' OR title=username OR title=email OR title=CAST(plex_id AS TEXT));`)
}

type plexProfile struct {
	uuid, username, title, email, thumb string
	titleDerived                        int
}

func normalizePlexProfile(id int64, uuid, username, title, email, thumb string) plexProfile {
	p := plexProfile{
		uuid:     strings.TrimSpace(uuid),
		username: strings.TrimSpace(username),
		title:    strings.TrimSpace(title),
		email:    strings.TrimSpace(email),
		thumb:    strings.TrimSpace(thumb),
	}
	if p.title == "" {
		p.titleDerived = 1
		p.title = plexViewerLabel(p.username, p.email, strconv.FormatInt(id, 10))
	}
	return p
}

func plexViewerLabel(username, title, fallback string) string {
	if username != "" {
		return username
	}
	if title != "" {
		return title
	}
	return fallback
}

// Match an explicit incoming title first. For partial updates, retain a
// previously explicit title or derive a label from the merged profile.
const mergePlexProfileSQL = `
	uuid=COALESCE(NULLIF(excluded.uuid,''),auth_users.uuid),
	username=COALESCE(NULLIF(excluded.username,''),auth_users.username),
	title=CASE
		WHEN excluded.plex_title_derived=0 THEN excluded.title
		WHEN auth_users.plex_title_derived=0 AND auth_users.title<>'' THEN auth_users.title
		ELSE COALESCE(NULLIF(excluded.username,''),NULLIF(auth_users.username,''),
			NULLIF(excluded.email,''),NULLIF(auth_users.email,''),CAST(auth_users.plex_id AS TEXT))
	END,
	plex_title_derived=CASE WHEN auth_users.title='' THEN excluded.plex_title_derived
		WHEN excluded.plex_title_derived=0 THEN 0 ELSE auth_users.plex_title_derived END,
	email=COALESCE(NULLIF(excluded.email,''),auth_users.email),
	thumb=COALESCE(NULLIF(excluded.thumb,''),auth_users.thumb),
`
