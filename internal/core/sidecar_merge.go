package core

// SidecarMerge adds external subtitles by their stable URLs and allocates only
// new source indexes. Existing tracks keep their indexes and selection metadata.
type SidecarMerge struct {
	present map[string]StreamInfo
	next    int
	Added   []StreamInfo
}

func NewSidecarMerge(existing []StreamInfo) *SidecarMerge {
	m := &SidecarMerge{present: make(map[string]StreamInfo)}
	for _, st := range existing {
		m.next = max(m.next, st.Index+1)
		if st.Type == "subtitle" && st.External && st.ExternalURL != "" {
			if _, ok := m.present[st.ExternalURL]; !ok {
				m.present[st.ExternalURL] = st
			}
			// Once fetched, an offered track is also listed as a cached file.
			if _, ok := m.present[st.PreparedSubtitleCacheURL]; !ok && st.PreparedSubtitleCacheURL != "" {
				m.present[st.PreparedSubtitleCacheURL] = st
			}
		}
	}
	return m
}

// Add returns the existing track when the sidecar is already attached.
func (m *SidecarMerge) Add(st StreamInfo) StreamInfo {
	if st.ExternalURL != "" {
		if existing, ok := m.present[st.ExternalURL]; ok {
			return existing
		}
	}
	st.Index = m.next
	m.next++
	m.Added = append(m.Added, st)
	if st.ExternalURL != "" {
		m.present[st.ExternalURL] = st
	}
	return st
}

// MergeSidecars returns only the newly numbered tracks.
func MergeSidecars(existing []StreamInfo, groups ...[]StreamInfo) []StreamInfo {
	m := NewSidecarMerge(existing)
	for _, group := range groups {
		for _, st := range group {
			m.Add(st)
		}
	}
	return m.Added
}
