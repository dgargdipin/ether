package catalog

import (
	"database/sql/driver"
	"encoding/json"
	"slices"
	"strings"

	"modernc.org/sqlite"

	"github.com/braedonsaunders/ether/internal/core"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_stored_title_rank", 8, sqliteStoredTitleRank)
}

func sqliteStoredTitleRank(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	term, _ := args[0].(string)
	kind, _ := args[1].(string)
	year, _ := args[2].(int64)
	pop, _ := args[3].(float64)
	votes, _ := args[4].(int64)
	franchise, _ := args[5].(string)
	raw, _ := args[6].(string)
	scoped, _ := args[7].(int64)
	var rawNames []struct {
		Field int
		Name  string
		Words string
	}
	if err := json.Unmarshal([]byte(raw), &rawNames); err != nil {
		return nil, err
	}
	lexeme := core.Title{Year: int(year), Popularity: pop, VoteCount: int(votes)}
	wordsByName := make(map[string][]string, len(rawNames))
	for _, item := range rawNames {
		wordsByName[item.Name] = strings.Fields(item.Words)
		switch item.Field {
		case 0:
			lexeme.Title = item.Name
		case 1:
			lexeme.OriginalTitle = item.Name
		case 2:
			lexeme.EnglishTitle = item.Name
		default:
			lexeme.AlternativeTitles = append(lexeme.AlternativeTitles, item.Name)
		}
	}
	names := searchNames(lexeme.Title, lexeme.OriginalTitle, lexeme.EnglishTitle, lexeme.AlternativeTitles)
	result := make([]float64, 7)
	match := TitleNameMatcher(term)
	nameRank := match(lexeme)
	result[2] = float64(nameRank)
	q := parseSearchQuery(term)
	if kind == string(core.TypeSeason) || kind == string(core.TypeEpisode) {
		contains := func(needle string) bool {
			needle = strings.ToLower(needle)
			return slices.ContainsFunc(names, func(name string) bool { return strings.Contains(strings.ToLower(name), needle) })
		}
		if contains(term) {
			result[3] = 2
		} else if nameRank != UnmatchedTitleName && slices.ContainsFunc(childSearchAnchors(q.words), contains) {
			result[3] = 1
		}
		result[0] = scoreSearchText(q, &lexeme)
		if nameRank == UnmatchedTitleName {
			result[0] *= searchChildDiscount
		}
	} else {
		q.literalSequels = true
		if q.yearless != nil {
			q.yearless.literalSequels = true
		}
		var scratch []int
		prior := popularityPrior(float64(float32(pop)), int(votes))
		nameScores := func(q searchQuery) (float64, float64) {
			var best, primary float64
			for i, name := range names[:min(len(names), searchMaxNames)] {
				words := wordsByName[name]
				score := scoreName(q, words, &scratch)
				if score == 1 {
					result[2] = float64(ExactTitleName)
				}
				if i == 0 {
					primary = score
				} else {
					score = altNameScore(score)
				}
				best = max(best, score)
				if q.yearless != nil {
					if alternate := scoreName(*q.yearless, words, &scratch); alternate > 0 {
						if int(year) == q.year {
							alternate += 0.03
						} else {
							alternate -= 0.15
						}
						best = max(best, alternate)
					}
				}
			}
			if q.relaxed {
				best = min(best, searchRelaxedMax)
			} else if franchise != "" {
				score := scoreName(q, searchWords(franchiseSearchName(franchise)), &scratch)
				if score >= searchConfident {
					best = max(best, searchFranchiseScore-(1-min(score, 1))*0.1)
				} else if score >= 0.86 {
					best = max(best, score*0.97)
				}
			}
			if best > 0 {
				best += prior
			}
			return best, primary
		}
		result[0], result[4] = nameScores(q)
		if result[0] == 0 {
			if relaxed := q.relax(); relaxed != nil {
				result[1], _ = nameScores(*relaxed)
			}
		}
		content := 0
		for _, word := range q.words {
			if !isSearchFiller(word) {
				content++
			}
		}
		if content >= 2 && titleBegins(q, wordsByName[names[0]]) {
			result[5] = 1
		}
		if scoped != 0 && len(q.words) == 1 && slices.ContainsFunc(q.runes, isUnspacedSearchRune) &&
			slices.ContainsFunc(names, func(name string) bool {
				return slices.ContainsFunc(wordsByName[name], func(word string) bool { return strings.Contains(word, q.join) })
			}) {
			result[6] = 0.50 + prior
		}
	}
	data, err := json.Marshal(result)
	return string(data), err
}
