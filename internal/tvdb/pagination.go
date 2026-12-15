package tvdb

type pageProgress struct {
	total    int
	expected bool
}

// advance checks progress against the provider's links and cumulative total.
// A full unmarked page may warrant a probe when the page size is known.
func (p *pageProgress) advance(links pageLinks, size, before, read, pageSize int) (bool, error) {
	total := links.Total
	if total == nil {
		total = links.LegacyTotal
	}
	if total != nil {
		p.total = max(p.total, *total)
	}
	more := links.Next != "" || p.total > read
	if read == before && (size > 0 || p.expected || more) {
		return false, ErrInvalidResponse
	}
	p.expected = more
	return more || (total == nil && pageSize > 0 && size >= pageSize), nil
}
