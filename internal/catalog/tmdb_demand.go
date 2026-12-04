package catalog

// TMDBDemand says which media types have at least one live library drawing
// on the TMDB catalogue. Background TMDB work (sync, fill, change feed, long
// tail, name walk, ratings, year correction) runs for a type only while that
// type is demanded: with no Movies library, nothing indexes movies.
type TMDBDemand struct {
	Movies bool
	Shows  bool
}

// of reports the demand for one type (tv selects shows).
func (d TMDBDemand) of(tv bool) bool {
	if tv {
		return d.Shows
	}
	return d.Movies
}

func (d TMDBDemand) any() bool { return d.Movies || d.Shows }

// tmdbDemandSource reads the current demand from the library store.
type tmdbDemandSource func() TMDBDemand

// WithTMDBDemand installs the reader of which types have a TMDB library.
// Without one every type is demanded, which is how a catalogue with no
// library store (and the long-standing behaviour) works.
func WithTMDBDemand(fn func() TMDBDemand) Option {
	return func(c *Catalog) { c.SetTMDBDemand(fn) }
}

// SetTMDBDemand replaces the demand reader; nil restores "every type".
func (c *Catalog) SetTMDBDemand(fn func() TMDBDemand) {
	if fn == nil {
		c.demandFn.Store(nil)
		return
	}
	src := tmdbDemandSource(fn)
	c.demandFn.Store(&src)
}

// tmdbDemand is the current demand.
func (c *Catalog) tmdbDemand() TMDBDemand {
	if p := c.demandFn.Load(); p != nil {
		return (*p)()
	}
	return TMDBDemand{Movies: true, Shows: true}
}

// demanded reports whether one type has a TMDB library.
func (c *Catalog) demanded(tv bool) bool { return c.tmdbDemand().of(tv) }

// demandMediaType is the stored type name of one kind of title.
func demandMediaType(tv bool) string {
	if tv {
		return "show"
	}
	return "movie"
}

// demandKey is the type name used in per-type progress keys.
func demandKey(tv bool) string {
	if tv {
		return "show"
	}
	return "movie"
}
