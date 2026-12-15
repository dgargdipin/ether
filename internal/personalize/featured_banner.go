package personalize

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

// KindFeaturedBanner controls Vela's banner above the Home shelves.
const KindFeaturedBanner = core.RowSourceFeaturedBanner

func addFeaturedBanner(p *core.RowPage) {
	for _, row := range p.Rows {
		if row.Source.Kind == KindFeaturedBanner {
			return
		}
	}
	p.Rows = append(starterRows(core.PageHome, []templateRow{{kind: KindFeaturedBanner}}), p.Rows...)
}

func migrateFeaturedBanner(ctx context.Context, tx *sql.Tx) error {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT document FROM personalize_pages WHERE page = 'home'").Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var page core.RowPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return err
	}
	addFeaturedBanner(&page)
	raw, err = json.Marshal(page)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE personalize_pages SET document = ?, revision = revision + 1 WHERE page = 'home'", raw)
	return err
}
