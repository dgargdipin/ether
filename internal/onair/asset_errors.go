package onair

import (
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

type assetProblem struct {
	copy  extend.Text
	where string
}

func (p assetProblem) Error() string {
	return p.message("en")
}

func (p assetProblem) message(locale string) string {
	message := rowtext.Template(p.copy.Source).Render(locale, p.copy.Source)
	if p.where != "" {
		return p.where + ": " + message
	}
	return message
}

var (
	invalidAssetChoice = extend.T("Choose a file of the right type from the Library.")
	unreadableAsset    = extend.T("Could not read the file")
	soundUnavailable   = extend.T("Sound could not be taken from this file.")
	assetTypeConflict  = extend.T("This file is already in the Library under a different type.")
	retryAssetChange   = extend.T("The request could not be completed. Try again.")
)

func assetResult(w http.ResponseWriter, r *http.Request, value any, err error) {
	var problem assetProblem
	if errors.As(err, &problem) {
		err = errors.New(problem.message(rowtext.Locale(r.Header.Get("Accept-Language"))))
	}
	result(w, value, err)
}
