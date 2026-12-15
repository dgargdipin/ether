package frontend

import (
	"context"
	"encoding/json"
)

type OwnerTitleEditor interface {
	EditableTitle(context.Context, RatingKey) (*Title, error)
	TitleLocks(context.Context, RatingKey) ([]string, error)
	EditOwnerTitle(context.Context, RatingKey, map[string]json.RawMessage, []string, []string) error
}
