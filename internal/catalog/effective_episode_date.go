package catalog

// episodeDateSQL resolves dates for the selected episode coordinates. A NULL
// timestamp means unknown. The manual order retains both date presence and
// precision even when the stored Unix timestamp is zero or at midnight.
// The caller supplies aliases t (title), d (release lock) and, when the
// canonical predicate is supplied, p (provider air).
func (c *Catalog) episodeDateSQL(provider, rawDate, canonical string) (timestamp, precise string) {
	manual := provider + "='manual'"
	var canonicalDate, canonicalPrecision string
	if canonical != "" {
		const stored = "COALESCE(NULLIF(p.air_ts,0),CASE WHEN t.release_known=1 THEN t.released_ts END)"
		canonicalDate = " WHEN " + canonical + " THEN " + stored
		// Canonical mirrors predate explicit precision. Keep the existing
		// treatment of legacy timestamps that carry a time of day.
		canonicalPrecision = " WHEN " + canonical + " AND " + stored + "%86400<>0 THEN 1"
	}
	timestamp = `CASE
		WHEN d.key IS NOT NULL THEN CASE WHEN t.release_known=1 THEN NULLIF(t.released_ts,-62135596800) END
		WHEN ` + manual + ` THEN CASE WHEN ` + rawDate + `<>'' THEN t.released_ts END` + canonicalDate + `
		ELSE ` + c.scheduleDateSQL(rawDate) + ` END`
	precise = `CASE
		WHEN d.key IS NOT NULL THEN 0
		WHEN ` + manual + ` THEN CASE WHEN LENGTH(` + rawDate + `)>10 THEN 1 ELSE 0 END` + canonicalPrecision + `
		ELSE 0 END`
	return timestamp, precise
}

const episodeDateLockJoin = ` LEFT JOIN catalog_title_overrides d ON d.key=t.key AND d.field='releaseDate' `
