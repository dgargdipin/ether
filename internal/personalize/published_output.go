package personalize

import (
	"context"
	"time"

	"fmt"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/homepublish"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// Serving output keeps candidate scores independent of the in-memory model.
func mapOutput[A, B any](in []A, convert func(A) B) []B {
	if in == nil {
		return nil
	}
	out := make([]B, len(in))
	for i, value := range in {
		out[i] = convert(value)
	}
	return out
}

func mapOutputValues[K comparable, A, B any](in map[K]A, convert func(A) B) map[K]B {
	if in == nil {
		return nil
	}
	out := make(map[K]B, len(in))
	for key, value := range in {
		out[key] = convert(value)
	}
	return out
}

type outputItem struct {
	T      outputTitle
	Base   float64
	Fit    float64
	Qual   float64
	Reason string
}

func encodeOutputItem(v candItem) outputItem {

	return outputItem{
		T:      encodeOutputTitle(v.t),
		Base:   v.base,
		Fit:    v.fit,
		Qual:   v.qual,
		Reason: v.reason,
	}
}
func decodeOutputItem(v outputItem) candItem {

	result := candItem{
		t:      decodeOutputTitle(v.T),
		base:   v.Base,
		fit:    v.Fit,
		qual:   v.Qual,
		reason: v.Reason,
	}

	return result
}

type outputCounts struct {
	History  int
	Language int
	Notable  int
}

func encodeOutputCounts(v filterCounts) outputCounts {

	return outputCounts{
		History:  v.history,
		Language: v.language,
		Notable:  v.notable,
	}
}
func decodeOutputCounts(v outputCounts) filterCounts {

	result := filterCounts{
		history:  v.History,
		language: v.Language,
		notable:  v.Notable,
	}

	return result
}

type outputFilters struct {
	Movie outputCounts
	Show  outputCounts
}

func encodeOutputFilters(v *rowFilterStats) *outputFilters {
	if v == nil {
		return nil
	}
	return &outputFilters{
		Movie: encodeOutputCounts(v.movie),
		Show:  encodeOutputCounts(v.show),
	}
}
func decodeOutputFilters(v *outputFilters) *rowFilterStats {
	if v == nil {
		return nil
	}
	result := &rowFilterStats{
		movie: decodeOutputCounts(v.Movie),
		show:  decodeOutputCounts(v.Show),
	}

	return result
}

type outputRow struct {
	TitleMessage  *outputMessage
	Kind          string
	Id            string
	Title         string
	Reason        string
	Context       string
	Source        string
	Items         []outputItem
	MinItems      int
	MaxItems      int
	KeepOrder     bool
	Scale         float64
	CollKey       core.RatingKey
	Typed         map[core.MediaType][]outputItem
	Relaxed       []outputItem
	RelaxedTyped  map[core.MediaType][]outputItem
	Hub           *outputHub
	Scoped        *outputScopedCollectionItems
	ColdHome      bool
	ColdOnly      bool
	Group         string
	SectionTitles map[core.MediaType]string
	Filtered      *outputFilters
}

func encodeOutputRow(v *candRow) *outputRow {
	if v == nil {
		return nil
	}
	return &outputRow{
		TitleMessage:  mapOutputPointer(v.titleMessage, encodeOutputMessage),
		Kind:          v.kind,
		Id:            v.id,
		Title:         v.title,
		Reason:        v.reason,
		Context:       v.context,
		Source:        v.source,
		Items:         mapOutput(v.items, encodeOutputItem),
		MinItems:      v.minItems,
		MaxItems:      v.maxItems,
		KeepOrder:     v.keepOrder,
		Scale:         v.scale,
		CollKey:       v.collKey,
		Typed:         encodeTyped(v.typed),
		Relaxed:       mapOutput(v.relaxed, encodeOutputItem),
		RelaxedTyped:  encodeTyped(v.relaxedTyped),
		Hub:           mapOutputPointer(v.hub, encodeOutputHub),
		Scoped:        mapOutputPointer(v.scoped, encodeOutputScopedCollectionItems),
		ColdHome:      v.coldHome,
		ColdOnly:      v.coldOnly,
		Group:         v.group,
		SectionTitles: v.sectionTitles,
		Filtered:      encodeOutputFilters(v.filtered),
	}
}
func decodeOutputRow(v *outputRow) *candRow {
	if v == nil {
		return nil
	}
	result := &candRow{
		titleMessage:  mapOutputPointer(v.TitleMessage, decodeOutputMessage),
		kind:          v.Kind,
		id:            v.Id,
		title:         v.Title,
		reason:        v.Reason,
		context:       v.Context,
		source:        v.Source,
		items:         mapOutput(v.Items, decodeOutputItem),
		minItems:      v.MinItems,
		maxItems:      v.MaxItems,
		keepOrder:     v.KeepOrder,
		scale:         v.Scale,
		collKey:       v.CollKey,
		typed:         decodeTyped(v.Typed),
		relaxed:       mapOutput(v.Relaxed, decodeOutputItem),
		relaxedTyped:  decodeTyped(v.RelaxedTyped),
		hub:           mapOutputPointer(v.Hub, decodeOutputHub),
		scoped:        mapOutputPointer(v.Scoped, decodeOutputScopedCollectionItems),
		coldHome:      v.ColdHome,
		coldOnly:      v.ColdOnly,
		group:         v.Group,
		sectionTitles: v.SectionTitles,
		filtered:      decodeOutputFilters(v.Filtered),
	}

	return result
}

type outputCrowd struct {
	Score     float32
	Consensus uint8
}

func encodeOutputCrowd(v crowdFeat) outputCrowd {

	return outputCrowd{
		Score:     v.score,
		Consensus: v.consensus,
	}
}
func decodeOutputCrowd(v outputCrowd) crowdFeat {

	result := crowdFeat{
		score:     v.Score,
		consensus: v.Consensus,
	}

	return result
}

type outputPerson struct {
	Name  string
	Role  string
	Thumb string
	Best  float64
}

func encodeOutputPerson(v personInfo) outputPerson {

	return outputPerson{
		Name:  v.name,
		Role:  v.role,
		Thumb: v.thumb,
		Best:  v.best,
	}
}
func decodeOutputPerson(v outputPerson) personInfo {

	result := personInfo{
		name:  v.Name,
		role:  v.Role,
		thumb: v.Thumb,
		best:  v.Best,
	}

	return result
}

func encodeTyped(in map[core.MediaType][]candItem) map[core.MediaType][]outputItem {
	return mapOutputValues(in, func(items []candItem) []outputItem { return mapOutput(items, encodeOutputItem) })
}

func decodeTyped(in map[core.MediaType][]outputItem) map[core.MediaType][]candItem {
	return mapOutputValues(in, func(items []outputItem) []candItem { return mapOutput(items, decodeOutputItem) })
}

type outputTaste struct {
	Affinities         *outputAffinities
	GenreCorrections   map[string]float64
	PreferredLanguages map[string]bool
	EvidenceKinds      map[core.RatingKey]string
}

func encodeTaste(ts *Taste) outputTaste {
	if ts == nil {
		return outputTaste{}
	}
	// The Home ranker uses the evidence kind, not the historical titles.
	kinds := make(map[core.RatingKey]string, len(ts.evidenceByKey)+len(ts.playbackByKey))
	for key, evidence := range ts.evidenceByKey {
		kinds[key] = evidence.Kind
	}
	for key, evidence := range ts.playbackByKey {
		kinds[key] = evidence.Kind
	}
	return outputTaste{encodeOutputAffinities(ts), ts.genreCorrections, ts.preferredLanguages, kinds}
}

func (out outputTaste) restore() *Taste {
	ts := decodeOutputAffinities(out.Affinities)
	if ts != nil {
		ts.genreCorrections, ts.preferredLanguages = out.GenreCorrections, out.PreferredLanguages
		ts.evidenceByKey = make(map[core.RatingKey]*Evidence, len(out.EvidenceKinds))
		for key, kind := range out.EvidenceKinds {
			ts.evidenceByKey[key] = &Evidence{Key: key, Kind: kind}
		}
	}
	return ts
}

const tasteDetailOutputKind = "taste-detail-v1"

type outputEvidence struct {
	Key              core.RatingKey
	Title            outputTitle
	Weight, Raw      float64
	At               time.Time
	Kind             string
	Completions      int
	Rewatched        bool
	Rating, Progress float64
	IgnoredDays      int
}

func encodeOutputEvidence(v Evidence) outputEvidence {
	return outputEvidence{Key: v.Key, Title: encodeOutputTitle(v.Title), Weight: v.Weight, Raw: v.Raw,
		At: v.At, Kind: v.Kind, Completions: v.Completions, Rewatched: v.Rewatched,
		Rating: v.Rating, Progress: v.Progress, IgnoredDays: v.IgnoredDays}
}

func decodeOutputEvidence(v outputEvidence) Evidence {
	return Evidence{Key: v.Key, Title: decodeOutputTitle(v.Title), Weight: v.Weight, Raw: v.Raw,
		At: v.At, Kind: v.Kind, Completions: v.Completions, Rewatched: v.Rewatched,
		Rating: v.Rating, Progress: v.Progress, IgnoredDays: v.IgnoredDays}
}

type outputTasteDetail struct {
	People                       map[int64]outputPerson
	Evidence                     []outputEvidence
	Overrides                    []outputTasteOverride
	PlaybackByKey, EvidenceByKey map[core.RatingKey]*outputEvidence
}

func (e *Engine) detailedTaste(ctx context.Context, m *userModel) *Taste {
	if m == nil || m.taste == nil {
		return nil
	}
	// Only models loaded from a publication can have a separate detail record.
	if m.tasteComplete || m.publishedInputAt.IsZero() || e.opts.DB == nil {
		return m.taste
	}
	id := m.taste.UserID
	taste, _ := reqmemo.Do(ctx, tasteDetailMemoKey(e, id, m.version), func() (*Taste, error) {
		var detail outputTasteDetail
		stamp, err := homepublish.Read(ctx, e.opts.DB, tasteDetailOutputKind, modelOutputScope(id), 0, &detail)
		if err != nil {
			return nil, err
		}
		return e.completeTaste(id, m, stamp, &detail), nil
	})
	return taste
}

func tasteDetailMemoKey(e *Engine, id int64, version uint64) string {
	return fmt.Sprintf("personalize:taste-detail:%p:%d:%d", e, id, version)
}

// completeTaste installs a published taste detail on the model it was
// published with. Without a matching detail the model is rebuilt.
func (e *Engine) completeTaste(id int64, m *userModel, stamp homepublish.Stamp, detail *outputTasteDetail) *Taste {
	if stamp.Revision == 0 {
		e.request(id)
		return nil
	}
	if stamp.Revision != m.version {
		e.ensureModel(id)
		return nil
	}
	full := *m.taste
	full.People = mapOutputValues(detail.People, decodeOutputPerson)
	full.Evidence = mapOutput(detail.Evidence, decodeOutputEvidence)
	full.Overrides = mapOutput(detail.Overrides, decodeOutputTasteOverride)
	decodeEvidence := func(v *outputEvidence) *Evidence { return mapOutputPointer(v, decodeOutputEvidence) }
	full.playbackByKey = mapOutputValues(detail.PlaybackByKey, decodeEvidence)
	full.evidenceByKey = mapOutputValues(detail.EvidenceByKey, decodeEvidence)
	e.mu.Lock()
	if current := e.models[id]; current != nil && current.version == m.version && !current.tasteComplete {
		complete := *current
		complete.taste, complete.tasteComplete = &full, true
		e.models[id] = &complete
	}
	e.mu.Unlock()
	return &full
}

type tasteDetailKey struct{}

// withTasteDetail marks a request that reads the viewer's full taste, such
// as a detail page's match line. The model read then brings the taste
// detail in the same statement, so the page's queries do not depend on
// which node built the model or on how long the model took to decode.
func withTasteDetail(ctx context.Context) context.Context {
	return context.WithValue(ctx, tasteDetailKey{}, true)
}

func wantsTasteDetail(ctx context.Context) bool {
	want, _ := ctx.Value(tasteDetailKey{}).(bool)
	return want
}

type outputAffinities struct {
	UserID       int64
	BuiltAt      time.Time
	Confidence   float64
	Genre        map[string]float64
	Keyword      map[string]float64
	Person       map[int64]float64
	Decade       map[int]float64
	Language     map[string]float64
	Franchise    map[int64]float64
	Studio       map[string]float64
	Habits       outputTasteHabits
	DaypartGenre map[string]map[string]float64
	ContextGenre map[string]map[string]float64
	MovieShare   map[string]float64
}

func encodeOutputAffinities(v *Taste) *outputAffinities {
	if v == nil {
		return nil
	}
	return &outputAffinities{
		UserID:       v.UserID,
		BuiltAt:      v.BuiltAt,
		Confidence:   v.Confidence,
		Genre:        v.Genre,
		Keyword:      v.Keyword,
		Person:       v.Person,
		Decade:       v.Decade,
		Language:     v.Language,
		Franchise:    v.Franchise,
		Studio:       v.Studio,
		Habits:       encodeOutputTasteHabits(v.Habits),
		DaypartGenre: v.DaypartGenre,
		ContextGenre: v.ContextGenre,
		MovieShare:   v.MovieShare,
	}
}
func decodeOutputAffinities(v *outputAffinities) *Taste {
	if v == nil {
		return nil
	}
	result := &Taste{
		UserID:       v.UserID,
		BuiltAt:      v.BuiltAt,
		Confidence:   v.Confidence,
		Genre:        v.Genre,
		Keyword:      v.Keyword,
		Person:       v.Person,
		Decade:       v.Decade,
		Language:     v.Language,
		Franchise:    v.Franchise,
		Studio:       v.Studio,
		Habits:       decodeOutputTasteHabits(v.Habits),
		DaypartGenre: v.DaypartGenre,
		ContextGenre: v.ContextGenre,
		MovieShare:   v.MovieShare,
	}

	return result
}

type outputModel struct {
	WatchRevision        uint64
	WatchMembership      uint64
	PlayUpdatedAt        int64
	LastPlayID           int64
	LibraryRevision      uint64
	LibrarySource        [2]uint64
	SharedGate           [2]string
	CatalogRulesRevision int64
	Generic              bool
	Taste                outputTaste
	Rows                 []*outputRow
	Fatigue              map[core.RatingKey]float64
	Crowd                map[core.RatingKey]outputCrowd
	Buzz                 map[core.RatingKey]float64
	BuiltAt              time.Time
	Took                 time.Duration
	PreferenceRevision   uint64
	PreferenceSignature  string
	Degraded             bool
	Rules                int
}

func encodeOutputModel(v *userModel) *outputModel {
	if v == nil {
		return nil
	}
	return &outputModel{
		WatchRevision:        v.watchRevision,
		WatchMembership:      v.watchMembership,
		PlayUpdatedAt:        v.playUpdatedAt,
		LastPlayID:           v.lastPlayID,
		LibraryRevision:      v.libraryRevision,
		LibrarySource:        encodeLibrarySource(v.librarySource),
		SharedGate:           v.sharedGate,
		CatalogRulesRevision: v.catalogRulesRevision,
		Generic:              v.generic,
		Taste:                encodeTaste(v.taste),
		Rows:                 mapOutput(v.rows, encodeOutputRow),
		Fatigue:              v.fatigue,
		Crowd:                mapOutputValues(v.crowd, encodeOutputCrowd),
		Buzz:                 v.buzz,
		BuiltAt:              v.builtAt,
		Took:                 v.took,
		PreferenceRevision:   v.preferenceRevision,
		PreferenceSignature:  v.preferenceSignature,
		Degraded:             v.degraded,
		Rules:                v.rules,
	}
}
func decodeOutputModel(v *outputModel) *userModel {
	if v == nil {
		return nil
	}
	result := &userModel{
		watchRevision:        v.WatchRevision,
		watchMembership:      v.WatchMembership,
		playUpdatedAt:        v.PlayUpdatedAt,
		lastPlayID:           v.LastPlayID,
		libraryRevision:      v.LibraryRevision,
		librarySource:        decodeLibrarySource(v.LibrarySource),
		sharedGate:           v.SharedGate,
		catalogRulesRevision: v.CatalogRulesRevision,
		generic:              v.Generic,
		taste:                v.Taste.restore(),
		rows:                 mapOutput(v.Rows, decodeOutputRow),
		fatigue:              v.Fatigue,
		crowd:                mapOutputValues(v.Crowd, decodeOutputCrowd),
		buzz:                 v.Buzz,
		builtAt:              v.BuiltAt,
		took:                 v.Took,
		preferenceRevision:   v.PreferenceRevision,
		preferenceSignature:  v.PreferenceSignature,
		degraded:             v.Degraded,
		rules:                v.Rules,
	}

	return result
}

func encodeLibrarySource(src libraryCandidateSource) [2]uint64 {
	return [2]uint64{src.catalogue, src.availability}
}

func decodeLibrarySource(src [2]uint64) libraryCandidateSource {
	return libraryCandidateSource{catalogue: src[0], availability: src[1]}
}
