package personalize

import (
	"encoding/json"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Collection cards may carry a smart browse predicate with internal scopes.
type outputCollectionRule struct {
	Field  string          `json:"field,omitzero"`
	Op     string          `json:"op,omitzero"`
	Value  json.RawMessage `json:"value,omitzero"`
	Label  string          `json:"label,omitzero"`
	Labels []string        `json:"labels,omitzero"`
}

func encodeOutputCollectionRule(v core.CollectionRule) outputCollectionRule {
	return outputCollectionRule(v)
}
func decodeOutputCollectionRule(v outputCollectionRule) core.CollectionRule {
	return core.CollectionRule(v)
}

type outputLibraryExclusion struct {
	Name      string                 `json:"name,omitzero"`
	Action    string                 `json:"action,omitzero"`
	MediaType string                 `json:"mediaType,omitzero"`
	Match     string                 `json:"match,omitzero"`
	Rules     []outputCollectionRule `json:"rules,omitzero"`
	Scope     string                 `json:"scope,omitzero"`
}

func encodeOutputLibraryExclusion(v core.LibraryExclusion) outputLibraryExclusion {
	return outputLibraryExclusion{
		Name:      v.Name,
		Action:    v.Action,
		MediaType: v.MediaType,
		Match:     v.Match,
		Rules:     mapOutput(v.Rules, encodeOutputCollectionRule),
		Scope:     v.Scope,
	}
}

func decodeOutputLibraryExclusion(v outputLibraryExclusion) core.LibraryExclusion {
	return core.LibraryExclusion{
		Name:      v.Name,
		Action:    v.Action,
		MediaType: v.MediaType,
		Match:     v.Match,
		Rules:     mapOutput(v.Rules, decodeOutputCollectionRule),
		Scope:     v.Scope,
	}
}

type outputIndexedSeasonLibrary struct {
	Membership   *outputFilter            `json:"membership,omitzero"`
	Rules        []outputLibraryExclusion `json:"rules,omitzero"`
	ShowSpecials *bool                    `json:"showSpecials,omitzero"`
}

func encodeOutputIndexedSeasonLibrary(v core.IndexedSeasonLibrary) outputIndexedSeasonLibrary {
	return outputIndexedSeasonLibrary{
		Membership:   mapOutputPointer(v.Membership, encodeOutputFilter),
		Rules:        mapOutput(v.Rules, encodeOutputLibraryExclusion),
		ShowSpecials: v.ShowSpecials,
	}
}

func decodeOutputIndexedSeasonLibrary(v outputIndexedSeasonLibrary) core.IndexedSeasonLibrary {
	return core.IndexedSeasonLibrary{
		Membership:   mapOutputPointer(v.Membership, decodeOutputFilter),
		Rules:        mapOutput(v.Rules, decodeOutputLibraryExclusion),
		ShowSpecials: v.ShowSpecials,
	}
}

type outputIndexedSeasonFilter struct {
	ShowSpecials bool                         `json:"showSpecials,omitzero"`
	Libraries    []outputIndexedSeasonLibrary `json:"libraries,omitzero"`
}

func encodeOutputIndexedSeasonFilter(v core.IndexedSeasonFilter) outputIndexedSeasonFilter {
	return outputIndexedSeasonFilter{
		ShowSpecials: v.ShowSpecials,
		Libraries:    mapOutput(v.Libraries, encodeOutputIndexedSeasonLibrary),
	}
}

func decodeOutputIndexedSeasonFilter(v outputIndexedSeasonFilter) core.IndexedSeasonFilter {
	return core.IndexedSeasonFilter{
		ShowSpecials: v.ShowSpecials,
		Libraries:    mapOutput(v.Libraries, decodeOutputIndexedSeasonLibrary),
	}
}

type outputFilterGroup struct {
	Scope            core.MediaType      `json:"scope,omitzero"`
	MatchNone        bool                `json:"matchNone,omitzero"`
	StateField       string              `json:"stateField,omitzero"`
	StateOperator    string              `json:"stateOperator,omitzero"`
	StateValue       int64               `json:"stateValue,omitzero"`
	ParentOnly       bool                `json:"parentOnly,omitzero"`
	LastViewedAfter  int64               `json:"lastViewedAfter,omitzero"`
	LastViewedBefore int64               `json:"lastViewedBefore,omitzero"`
	OnWatchlist      *bool               `json:"onWatchlist,omitzero"`
	Watchlist        *bool               `json:"watchlist,omitzero"`
	RatingAtLeast    *float64            `json:"ratingAtLeast,omitzero"`
	Favorite         *bool               `json:"favorite,omitzero"`
	Watched          *bool               `json:"watched,omitzero"`
	Unwatched        *bool               `json:"unwatched,omitzero"`
	InProgress       *bool               `json:"inProgress,omitzero"`
	History          *bool               `json:"history,omitzero"`
	UserID           int64               `json:"userId,omitzero"`
	Operator         string              `json:"operator,omitzero"`
	Filter           *outputFilter       `json:"filter,omitzero"`
	Children         []outputFilterGroup `json:"children,omitzero"`
}

func encodeOutputFilterGroup(v core.FilterGroup) outputFilterGroup {
	return outputFilterGroup{
		Scope:            v.Scope,
		MatchNone:        v.MatchNone,
		StateField:       v.StateField,
		StateOperator:    v.StateOperator,
		StateValue:       v.StateValue,
		ParentOnly:       v.ParentOnly,
		LastViewedAfter:  v.LastViewedAfter,
		LastViewedBefore: v.LastViewedBefore,
		OnWatchlist:      v.OnWatchlist,
		Watchlist:        v.Watchlist,
		RatingAtLeast:    v.RatingAtLeast,
		Favorite:         v.Favorite,
		Watched:          v.Watched,
		Unwatched:        v.Unwatched,
		InProgress:       v.InProgress,
		History:          v.History,
		UserID:           v.UserID,
		Operator:         v.Operator,
		Filter:           mapOutputPointer(v.Filter, encodeOutputFilter),
		Children:         mapOutput(v.Children, encodeOutputFilterGroup),
	}
}

func decodeOutputFilterGroup(v outputFilterGroup) core.FilterGroup {
	return core.FilterGroup{
		Scope:            v.Scope,
		MatchNone:        v.MatchNone,
		StateField:       v.StateField,
		StateOperator:    v.StateOperator,
		StateValue:       v.StateValue,
		ParentOnly:       v.ParentOnly,
		LastViewedAfter:  v.LastViewedAfter,
		LastViewedBefore: v.LastViewedBefore,
		OnWatchlist:      v.OnWatchlist,
		Watchlist:        v.Watchlist,
		RatingAtLeast:    v.RatingAtLeast,
		Favorite:         v.Favorite,
		Watched:          v.Watched,
		Unwatched:        v.Unwatched,
		InProgress:       v.InProgress,
		History:          v.History,
		UserID:           v.UserID,
		Operator:         v.Operator,
		Filter:           mapOutputPointer(v.Filter, decodeOutputFilter),
		Children:         mapOutput(v.Children, decodeOutputFilterGroup),
	}
}

type outputCreditFilter struct {
	People  []int64  `json:"people,omitzero"`
	Names   []string `json:"names,omitzero"`
	Kind    string   `json:"kind,omitzero"`
	Exclude bool     `json:"exclude,omitzero"`
}

func encodeOutputCreditFilter(v core.CreditFilter) outputCreditFilter { return outputCreditFilter(v) }
func decodeOutputCreditFilter(v outputCreditFilter) core.CreditFilter { return core.CreditFilter(v) }

type outputStringFilter struct {
	Op    string `json:"op,omitzero"`
	Value string `json:"value,omitzero"`
}

func encodeOutputStringFilter(v core.StringFilter) outputStringFilter { return outputStringFilter(v) }
func decodeOutputStringFilter(v outputStringFilter) core.StringFilter { return core.StringFilter(v) }

type outputDateFilter struct {
	Op      string `json:"op,omitzero"`
	Unix    int64  `json:"unix,omitzero"`
	SpanDay bool   `json:"spanDay,omitzero"`
}

func encodeOutputDateFilter(v core.DateFilter) outputDateFilter { return outputDateFilter(v) }
func decodeOutputDateFilter(v outputDateFilter) core.DateFilter { return core.DateFilter(v) }

type outputFilter struct {
	PlayableResolutions        []int                      `json:"playableResolutions,omitzero"`
	ExcludePlayableResolutions []int                      `json:"excludePlayableResolutions,omitzero"`
	Topic                      string                     `json:"topic,omitzero"`
	LocalOnly                  bool                       `json:"localOnly,omitzero"`
	CatalogCandidates          bool                       `json:"catalogCandidates,omitzero"`
	ManualLibraryID            core.LibraryID             `json:"manualLibraryID,omitzero"`
	LibraryScopeID             core.LibraryID             `json:"libraryScopeID,omitzero"`
	LocalFileAdded             bool                       `json:"localFileAdded,omitzero"`
	EpisodeShowKey             core.RatingKey             `json:"episodeShowKey,omitzero"`
	EpisodeSeasonKey           core.RatingKey             `json:"episodeSeasonKey,omitzero"`
	IndexedSeasons             *outputIndexedSeasonFilter `json:"indexedSeasons,omitzero"`
	HideSpecialsInIndex        bool                       `json:"hideSpecialsInIndex,omitzero"`
	CatalogViewerID            int64                      `json:"catalogViewerID,omitzero"`
	CatalogRuleRevision        int64                      `json:"catalogRuleRevision,omitzero"`
	Group                      *outputFilterGroup         `json:"group,omitzero"`
	DigitalDiscovery           bool                       `json:"digitalDiscovery,omitzero"`
	DigitalDateEvidence        bool                       `json:"digitalDateEvidence,omitzero"`
	HomeReleaseOffsetDays      int                        `json:"homeReleaseOffsetDays,omitzero"`
	AvailabilityKeepKeys       []core.RatingKey           `json:"availabilityKeepKeys,omitzero"`
	GatePolicy                 string                     `json:"gatePolicy,omitzero"`
	MovieGateCutoff            int64                      `json:"movieGateCutoff,omitzero"`
	ShowGateCutoff             int64                      `json:"showGateCutoff,omitzero"`
	GateShowAired              bool                       `json:"gateShowAired,omitzero"`
	EpisodeGateCutoff          int64                      `json:"episodeGateCutoff,omitzero"`
	GateNow                    int64                      `json:"gateNow,omitzero"`
	GateUpcomingMovies         bool                       `json:"gateUpcomingMovies,omitzero"`
	GateRev                    uint64                     `json:"gateRev,omitzero"`
	GateSeedCutoff             int64                      `json:"gateSeedCutoff,omitzero"`
	HiddenMovieSeq             int64                      `json:"hiddenMovieSeq,omitzero"`
	HiddenShowSeq              int64                      `json:"hiddenShowSeq,omitzero"`
	HiddenEpisodeSeq           int64                      `json:"hiddenEpisodeSeq,omitzero"`
	ChildVisibility            *outputFilter              `json:"childVisibility,omitzero"`
	MovieFilter                *outputFilter              `json:"movieFilter,omitzero"`
	EpisodeFilter              *outputFilter              `json:"episodeFilter,omitzero"`
	RuleVisibility             string                     `json:"ruleVisibility,omitzero"`
	ApplyCanonicalInPreview    bool                       `json:"applyCanonicalInPreview,omitzero"`
	PreviewRules               []outputLibraryExclusion   `json:"previewRules,omitzero"`
	PreviewFallback            string                     `json:"previewFallback,omitzero"`
	ExtraRules                 []outputLibraryExclusion   `json:"extraRules,omitzero"`
	ExtraFallback              string                     `json:"extraFallback,omitzero"`
	TabRules                   []outputLibraryExclusion   `json:"tabRules,omitzero"`
	TabFallback                string                     `json:"tabFallback,omitzero"`
	KnownAddedDate             bool                       `json:"knownAddedDate,omitzero"`
	ExcludeKeys                []core.RatingKey           `json:"excludeKeys,omitzero"`
	StepAsideProtocol          core.Protocol              `json:"stepAsideProtocol,omitzero"`
	StepAsideRevision          uint64                     `json:"stepAsideRevision,omitzero"`
	StepAsideSessionKeys       []core.RatingKey           `json:"stepAsideSessionKeys,omitzero"`
	IncludeKeys                []core.RatingKey           `json:"includeKeys,omitzero"`
	CollectionMembers          int64                      `json:"collectionMembers,omitzero"`
	CatalogueSources           []string                   `json:"catalogueSources,omitzero"`
	ExcludeGenres              []string                   `json:"excludeGenres,omitzero"`
	ExcludeKeywords            []string                   `json:"excludeKeywords,omitzero"`
	RequireViewerTags          []string                   `json:"requireViewerTags,omitzero"`
	ExcludeTags                []string                   `json:"excludeTags,omitzero"`
	RequireAnyTags             []string                   `json:"requireAnyTags,omitzero"`
	AnyOwnerTag                bool                       `json:"anyOwnerTag,omitzero"`
	AddedAfter                 int64                      `json:"addedAfter,omitzero"`
	AddedBefore                int64                      `json:"addedBefore,omitzero"`
	UpdatedAfter               int64                      `json:"updatedAfter,omitzero"`
	UpdatedBefore              int64                      `json:"updatedBefore,omitzero"`
	Type                       core.MediaType             `json:"type,omitzero"`
	Genres                     []string                   `json:"genres,omitzero"`
	ReleaseGate                string                     `json:"releaseGate,omitzero"`
	Playable                   string                     `json:"playable,omitzero"`
	DebridCached               string                     `json:"debridCached,omitzero"`
	Qualities                  []string                   `json:"qualities,omitzero"`
	EvidenceResolutions        []string                   `json:"evidenceResolutions,omitzero"`
	EvidenceHDR                []string                   `json:"evidenceHdr,omitzero"`
	EvidenceAudioLanguages     []string                   `json:"evidenceAudioLanguages,omitzero"`
	Anime                      bool                       `json:"anime,omitzero"`
	Kids                       bool                       `json:"kids,omitzero"`
	Tags                       []string                   `json:"tags,omitzero"`
	Keywords                   []string                   `json:"keywords,omitzero"`
	YearFrom                   int                        `json:"yearFrom,omitzero"`
	YearTo                     int                        `json:"yearTo,omitzero"`
	Years                      []int                      `json:"years,omitzero"`
	ExcludeYears               []int                      `json:"excludeYears,omitzero"`
	MinVotes                   int                        `json:"minVotes,omitzero"`
	MaxVotes                   int                        `json:"maxVotes,omitzero"`
	MinPopularity              float64                    `json:"minPopularity,omitzero"`
	MaxPopularity              float64                    `json:"maxPopularity,omitzero"`
	DateAddedFrom              int64                      `json:"dateAddedFrom,omitzero"`
	DateAddedTo                int64                      `json:"dateAddedTo,omitzero"`
	EtherAddedFrom             int64                      `json:"etherAddedFrom,omitzero"`
	EtherAddedTo               int64                      `json:"etherAddedTo,omitzero"`
	Statuses                   []string                   `json:"statuses,omitzero"`
	MinSeasons                 int                        `json:"minSeasons,omitzero"`
	MaxSeasons                 int                        `json:"maxSeasons,omitzero"`
	MinEpisodes                int                        `json:"minEpisodes,omitzero"`
	MaxEpisodes                int                        `json:"maxEpisodes,omitzero"`
	MinRating                  float64                    `json:"minRating,omitzero"`
	MaxRating                  float64                    `json:"maxRating,omitzero"`
	MaxRatingExclusive         bool                       `json:"maxRatingExclusive,omitzero"`
	ExcludeRatings             []float64                  `json:"excludeRatings,omitzero"`
	MaxRuntime                 time.Duration              `json:"maxRuntime,omitzero"`
	MinRuntime                 time.Duration              `json:"minRuntime,omitzero"`
	ExcludeRuntimes            []time.Duration            `json:"excludeRuntimes,omitzero"`
	Languages                  []string                   `json:"languages,omitzero"`
	Countries                  []string                   `json:"countries,omitzero"`
	ExcludeCountries           []string                   `json:"excludeCountries,omitzero"`
	ContentRatings             []string                   `json:"contentRatings,omitzero"`
	ExcludeContentRatings      []string                   `json:"excludeContentRatings,omitzero"`
	MaxContentRating           string                     `json:"maxContentRating,omitzero"`
	SaferPlexRating            bool                       `json:"saferPlexRating,omitzero"`
	Collection                 int64                      `json:"collection,omitzero"`
	Collections                []int64                    `json:"collections,omitzero"`
	ExcludeCollections         []int64                    `json:"excludeCollections,omitzero"`
	Person                     int64                      `json:"person,omitzero"`
	Credits                    []outputCreditFilter       `json:"credits,omitzero"`
	Studio                     string                     `json:"studio,omitzero"`
	Studios                    []string                   `json:"studios,omitzero"`
	StudioFilters              []outputStringFilter       `json:"studioFilters,omitzero"`
	FirstCharacter             string                     `json:"firstCharacter,omitzero"`
	NameStartsWith             string                     `json:"nameStartsWith,omitzero"`
	NameStartsWithOrGreater    string                     `json:"nameStartsWithOrGreater,omitzero"`
	NameLessThan               string                     `json:"nameLessThan,omitzero"`
	Query                      string                     `json:"query,omitzero"`
	Facets                     map[string][]string        `json:"facets,omitzero"`
	TitleFilters               []outputStringFilter       `json:"titleFilters,omitzero"`
	ReleasedFilters            []outputDateFilter         `json:"releasedFilters,omitzero"`
	MinContentRating           string                     `json:"minContentRating,omitzero"`
	IncludeCollectionNames     []string                   `json:"includeCollectionNames,omitzero"`
	ExcludeCollectionNames     []string                   `json:"excludeCollectionNames,omitzero"`
}

func encodeOutputFilter(v core.Filter) outputFilter {
	return outputFilter{
		PlayableResolutions:        v.PlayableResolutions,
		ExcludePlayableResolutions: v.ExcludePlayableResolutions,
		Topic:                      v.Topic,
		LocalOnly:                  v.LocalOnly,
		CatalogCandidates:          v.CatalogCandidates,
		ManualLibraryID:            v.ManualLibraryID,
		LibraryScopeID:             v.LibraryScopeID,
		LocalFileAdded:             v.LocalFileAdded,
		EpisodeShowKey:             v.EpisodeShowKey,
		EpisodeSeasonKey:           v.EpisodeSeasonKey,
		IndexedSeasons:             mapOutputPointer(v.IndexedSeasons, encodeOutputIndexedSeasonFilter),
		HideSpecialsInIndex:        v.HideSpecialsInIndex,
		CatalogViewerID:            v.CatalogViewerID,
		CatalogRuleRevision:        v.CatalogRuleRevision,
		Group:                      mapOutputPointer(v.Group, encodeOutputFilterGroup),
		DigitalDiscovery:           v.DigitalDiscovery,
		DigitalDateEvidence:        v.DigitalDateEvidence,
		HomeReleaseOffsetDays:      v.HomeReleaseOffsetDays,
		AvailabilityKeepKeys:       v.AvailabilityKeepKeys,
		GatePolicy:                 v.GatePolicy,
		MovieGateCutoff:            v.MovieGateCutoff,
		ShowGateCutoff:             v.ShowGateCutoff,
		GateShowAired:              v.GateShowAired,
		EpisodeGateCutoff:          v.EpisodeGateCutoff,
		GateNow:                    v.GateNow,
		GateUpcomingMovies:         v.GateUpcomingMovies,
		GateRev:                    v.GateRev,
		GateSeedCutoff:             v.GateSeedCutoff,
		HiddenMovieSeq:             v.HiddenMovieSeq,
		HiddenShowSeq:              v.HiddenShowSeq,
		HiddenEpisodeSeq:           v.HiddenEpisodeSeq,
		ChildVisibility:            mapOutputPointer(v.ChildVisibility, encodeOutputFilter),
		MovieFilter:                mapOutputPointer(v.MovieFilter, encodeOutputFilter),
		EpisodeFilter:              mapOutputPointer(v.EpisodeFilter, encodeOutputFilter),
		RuleVisibility:             v.RuleVisibility,
		ApplyCanonicalInPreview:    v.ApplyCanonicalInPreview,
		PreviewRules:               mapOutput(v.PreviewRules, encodeOutputLibraryExclusion),
		PreviewFallback:            v.PreviewFallback,
		ExtraRules:                 mapOutput(v.ExtraRules, encodeOutputLibraryExclusion),
		ExtraFallback:              v.ExtraFallback,
		TabRules:                   mapOutput(v.TabRules, encodeOutputLibraryExclusion),
		TabFallback:                v.TabFallback,
		KnownAddedDate:             v.KnownAddedDate,
		ExcludeKeys:                v.ExcludeKeys,
		StepAsideProtocol:          v.StepAsideProtocol,
		StepAsideRevision:          v.StepAsideRevision,
		StepAsideSessionKeys:       v.StepAsideSessionKeys,
		IncludeKeys:                v.IncludeKeys,
		CollectionMembers:          v.CollectionMembers,
		CatalogueSources:           v.CatalogueSources,
		ExcludeGenres:              v.ExcludeGenres,
		ExcludeKeywords:            v.ExcludeKeywords,
		RequireViewerTags:          v.RequireViewerTags,
		ExcludeTags:                v.ExcludeTags,
		RequireAnyTags:             v.RequireAnyTags,
		AnyOwnerTag:                v.AnyOwnerTag,
		AddedAfter:                 v.AddedAfter,
		AddedBefore:                v.AddedBefore,
		UpdatedAfter:               v.UpdatedAfter,
		UpdatedBefore:              v.UpdatedBefore,
		Type:                       v.Type,
		Genres:                     v.Genres,
		ReleaseGate:                v.ReleaseGate,
		Playable:                   v.Playable,
		DebridCached:               v.DebridCached,
		Qualities:                  v.Qualities,
		EvidenceResolutions:        v.EvidenceResolutions,
		EvidenceHDR:                v.EvidenceHDR,
		EvidenceAudioLanguages:     v.EvidenceAudioLanguages,
		Anime:                      v.Anime,
		Kids:                       v.Kids,
		Tags:                       v.Tags,
		Keywords:                   v.Keywords,
		YearFrom:                   v.YearFrom,
		YearTo:                     v.YearTo,
		Years:                      v.Years,
		ExcludeYears:               v.ExcludeYears,
		MinVotes:                   v.MinVotes,
		MaxVotes:                   v.MaxVotes,
		MinPopularity:              v.MinPopularity,
		MaxPopularity:              v.MaxPopularity,
		DateAddedFrom:              v.DateAddedFrom,
		DateAddedTo:                v.DateAddedTo,
		EtherAddedFrom:             v.EtherAddedFrom,
		EtherAddedTo:               v.EtherAddedTo,
		Statuses:                   v.Statuses,
		MinSeasons:                 v.MinSeasons,
		MaxSeasons:                 v.MaxSeasons,
		MinEpisodes:                v.MinEpisodes,
		MaxEpisodes:                v.MaxEpisodes,
		MinRating:                  v.MinRating,
		MaxRating:                  v.MaxRating,
		MaxRatingExclusive:         v.MaxRatingExclusive,
		ExcludeRatings:             v.ExcludeRatings,
		MaxRuntime:                 v.MaxRuntime,
		MinRuntime:                 v.MinRuntime,
		ExcludeRuntimes:            v.ExcludeRuntimes,
		Languages:                  v.Languages,
		Countries:                  v.Countries,
		ExcludeCountries:           v.ExcludeCountries,
		ContentRatings:             v.ContentRatings,
		ExcludeContentRatings:      v.ExcludeContentRatings,
		MaxContentRating:           v.MaxContentRating,
		SaferPlexRating:            v.SaferPlexRating,
		Collection:                 v.Collection,
		Collections:                v.Collections,
		ExcludeCollections:         v.ExcludeCollections,
		Person:                     v.Person,
		Credits:                    mapOutput(v.Credits, encodeOutputCreditFilter),
		Studio:                     v.Studio,
		Studios:                    v.Studios,
		StudioFilters:              mapOutput(v.StudioFilters, encodeOutputStringFilter),
		FirstCharacter:             v.FirstCharacter,
		NameStartsWith:             v.NameStartsWith,
		NameStartsWithOrGreater:    v.NameStartsWithOrGreater,
		NameLessThan:               v.NameLessThan,
		Query:                      v.Query,
		Facets:                     v.Facets,
		TitleFilters:               mapOutput(v.TitleFilters, encodeOutputStringFilter),
		ReleasedFilters:            mapOutput(v.ReleasedFilters, encodeOutputDateFilter),
		MinContentRating:           v.MinContentRating,
		IncludeCollectionNames:     v.IncludeCollectionNames,
		ExcludeCollectionNames:     v.ExcludeCollectionNames,
	}
}

func decodeOutputFilter(v outputFilter) core.Filter {
	return core.Filter{
		PlayableResolutions:        v.PlayableResolutions,
		ExcludePlayableResolutions: v.ExcludePlayableResolutions,
		Topic:                      v.Topic,
		LocalOnly:                  v.LocalOnly,
		CatalogCandidates:          v.CatalogCandidates,
		ManualLibraryID:            v.ManualLibraryID,
		LibraryScopeID:             v.LibraryScopeID,
		LocalFileAdded:             v.LocalFileAdded,
		EpisodeShowKey:             v.EpisodeShowKey,
		EpisodeSeasonKey:           v.EpisodeSeasonKey,
		IndexedSeasons:             mapOutputPointer(v.IndexedSeasons, decodeOutputIndexedSeasonFilter),
		HideSpecialsInIndex:        v.HideSpecialsInIndex,
		CatalogViewerID:            v.CatalogViewerID,
		CatalogRuleRevision:        v.CatalogRuleRevision,
		Group:                      mapOutputPointer(v.Group, decodeOutputFilterGroup),
		DigitalDiscovery:           v.DigitalDiscovery,
		DigitalDateEvidence:        v.DigitalDateEvidence,
		HomeReleaseOffsetDays:      v.HomeReleaseOffsetDays,
		AvailabilityKeepKeys:       v.AvailabilityKeepKeys,
		GatePolicy:                 v.GatePolicy,
		MovieGateCutoff:            v.MovieGateCutoff,
		ShowGateCutoff:             v.ShowGateCutoff,
		GateShowAired:              v.GateShowAired,
		EpisodeGateCutoff:          v.EpisodeGateCutoff,
		GateNow:                    v.GateNow,
		GateUpcomingMovies:         v.GateUpcomingMovies,
		GateRev:                    v.GateRev,
		GateSeedCutoff:             v.GateSeedCutoff,
		HiddenMovieSeq:             v.HiddenMovieSeq,
		HiddenShowSeq:              v.HiddenShowSeq,
		HiddenEpisodeSeq:           v.HiddenEpisodeSeq,
		ChildVisibility:            mapOutputPointer(v.ChildVisibility, decodeOutputFilter),
		MovieFilter:                mapOutputPointer(v.MovieFilter, decodeOutputFilter),
		EpisodeFilter:              mapOutputPointer(v.EpisodeFilter, decodeOutputFilter),
		RuleVisibility:             v.RuleVisibility,
		ApplyCanonicalInPreview:    v.ApplyCanonicalInPreview,
		PreviewRules:               mapOutput(v.PreviewRules, decodeOutputLibraryExclusion),
		PreviewFallback:            v.PreviewFallback,
		ExtraRules:                 mapOutput(v.ExtraRules, decodeOutputLibraryExclusion),
		ExtraFallback:              v.ExtraFallback,
		TabRules:                   mapOutput(v.TabRules, decodeOutputLibraryExclusion),
		TabFallback:                v.TabFallback,
		KnownAddedDate:             v.KnownAddedDate,
		ExcludeKeys:                v.ExcludeKeys,
		StepAsideProtocol:          v.StepAsideProtocol,
		StepAsideRevision:          v.StepAsideRevision,
		StepAsideSessionKeys:       v.StepAsideSessionKeys,
		IncludeKeys:                v.IncludeKeys,
		CollectionMembers:          v.CollectionMembers,
		CatalogueSources:           v.CatalogueSources,
		ExcludeGenres:              v.ExcludeGenres,
		ExcludeKeywords:            v.ExcludeKeywords,
		RequireViewerTags:          v.RequireViewerTags,
		ExcludeTags:                v.ExcludeTags,
		RequireAnyTags:             v.RequireAnyTags,
		AnyOwnerTag:                v.AnyOwnerTag,
		AddedAfter:                 v.AddedAfter,
		AddedBefore:                v.AddedBefore,
		UpdatedAfter:               v.UpdatedAfter,
		UpdatedBefore:              v.UpdatedBefore,
		Type:                       v.Type,
		Genres:                     v.Genres,
		ReleaseGate:                v.ReleaseGate,
		Playable:                   v.Playable,
		DebridCached:               v.DebridCached,
		Qualities:                  v.Qualities,
		EvidenceResolutions:        v.EvidenceResolutions,
		EvidenceHDR:                v.EvidenceHDR,
		EvidenceAudioLanguages:     v.EvidenceAudioLanguages,
		Anime:                      v.Anime,
		Kids:                       v.Kids,
		Tags:                       v.Tags,
		Keywords:                   v.Keywords,
		YearFrom:                   v.YearFrom,
		YearTo:                     v.YearTo,
		Years:                      v.Years,
		ExcludeYears:               v.ExcludeYears,
		MinVotes:                   v.MinVotes,
		MaxVotes:                   v.MaxVotes,
		MinPopularity:              v.MinPopularity,
		MaxPopularity:              v.MaxPopularity,
		DateAddedFrom:              v.DateAddedFrom,
		DateAddedTo:                v.DateAddedTo,
		EtherAddedFrom:             v.EtherAddedFrom,
		EtherAddedTo:               v.EtherAddedTo,
		Statuses:                   v.Statuses,
		MinSeasons:                 v.MinSeasons,
		MaxSeasons:                 v.MaxSeasons,
		MinEpisodes:                v.MinEpisodes,
		MaxEpisodes:                v.MaxEpisodes,
		MinRating:                  v.MinRating,
		MaxRating:                  v.MaxRating,
		MaxRatingExclusive:         v.MaxRatingExclusive,
		ExcludeRatings:             v.ExcludeRatings,
		MaxRuntime:                 v.MaxRuntime,
		MinRuntime:                 v.MinRuntime,
		ExcludeRuntimes:            v.ExcludeRuntimes,
		Languages:                  v.Languages,
		Countries:                  v.Countries,
		ExcludeCountries:           v.ExcludeCountries,
		ContentRatings:             v.ContentRatings,
		ExcludeContentRatings:      v.ExcludeContentRatings,
		MaxContentRating:           v.MaxContentRating,
		SaferPlexRating:            v.SaferPlexRating,
		Collection:                 v.Collection,
		Collections:                v.Collections,
		ExcludeCollections:         v.ExcludeCollections,
		Person:                     v.Person,
		Credits:                    mapOutput(v.Credits, decodeOutputCreditFilter),
		Studio:                     v.Studio,
		Studios:                    v.Studios,
		StudioFilters:              mapOutput(v.StudioFilters, decodeOutputStringFilter),
		FirstCharacter:             v.FirstCharacter,
		NameStartsWith:             v.NameStartsWith,
		NameStartsWithOrGreater:    v.NameStartsWithOrGreater,
		NameLessThan:               v.NameLessThan,
		Query:                      v.Query,
		Facets:                     v.Facets,
		TitleFilters:               mapOutput(v.TitleFilters, decodeOutputStringFilter),
		ReleasedFilters:            mapOutput(v.ReleasedFilters, decodeOutputDateFilter),
		MinContentRating:           v.MinContentRating,
		IncludeCollectionNames:     v.IncludeCollectionNames,
		ExcludeCollectionNames:     v.ExcludeCollectionNames,
	}
}
