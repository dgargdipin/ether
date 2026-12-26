package core

// ReleaseExclusion distinguishes failover from holding a previously slow
// prepared source in reserve. Both use the same release matcher.
type ReleaseExclusion uint8

const (
	ReleaseNotExcluded ReleaseExclusion = iota
	ReleaseAlreadyTried
	ReleaseContentExcluded
	ReleaseSetAsideSlow
)

type ReleaseExclusions struct {
	ids     map[string]ReleaseExclusion
	content []Release
}

func (req ResolveRequest) ReleaseExclusions() ReleaseExclusions {
	ex := ReleaseExclusions{content: req.ExcludeReleases}
	if len(req.Exclude)+len(req.SetAsideSlow) > 0 {
		ex.ids = make(map[string]ReleaseExclusion, len(req.Exclude)+len(req.SetAsideSlow))
		for _, id := range req.SetAsideSlow {
			ex.ids[id] = ReleaseSetAsideSlow
		}
		for _, id := range req.Exclude {
			ex.ids[id] = ReleaseAlreadyTried
		}
	}
	return ex
}

func (ex *ReleaseExclusions) AddTried(id string) {
	if ex.ids == nil {
		ex.ids = make(map[string]ReleaseExclusion)
	}
	ex.ids[id] = ReleaseAlreadyTried
}

func (ex ReleaseExclusions) ID(id string) ReleaseExclusion { return ex.ids[id] }

// MatchesContent also works after a grab has supplied an identity that
// wasn't known at ranking time.
func (ex ReleaseExclusions) MatchesContent(rel Release) bool {
	for _, excluded := range ex.content {
		if SameReleaseContent(excluded, rel) {
			return true
		}
	}
	return false
}

func (ex ReleaseExclusions) Match(rel Release) ReleaseExclusion {
	if ex.MatchesContent(rel) {
		return ReleaseContentExcluded
	}
	return ex.ID(rel.ID)
}

func (ex ReleaseExclusions) HasContent() bool { return len(ex.content) > 0 }

func (ex ReleaseExclusions) Empty() bool { return len(ex.ids) == 0 && !ex.HasContent() }

func (ex ReleaseExclusions) IsFailover() bool {
	if ex.HasContent() {
		return true
	}
	for _, why := range ex.ids {
		if why == ReleaseAlreadyTried {
			return true
		}
	}
	return false
}
