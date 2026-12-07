// Package trackprefs persists viewer stream policy and show-specific choices.
package trackprefs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("trackprefs", 1, `CREATE TABLE trackprefs_rules(user_id INTEGER PRIMARY KEY, rules TEXT NOT NULL); CREATE TABLE trackprefs_memory(user_id INTEGER NOT NULL, show_id INTEGER NOT NULL, kind TEXT NOT NULL, choice TEXT NOT NULL, updated_at INTEGER NOT NULL, PRIMARY KEY(user_id,show_id,kind));`)
}

// User zero is the owner-configured fallback policy; positive IDs are overrides.
type Rules struct {
	AudioLanguages     []string        `json:"audioLanguages"`
	SubtitleLanguages  []string        `json:"subtitleLanguages"`
	PreferOriginal     bool            `json:"preferOriginal"`
	SubtitleMode       string          `json:"subtitleMode"`  // off, forced-only, foreign-only, always
	SubtitleStyle      string          `json:"subtitleStyle"` // normal, sdh, forced
	SubtitleAppearance json.RawMessage `json:"subtitleAppearance,omitempty"`
	Loudness           bool            `json:"loudness"`
	NightMode          bool            `json:"nightMode"`
	DialogueBoost      bool            `json:"dialogueBoost"`
	MaxBitrateKbps     int             `json:"maxBitrateKbps,omitempty"` // 0 means no viewer preference
	MaxHeight          int             `json:"maxHeight,omitempty"`
	PreferredQuality   string          `json:"preferredQuality,omitempty"`
}
type Choice struct {
	Language string `json:"language"`
	Forced   bool   `json:"forced"`
	SDH      bool   `json:"sdh"`
	Off      bool   `json:"off"`
}
type Selection struct {
	Audio    int
	Subtitle int
}
type Options struct {
	ShowName func(context.Context, int64) string
	// SyncLanguages mirrors a viewer's ordered audio and subtitle lists onto
	// auth_users.audio_languages and auth_users.subtitle_languages, for code
	// that reads them from the user record. It runs after every write of the
	// viewer's rules, with empty lists when the rules are deleted. User 0 is
	// the shared default and is not an account row.
	SyncLanguages func(ctx context.Context, user int64, audio, subtitles []string) error
	// ServerLanguage is the catalog metadata language (config catalog.language,
	// for example en-US). It is not the console locale.
	ServerLanguage func() string
	// ProfileLanguages is the owner's preferred audio languages for the
	// title's quality profile. It fills the viewer's audio list when the
	// viewer stored none of their own: prefs > profile preferred > file
	// default flag > title original. Nil skips the layer.
	ProfileLanguages func(ctx context.Context, user int64, key core.RatingKey) []string
	// AccountLayer supplies cached account defaults from the frontend. It sits
	// under the viewer's own row and user 0. A missing callback skips it.
	AccountLayer func(context.Context, int64) (AccountLayer, bool)
	// ViewerGeneration changes when account defaults or viewer membership change.
	ViewerGeneration func() uint64
}

// AccountLayer is a frontend-provided default language layer.
type AccountLayer struct {
	Source           string // Identity label for preference provenance, supplied by the frontend.
	AudioLanguage    string
	AutoSelectAudio  bool
	SubtitleLanguage string
	SubtitleMode     string // Ether names: off, foreign-only, always
}
type rulesCacheKey struct {
	user                    int64
	device, series, library string
}

type Service struct {
	db      *sql.DB
	options Options
	mu      sync.Mutex
	// rulesCache remembers merged rules until a preference write. Playback
	// still applies the rules on every plan; it does not re-read them.
	rulesCache       map[rulesCacheKey]cachedRules
	rulesGeneration  uint64
	viewerGeneration uint64
}

type cachedRules struct {
	rules   Rules
	sources map[string]string
}

func (s *Service) forgetRules() {
	s.mu.Lock()
	s.rulesCache = nil
	s.rulesGeneration++
	s.mu.Unlock()
}

func cloneRules(r Rules) Rules {
	r.AudioLanguages = append([]string(nil), r.AudioLanguages...)
	r.SubtitleLanguages = append([]string(nil), r.SubtitleLanguages...)
	r.SubtitleAppearance = append(json.RawMessage(nil), r.SubtitleAppearance...)
	return r
}

func New(db *sql.DB, opts ...Options) *Service {
	s := &Service{db: db}
	if len(opts) > 0 {
		s.options = opts[0]
	}
	return s
}
func Default() Rules {
	return Rules{AudioLanguages: []string{}, SubtitleLanguages: []string{}, SubtitleMode: "off", SubtitleStyle: "normal"}
}

// canonicalizeLanguages folds the viewer's stored audio and subtitle language
// spellings onto canonical BCP 47 tags, so "Português" and "pt-BR" are the
// same stored preference and multi-word names ("Brazilian Portuguese") pass
// validation instead of being rejected for their length or space.
func (r *Rules) canonicalizeLanguages() {
	r.AudioLanguages = canonicalLanguages(r.AudioLanguages)
	r.SubtitleLanguages = canonicalLanguages(r.SubtitleLanguages)
}

func (r Rules) Validate() error {
	if r.MaxBitrateKbps < 0 || r.MaxHeight < 0 {
		return errors.New("invalid bitrate preference")
	}
	if r.PreferredQuality != "" {
		values := map[string]int{"auto": 0, "original": 0, "480p": 480, "720p": 720, "1080p": 1080, "2160p": 2160}
		if height, ok := values[r.PreferredQuality]; !ok || height != r.MaxHeight {
			return errors.New("invalid quality preference")
		}
	}
	switch r.SubtitleMode {
	case "off", "forced-only", "foreign-only", "always":
	default:
		return errors.New("invalid subtitle mode")
	}
	switch r.SubtitleStyle {
	case "normal", "sdh", "forced":
	default:
		return errors.New("invalid subtitle style")
	}
	if len(r.AudioLanguages) > 20 || len(r.SubtitleLanguages) > 20 {
		return errors.New("too many languages")
	}
	for _, lang := range append(append([]string{}, r.AudioLanguages...), r.SubtitleLanguages...) {
		if len(lang) < 2 || len(lang) > 15 || strings.ContainsAny(lang, " /\\\t\r\n") {
			return errors.New("invalid language code")
		}
	}
	return validateAppearance(r.SubtitleAppearance)
}
func (s *Service) PutRules(ctx context.Context, user int64, r Rules) error {
	if user < 0 {
		return errors.New("invalid user")
	}
	r.canonicalizeLanguages()
	if err := r.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO trackprefs_rules(user_id,rules) VALUES(?,?) ON CONFLICT(user_id) DO UPDATE SET rules=excluded.rules`, user, string(b))
	if err != nil {
		return err
	}
	s.forgetRules()
	return s.syncLanguages(ctx, user, r)
}

// HasViewerRules reports whether this viewer stored their own rules. GetRules
// also falls back to user 0, the shared default, which is not a change this
// viewer made.
func (s *Service) HasViewerRules(ctx context.Context, user int64) (bool, error) {
	if user <= 0 {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM trackprefs_rules WHERE user_id=?`, user).Scan(&n)
	return n > 0, err
}

// storedValue is one memoized row read: its raw value, and whether it exists.
type storedValue struct {
	raw   string
	found bool
}

func (s *Service) storedRules(ctx context.Context, user int64) (Rules, bool, error) {
	row, err := reqmemo.Do(ctx, "trackprefs:stored:"+strconv.FormatInt(user, 10), func() (storedValue, error) {
		var v storedValue
		err := s.db.QueryRowContext(ctx, `SELECT rules FROM trackprefs_rules WHERE user_id=?`, user).Scan(&v.raw)
		if errors.Is(err, sql.ErrNoRows) {
			return v, nil
		}
		v.found = err == nil
		return v, err
	})
	if err != nil || !row.found {
		return Default(), false, err
	}
	r := Default()
	if err = json.Unmarshal([]byte(row.raw), &r); err != nil {
		return r, false, err
	}
	if r.AudioLanguages == nil {
		r.AudioLanguages = []string{}
	}
	if r.SubtitleLanguages == nil {
		r.SubtitleLanguages = []string{}
	}
	return r, true, nil
}

func (s *Service) GetRules(ctx context.Context, user int64) (Rules, error) {
	r := Default()
	r = s.fillAccountLayer(ctx, user, r)
	if user > 0 {
		if shared, ok, err := s.storedRules(ctx, 0); err != nil {
			return r, err
		} else if ok {
			r = overlayRules(r, shared)
		}
	}
	if own, ok, err := s.storedRules(ctx, user); err != nil {
		return r, err
	} else if ok {
		r = overlayRules(r, own)
	}
	return r, nil
}

func overlayRules(base, over Rules) Rules {
	if len(over.AudioLanguages) > 0 {
		base.AudioLanguages = append([]string(nil), over.AudioLanguages...)
	}
	if len(over.SubtitleLanguages) > 0 {
		base.SubtitleLanguages = append([]string(nil), over.SubtitleLanguages...)
	}
	base.PreferOriginal = over.PreferOriginal
	base.SubtitleMode = over.SubtitleMode
	base.SubtitleStyle = over.SubtitleStyle
	if len(over.SubtitleAppearance) > 0 {
		base.SubtitleAppearance = append(json.RawMessage(nil), over.SubtitleAppearance...)
	}
	base.Loudness = over.Loudness
	base.NightMode = over.NightMode
	base.DialogueBoost = over.DialogueBoost
	base.MaxBitrateKbps = over.MaxBitrateKbps
	base.MaxHeight = over.MaxHeight
	base.PreferredQuality = over.PreferredQuality
	return base
}
func (s *Service) DeleteRules(ctx context.Context, user int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM trackprefs_rules WHERE user_id=?`, user); err != nil {
		return err
	}
	s.forgetRules()
	return s.syncLanguages(ctx, user, Default())
}

// memoryTarget is the row id for a remembered track. Episodes share one row
// per show. Movies keep their own row, under the rating key, so a movie id
// cannot collide with a show id and a per-title choice is not discarded.
func memoryTarget(key core.RatingKey) (int64, bool) {
	switch key.Kind() {
	case core.KindEpisode:
		id := key.TMDB()
		return id, id > 0
	case core.KindMovie:
		return int64(key), key.Valid()
	default:
		return 0, false
	}
}

func rememberedTrackLanguage(track core.StreamInfo) string {
	if n := langtag.Normalize(track.Language); n != "" {
		return n
	}
	if eff := langtag.EffectiveLanguages(track.Language, track.Title); len(eff) > 0 {
		if n := langtag.Normalize(eff[0]); n != "" {
			return n
		}
		return strings.ToLower(eff[0])
	}
	return ""
}

func (s *Service) Remember(ctx context.Context, user int64, key core.RatingKey, kind string, track *core.StreamInfo) error {
	target, ok := memoryTarget(key)
	if !ok {
		return nil
	}
	if user <= 0 || (kind != "audio" && kind != "subtitle") {
		return errors.New("invalid stream memory")
	}
	if track == nil && kind == "audio" {
		return nil
	}
	c := Choice{Off: track == nil}
	if track != nil {
		if track.Type != kind {
			return errors.New("stream type does not match")
		}
		c.Language = rememberedTrackLanguage(*track)
		c.Forced = forced(*track)
		c.SDH = sdh(*track)
	}
	b, _ := json.Marshal(c)
	_, err := s.db.ExecContext(ctx, `INSERT INTO trackprefs_memory VALUES(?,?,?,?,?) ON CONFLICT(user_id,show_id,kind) DO UPDATE SET choice=excluded.choice,updated_at=excluded.updated_at`, user, target, kind, string(b), time.Now().Unix())
	return err
}

// ForgetChoice restores automatic selection for one track kind without
// removing the viewer's choice for the other kind.
func (s *Service) ForgetChoice(ctx context.Context, user int64, key core.RatingKey, kind string) error {
	target, ok := memoryTarget(key)
	if !ok {
		return nil
	}
	if user <= 0 || (kind != "audio" && kind != "subtitle") {
		return errors.New("invalid stream memory")
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM trackprefs_memory WHERE user_id=? AND show_id=? AND kind=?`, user, target, kind)
	return err
}

// SubtitleOff reports whether the viewer's remembered subtitle choice for
// key's title is Off.
func (s *Service) SubtitleOff(ctx context.Context, user int64, key core.RatingKey) (bool, error) {
	c, ok, err := s.choice(ctx, user, key, "subtitle")
	return ok && c.Off, err
}

func (s *Service) Forget(ctx context.Context, user, show int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM trackprefs_memory WHERE user_id=? AND show_id=?`, user, show)
	return err
}

// PreloadChoices batches remembered tracks for a rendered page. Missing choices
// are memoized too; otherwise a page of episodes still issues two reads per show.
// The memo belongs only to this read request and retains its normal short TTL.
func (s *Service) PreloadChoices(ctx context.Context, user int64, keys []core.RatingKey) error {
	if !reqmemo.Active(ctx) {
		return nil
	}
	seen := map[int64]bool{}
	var targets []int64
	for _, key := range keys {
		if target, ok := memoryTarget(key); ok && !seen[target] {
			seen[target] = true
			targets = append(targets, target)
		}
	}
	for len(targets) > 0 {
		n := min(len(targets), 500)
		batch := targets[:n]
		targets = targets[n:]
		args := []any{user}
		for _, target := range batch {
			args = append(args, target)
		}
		rows, err := s.db.QueryContext(ctx, `SELECT show_id,kind,choice FROM trackprefs_memory WHERE user_id=? AND show_id IN (?`+strings.Repeat(",?", n-1)+`)`, args...)
		if err != nil {
			return err
		}
		values := map[string]storedValue{}
		for rows.Next() {
			var target int64
			var kind, raw string
			if err = rows.Scan(&target, &kind, &raw); err != nil {
				rows.Close()
				return err
			}
			values[memoryMemoKey(user, target, kind)] = storedValue{raw: raw, found: true}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, target := range batch {
			for _, kind := range []string{"audio", "subtitle"} {
				key := memoryMemoKey(user, target, kind)
				_, _ = reqmemo.Do(ctx, key, func() (storedValue, error) { return values[key], nil })
			}
		}
	}
	return nil
}

func memoryMemoKey(user, target int64, kind string) string {
	return fmt.Sprintf("trackprefs:memory:%d:%v:%s", user, target, kind)
}

func (s *Service) choice(ctx context.Context, user int64, key core.RatingKey, kind string) (Choice, bool, error) {
	var c Choice
	target, ok := memoryTarget(key)
	if !ok {
		return c, false, nil
	}
	row, err := reqmemo.Do(ctx, memoryMemoKey(user, target, kind), func() (storedValue, error) {
		var v storedValue
		err := s.db.QueryRowContext(ctx, `SELECT choice FROM trackprefs_memory WHERE user_id=? AND show_id=? AND kind=?`, user, target, kind).Scan(&v.raw)
		if errors.Is(err, sql.ErrNoRows) {
			return v, nil
		}
		v.found = err == nil
		return v, err
	})
	if err != nil {
		return c, false, err
	}
	if !row.found {
		return c, false, nil
	}
	err = json.Unmarshal([]byte(row.raw), &c)
	return c, err == nil, err
}

// SDH reports whether a subtitle track is for the hearing impaired (by its
// title, as pick ranks it).
func SDH(t core.StreamInfo) bool { return sdh(t) }

func forced(t core.StreamInfo) bool {
	return t.Forced || (t.Type == "subtitle" && langtag.ForcedSubtitleTitle(t.Title))
}

func sdh(t core.StreamInfo) bool {
	v := strings.ToLower(t.Title)
	return strings.Contains(v, "sdh") || strings.Contains(v, "hearing impaired") || strings.Contains(v, "[cc]") || v == "cc"
}

// rankLanguage orders configured language preferences first, extended BCP-47
// match rank second, and leaves space for pick's style/default bonuses last.
// With at most 20 configured languages plus the original language, the score
// stays below the 10000-point explicit-choice bonus.
func rankLanguage(code string, want []string) int {
	for i, v := range want {
		if rank := langtag.MatchRank(v, code); rank > 0 {
			return (len(want)-i)*300 + rank*40
		}
	}
	return 0
}

func rankStreamLanguage(t core.StreamInfo, want []string) int {
	for i, v := range want {
		if rank := langtag.BestStreamMatchRank(v, t.Language, t.Title); rank > 0 {
			return (len(want)-i)*300 + rank*40
		}
	}
	return 0
}

// nonMainAudioPenalty outweighs every bonus pick can add (language order,
// default flag, remembered choice), so a main audio track always wins.
const nonMainAudioPenalty = 1_000_000

func pick(streams []core.StreamInfo, kind string, want []string, style string, forcedOnly bool, memory *Choice, original string) int {
	best, score := -1, math.MinInt
	for i, t := range streams {
		if t.Type != kind || (forcedOnly && !forced(t)) {
			continue
		}
		matched := rankStreamLanguage(t, want)
		// A release's default flag cannot make an unrelated language a
		// viewer preference. Audio may fall back; unwanted subtitles stay off.
		remembered := memory != nil && rememberedTrackLanguage(t) == langtag.Normalize(memory.Language) && forced(t) == memory.Forced && sdh(t) == memory.SDH
		if kind == "subtitle" && matched == 0 && !remembered {
			continue
		}
		n := matched
		if t.Default {
			n += 5
		}
		if kind == "audio" && matched == 0 && rankStreamLanguage(t, []string{original}) > 0 {
			// No preference matched this stream: the title's original
			// language outranks an arbitrary first stream. A viewer who
			// asked for languages this file lacks gets the original over the
			// file's default flag (on a dubbed release that marks a third
			// language's dub); with no preference at all the flag still wins.
			if len(want) > 0 {
				n += 8
			} else {
				n += 2
			}
		}
		if kind == "audio" && langtag.TrackRole(t.Title, t.Commentary, t.VisualImpaired) != langtag.RoleMain {
			// Commentary and audio description play only when the file
			// has no main audio track: a wanted language, a remembered
			// choice or the default flag never lifts them above one.
			n -= nonMainAudioPenalty
		}
		if kind == "subtitle" {
			if (style == "sdh") == sdh(t) {
				n += 10
			}
			if (style == "forced") == forced(t) {
				n += 10
			}
		}
		if remembered {
			n += 10000
		}
		if n > score {
			best, score = i, n
		}
	}
	return best
}

// DefaultAudio selects an audio stream position from the supplied language
// order and title language, without fetching a viewer's saved track selection.
func DefaultAudio(info core.MediaInfo, wanted []string, original string) int {
	return pick(info.Streams, "audio", wanted, "", false, nil, original)
}

// Select returns positions in MediaInfo.Streams, never ffprobe indices.
func (s *Service) Select(ctx context.Context, user int64, key core.RatingKey, info core.MediaInfo, original string) (Selection, error) {
	out := Selection{-1, -1}
	r, err := s.GetRules(ctx, user)
	if err != nil {
		return out, err
	}
	return s.selectRules(ctx, user, key, info, original, r)
}

// SelectScoped falls back to Select unchanged when no scoped preference applies.
func (s *Service) SelectScoped(ctx context.Context, user int64, key core.RatingKey, info core.MediaInfo, original string, scope Scope) (Selection, bool, error) {
	rules, changed, err := s.ScopedRules(ctx, user, scope)
	if err != nil {
		return Selection{-1, -1}, false, err
	}
	if !changed {
		return Selection{}, false, nil
	}
	selection, err := s.selectRules(ctx, user, key, info, original, rules)
	return selection, true, err
}

func (s *Service) selectRules(ctx context.Context, user int64, key core.RatingKey, info core.MediaInfo, original string, r Rules) (Selection, error) {
	out := Selection{-1, -1}
	a, hasA, err := s.choice(ctx, user, key, "audio")
	if err != nil {
		return out, err
	}
	b, hasB, err := s.choice(ctx, user, key, "subtitle")
	if err != nil {
		return out, err
	}
	r = s.sharedLanguages(ctx, user, r)
	if len(r.AudioLanguages) == 0 && s.options.ProfileLanguages != nil {
		r.AudioLanguages = canonicalLanguages(s.options.ProfileLanguages(ctx, user, key))
	}
	server := s.serverLanguage()
	want := AudioOrder(r.AudioLanguages, server, original, r.PreferOriginal)
	var am *Choice
	if hasA {
		am = &a
	}
	out.Audio = pick(info.Streams, "audio", want, "", false, am, original)
	if hasB && b.Off {
		return out, nil
	}
	understood := viewerLanguages(r.AudioLanguages, server)
	foreign := out.Audio >= 0 && len(understood) > 0 && rankStreamLanguage(info.Streams[out.Audio], understood) == 0
	if !hasB && r.SubtitleMode == "off" && !foreign {
		return out, nil
	}
	foreignUnderstood := false
	if !hasB && r.SubtitleMode == "foreign-only" {
		known := foreignOnlyLanguages(r, server)
		if len(known) == 0 {
			return out, nil
		}
		foreignUnderstood = out.Audio >= 0 && rankStreamLanguage(info.Streams[out.Audio], known) > 0
	}
	var bm *Choice
	if hasB {
		// A signs-only fallback on one episode must not pin partial subtitles
		// on later episodes when this viewer asks for full dialogue. Apply this
		// to old stored choices too, without erasing the viewer's language.
		if b.Forced && r.SubtitleStyle == "normal" && r.SubtitleMode != "forced-only" {
			b.Forced, b.SDH = false, false
		}
		bm = &b
	}
	style := r.SubtitleStyle
	// Subtitles off still shows a forced track for foreign audio, and
	// foreign-only shows a forced track when the audio is understood — only a
	// forced one: a full track the viewer never asked for is not "off" or
	// "foreign-only", and an image track would be burned into the video (#313, #1156).
	forcedFallback := !hasB && ((r.SubtitleMode == "off" && foreign) || foreignUnderstood)
	if forcedFallback {
		style = "forced"
	}
	out.Subtitle = pick(info.Streams, "subtitle", subtitleOrder(r, server, original), style, !hasB && r.SubtitleMode == "forced-only" || forcedFallback, bm, original)
	return out, nil
}

// sharedLanguages fills an empty viewer list from user 0. GetRules already
// returns user 0 when the viewer has no row; a viewer row with a blank list
// would otherwise hide that shared language. PreferOriginal is left alone:
// it ranks the title original first and is not this chain.
func (s *Service) sharedLanguages(ctx context.Context, user int64, r Rules) Rules {
	if user <= 0 || (len(r.AudioLanguages) > 0 && len(r.SubtitleLanguages) > 0) {
		return r
	}
	shared, err := s.GetRules(ctx, 0)
	if err != nil {
		return r
	}
	if len(r.AudioLanguages) == 0 {
		r.AudioLanguages = append([]string(nil), shared.AudioLanguages...)
	}
	if len(r.SubtitleLanguages) == 0 {
		r.SubtitleLanguages = append([]string(nil), shared.SubtitleLanguages...)
	}
	return r
}

func (s *Service) fillAccountLayer(ctx context.Context, user int64, r Rules) Rules {
	if s == nil || s.options.AccountLayer == nil || user <= 0 {
		return r
	}
	layer, ok := s.options.AccountLayer(ctx, user)
	if !ok {
		return r
	}
	if len(r.AudioLanguages) == 0 && layer.AutoSelectAudio && layer.AudioLanguage != "" {
		r.AudioLanguages = []string{layer.AudioLanguage}
	}
	if len(r.SubtitleLanguages) == 0 && layer.SubtitleLanguage != "" {
		r.SubtitleLanguages = []string{layer.SubtitleLanguage}
	}
	if layer.SubtitleMode != "" {
		r.SubtitleMode = layer.SubtitleMode
	}
	return r
}

func (s *Service) serverLanguage() string {
	if s == nil || s.options.ServerLanguage == nil {
		return ""
	}
	return strings.TrimSpace(s.options.ServerLanguage())
}

// AudioOrder is the audio preference for one playback. audio is the viewer's
// list, or user 0's list when the viewer saved none. PreferOriginal ranks the
// title original first. Otherwise the order is that list, then the catalog
// language. The title's original language is deliberately NOT a ranked
// preference: a file track in any language of this order wins. When none
// matches, pick prefers the original language over the file's
// default-flagged track (on a dubbed release the flag marks a third
// language's dub); only with an empty order does the default flag win, with
// the original language next.
func AudioOrder(audio []string, server, original string, preferOriginal bool) []string {
	var want []string
	if preferOriginal {
		want = appendLanguage(want, original)
	}
	for _, lang := range audio {
		want = appendLanguage(want, lang)
	}
	want = appendLanguageFallback(want, server)
	return want
}

func subtitleOrder(r Rules, server, original string) []string {
	if len(r.SubtitleLanguages) > 0 {
		return appendLanguageFallback(AudioOrder(r.SubtitleLanguages, server, original, false), original)
	}
	return appendLanguageFallback(AudioOrder(r.AudioLanguages, server, original, r.PreferOriginal), original)
}

// foreignOnlyLanguages returns the languages considered understood in
// foreign-only mode: the viewer's subtitle languages, else their audio
// languages, else the catalog language.
func foreignOnlyLanguages(r Rules, server string) []string {
	if len(r.SubtitleLanguages) > 0 {
		return append([]string(nil), r.SubtitleLanguages...)
	}
	if len(r.AudioLanguages) > 0 {
		return append([]string(nil), r.AudioLanguages...)
	}
	return viewerLanguages(nil, server)
}

// viewerLanguages is the language the viewer is assumed to understand.
// The title's original language is not one of them.
func viewerLanguages(audio []string, server string) []string {
	if len(audio) > 0 {
		return append([]string(nil), audio...)
	}
	if server != "" {
		return []string{server}
	}
	return nil
}

// canonicalLanguages folds every accepted spelling ("pt-BR", "pt_br",
// "por", "Portuguese", "Português", "Brazilian Portuguese") onto one
// canonical BCP 47 tag per language, preserving first-seen order and the
// region when the spelling carries one. Identical canonical tags collapse;
// a value no spelling maps to is kept trimmed and unchanged.
func canonicalLanguages(langs []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, l := range langs {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		c := langtag.CanonicalBCP47(l)
		if c == "" {
			c = l
		}
		key := strings.ToLower(c)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, c)
	}
	return out
}

func appendLanguage(have []string, lang string) []string {
	lang = strings.TrimSpace(lang)
	if lang == "" {
		return have
	}
	canon := strings.ToLower(langtag.CanonicalBCP47(lang))
	norm := langtag.Normalize(lang)
	for _, v := range have {
		if canon != "" && strings.ToLower(langtag.CanonicalBCP47(v)) == canon && (norm == "" || langtag.Normalize(v) == norm) {
			return have
		}
		if canon == "" && strings.EqualFold(strings.TrimSpace(v), lang) {
			return have
		}
	}
	return append(have, lang)
}

// appendLanguageFallback appends a server/original fallback language only when
// have does not already cover its normalized language family.
func appendLanguageFallback(have []string, lang string) []string {
	lang = strings.TrimSpace(lang)
	if lang == "" {
		return have
	}
	key := langtag.Normalize(lang)
	for _, v := range have {
		if key != "" && langtag.Normalize(v) == key {
			return have
		}
		if key == "" && strings.EqualFold(strings.TrimSpace(v), lang) {
			return have
		}
	}
	return append(have, lang)
}

// AudioFilters returns only known ffmpeg filters; arbitrary client strings never enter the command.
func (r Rules) AudioFilters(channels int) []string {
	var f []string
	if r.DialogueBoost && channels >= 6 {
		f = append(f, "pan=stereo|FL=0.7*FL+0.7*FC|FR=0.7*FR+0.7*FC")
	}
	if r.NightMode {
		f = append(f, "acompressor=threshold=0.125:ratio=4:attack=20:release=250:makeup=2")
	}
	if r.Loudness {
		f = append(f, "loudnorm=I=-16:TP=-1.5:LRA=11")
	}
	return f
}

type SavedChoice struct {
	ShowID    int64  `json:"showId"`
	ShowTitle string `json:"showTitle,omitempty"`
	Kind      string `json:"kind"`
	Choice    Choice `json:"choice"`
	UpdatedAt int64  `json:"updatedAt"`
}

func (s *Service) Memory(ctx context.Context, user int64) ([]SavedChoice, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT show_id,kind,choice,updated_at FROM trackprefs_memory WHERE user_id=? ORDER BY show_id,kind`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SavedChoice{}
	for rows.Next() {
		var v SavedChoice
		var raw string
		if err = rows.Scan(&v.ShowID, &v.Kind, &raw, &v.UpdatedAt); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(raw), &v.Choice); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if s.options.ShowName != nil {
		for i := range out {
			out[i].ShowTitle = s.options.ShowName(ctx, out[i].ShowID)
		}
	}
	return out, nil
}

// SetSubtitlePreferences updates only subtitle fields, preserving concurrent
// audio and other rule changes. The compare-and-swap is shared across nodes.
func (s *Service) SetSubtitlePreferences(ctx context.Context, user int64, languages []string, mode string) error {
	return s.updateViewerRules(ctx, user, func(r *Rules) {
		r.SubtitleLanguages = append([]string(nil), languages...)
		r.SubtitleMode = mode
	})
}

func (s *Service) SetAudioPreferences(ctx context.Context, user int64, languages []string) error {
	return s.updateViewerRules(ctx, user, func(r *Rules) { r.AudioLanguages = append([]string(nil), languages...) })
}

func (s *Service) SetSubtitleLanguage(ctx context.Context, user int64, languages []string) error {
	return s.updateViewerRules(ctx, user, func(r *Rules) { r.SubtitleLanguages = append([]string(nil), languages...) })
}

func (s *Service) SetSubtitleMode(ctx context.Context, user int64, mode string) error {
	return s.updateViewerRules(ctx, user, func(r *Rules) { r.SubtitleMode = mode })
}

func (s *Service) SetAppearance(ctx context.Context, user int64, raw json.RawMessage) error {
	if err := validateAppearance(raw); err != nil {
		return err
	}
	if len(raw) == 0 || string(raw) == "null" {
		raw = nil
	}
	stored := append(json.RawMessage(nil), raw...)
	return s.updateViewerRules(ctx, user, func(r *Rules) { r.SubtitleAppearance = stored })
}

func (s *Service) SetBitratePreference(ctx context.Context, user int64, kbps int) error {
	return s.updateViewerRules(ctx, user, func(r *Rules) { r.MaxBitrateKbps = kbps })
}

func (s *Service) SetHeightPreference(ctx context.Context, user int64, height int, quality string) error {
	return s.updateViewerRules(ctx, user, func(r *Rules) { r.MaxHeight = height; r.PreferredQuality = quality })
}

func (s *Service) updateViewerRules(ctx context.Context, user int64, update func(*Rules)) error {
	if user <= 0 {
		return errors.New("invalid user")
	}
	for attempt := 0; attempt < 16; attempt++ {
		var old string
		err := s.db.QueryRowContext(ctx, `SELECT rules FROM trackprefs_rules WHERE user_id=?`, user).Scan(&old)
		exists := err == nil
		var rules Rules
		if errors.Is(err, sql.ErrNoRows) {
			rules, err = s.GetRules(ctx, user)
		} else if err == nil {
			rules = Default()
			err = json.Unmarshal([]byte(old), &rules)
		}
		if err != nil {
			return err
		}
		update(&rules)
		rules.canonicalizeLanguages()
		if err = rules.Validate(); err != nil {
			return err
		}
		data, err := json.Marshal(rules)
		if err != nil {
			return err
		}
		var res sql.Result
		if exists {
			res, err = s.db.ExecContext(ctx, `UPDATE trackprefs_rules SET rules=? WHERE user_id=? AND rules=? AND EXISTS(SELECT 1 FROM auth_users WHERE id=? AND active=1)`, string(data), user, old, user)
		} else {
			res, err = s.db.ExecContext(ctx, `INSERT INTO trackprefs_rules(user_id,rules) SELECT ?,? WHERE EXISTS(SELECT 1 FROM auth_users WHERE id=? AND active=1) ON CONFLICT(user_id) DO NOTHING`, user, string(data), user)
		}
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 {
			s.forgetRules()
			return s.syncLanguages(ctx, user, rules)
		}
		var active int
		if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM auth_users WHERE id=? AND active=1`, user).Scan(&active); err != nil {
			return err
		}
		if active == 0 {
			return core.ErrUnauthorized
		}
	}
	return errors.New("trackprefs: concurrent update retry limit")
}

func (s *Service) syncLanguages(ctx context.Context, user int64, r Rules) error {
	if user <= 0 || s.options.SyncLanguages == nil {
		return nil
	}
	return s.options.SyncLanguages(ctx, user, append([]string{}, r.AudioLanguages...), append([]string{}, r.SubtitleLanguages...))
}
