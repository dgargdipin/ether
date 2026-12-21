package personalize

import (
	"cmp"
	"context"
	"slices"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
)

var countryChoices = func() []core.ParamOption {
	var choices []core.ParamOption
	for _, region := range language.Supported.Regions() {
		if name := display.English.Regions().Name(region); region.IsCountry() && !region.IsPrivateUse() && name != "" {
			choices = append(choices, core.ParamOption{Value: region.String(), Label: name})
		}
	}
	slices.SortFunc(choices, func(a, b core.ParamOption) int { return cmp.Compare(a.Label, b.Label) })
	return choices
}()

var originalLanguageChoices = func() []core.ParamOption {
	var choices []core.ParamOption
	for _, base := range language.Supported.BaseLanguages() {
		if name := display.English.Languages().Name(base); len(base.String()) == 2 && name != "" {
			choices = append(choices, core.ParamOption{Value: base.String(), Label: name})
		}
	}
	choices = append(choices, core.ParamOption{Value: "cn", Label: "Cantonese"})
	slices.SortFunc(choices, func(a, b core.ParamOption) int { return cmp.Compare(a.Label, b.Label) })
	return choices
}()

func countryRowParam() core.RowParam {
	return core.RowParam{Key: "country", Label: extend.T("Country or region of origin").Source, Type: core.ParamChoice,
		Default: "US", Required: true, Choices: countryChoices}
}

func languageRowParam() core.RowParam {
	return core.RowParam{Key: "language", Label: extend.T("Original language").Source, Type: core.ParamChoice,
		Choices: originalLanguageChoices}
}

// A selected origin uses the same bounded, cached local catalogue browse as
// other catalogue rows. Country and language are independent facts.
func (e *Engine) originRow(ctx context.Context, src core.RowSource) *pageRowBase {
	p := &pageRowBase{kind: src.Kind, typed: map[core.MediaType][]candItem{}, keepOrder: true}
	f := core.Filter{LocalOnly: true}
	types := []core.MediaType{core.TypeMovie}
	if src.Kind == KindCountry {
		f.Countries = collections.OriginCountryValues(src.Param("country", "US"))
		if len(f.Countries) == 0 {
			return nil
		}
		types = append(types, core.TypeShow)
	} else {
		f.Languages = []string{src.Param("language", "")}
	}
	for _, typ := range types {
		f.Type = typ
		page, err := e.catalog.Browse(core.WithLocalResponse(ctx), core.BrowseQuery{
			Filter: f, Sort: core.SortPopularity, Desc: true, Limit: pageRowListLen, NoTotal: true, ListDisplayFacts: true,
		})
		if err != nil {
			continue
		}
		for i, title := range page.Items {
			p.typed[typ] = append(p.typed[typ], candItem{t: title, base: 1 - float64(i)/float64(len(page.Items)+1), qual: quality(&title)})
		}
	}
	p.items = mixDiscoveryTypes(append(append([]candItem{}, p.typed[core.TypeMovie]...), p.typed[core.TypeShow]...))
	return p
}
