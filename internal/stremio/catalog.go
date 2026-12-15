package stremio

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strconv"
)

type CatalogStop string

const (
	CatalogEnd       CatalogStop = "end"
	CatalogItemLimit CatalogStop = "item limit"
	CatalogPageLimit CatalogStop = "page limit"
	CatalogStalled   CatalogStop = "stalled"
	CatalogFailed    CatalogStop = "failed"
)

// CatalogRead reports the rows read, where reading stopped, and why.
// NextOffset counts source rows, including duplicate rows already consumed.
type CatalogRead struct {
	Rows       []MetaPreview
	NextOffset int
	Stop       CatalogStop
}

// Catalog returns a bounded set of rows for callers that only need a window.
// Call ReadCatalog when the result is intended to replace a saved catalogue.
func (a Addon) Catalog(ctx context.Context, c Catalog, extra map[string]string, maxItems int) ([]MetaPreview, error) {
	result, err := a.ReadCatalog(ctx, c, extra, maxItems, false)
	return result.Rows, err
}

// ReadCatalog reports completion separately from transport errors. firstPage
// limits previews to one call and keeps their original row counts. Full
// reads keep the first occurrence of each ID.
func (a Addon) ReadCatalog(ctx context.Context, c Catalog, extra map[string]string, maxItems int, firstPage bool) (CatalogRead, error) {
	if maxItems <= 0 || maxItems > MaxCatalogItems {
		maxItems = MaxCatalogItems
	}
	maxPages := MaxCatalogPages
	if firstPage {
		maxPages = 1
	}

	ex := make(map[string]string, len(extra)+1)
	maps.Copy(ex, extra)
	paging := c.SupportsSkip()
	skipExtra, _ := c.ExtraNamed("skip")
	result := CatalogRead{Stop: CatalogEnd}
	if initial := ex["skip"]; initial != "" {
		offset, err := strconv.Atoi(initial)
		if err != nil || offset < 0 || !paging {
			result.Stop = CatalogFailed
			return result, errors.New("the add-on list offset is invalid")
		}
		result.NextOffset = offset
	} else if skipExtra.IsRequired {
		ex["skip"] = "0"
	}

	seen := make(map[string]bool)
	lookedPastDuplicate := false
	for pages := 0; pages < maxPages; pages++ {
		if result.NextOffset > 0 {
			ex["skip"] = strconv.Itoa(result.NextOffset)
		}
		page, more, err := a.CatalogPage(ctx, c.Type, c.ID, ex)
		if err != nil {
			var he *HTTPError
			if pages > 0 && errors.As(err, &he) && he.Status == http.StatusNotFound {
				return result, nil
			}
			result.Stop = CatalogFailed
			return result, err
		}
		before := len(result.Rows)
		for _, m := range page {
			keep := firstPage || m.ID != "" && !seen[m.ID]
			if len(result.Rows) == maxItems && keep {
				result.Stop = CatalogItemLimit
				return result, nil
			}
			if result.NextOffset == int(^uint(0)>>1) {
				result.Stop = CatalogFailed
				return result, errors.New("the add-on list offset is too large")
			}
			result.NextOffset++
			if !keep {
				continue
			}
			seen[m.ID] = true
			result.Rows = append(result.Rows, m)
		}
		explicitMore := more != nil && *more
		if more != nil && !*more || !explicitMore && (len(page) == 0 || !paging) {
			return result, nil
		}
		if !paging || len(page) == 0 {
			result.Stop = CatalogStalled
			return result, nil
		}
		if len(result.Rows) == maxItems {
			result.Stop = CatalogItemLimit
			return result, nil
		}
		if len(result.Rows) == before {
			if !explicitMore || lookedPastDuplicate {
				result.Stop = CatalogStalled
				return result, nil
			}
			lookedPastDuplicate = true
		} else {
			lookedPastDuplicate = false
		}
	}
	result.Stop = CatalogPageLimit
	return result, nil
}
