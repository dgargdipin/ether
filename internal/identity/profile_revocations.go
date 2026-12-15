package identity

type profileRevocationWatch struct {
	done chan struct{}
	refs int
}

// WatchProfileRevocation is a fast path for local committed profile changes.
// Scope readers also revalidate in the store for changes made by other nodes.
func (g *Grants) WatchProfileRevocation(scope string) (<-chan struct{}, func()) {
	g.profileWatchMu.Lock()
	if g.profileWatch == nil {
		g.profileWatch = make(map[string]*profileRevocationWatch)
	}
	watch := g.profileWatch[scope]
	if watch == nil {
		watch = &profileRevocationWatch{done: make(chan struct{})}
		g.profileWatch[scope] = watch
	}
	watch.refs++
	g.profileWatchMu.Unlock()
	return watch.done, func() {
		g.profileWatchMu.Lock()
		defer g.profileWatchMu.Unlock()
		watch.refs--
		if watch.refs == 0 && g.profileWatch[scope] == watch {
			delete(g.profileWatch, scope)
		}
	}
}

func (g *Grants) notifyProfileRevocations(scopes []string) {
	g.profileWatchMu.Lock()
	defer g.profileWatchMu.Unlock()
	for _, scope := range scopes {
		if watch := g.profileWatch[scope]; watch != nil {
			delete(g.profileWatch, scope)
			close(watch.done)
		}
	}
}
