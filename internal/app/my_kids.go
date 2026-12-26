package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safety"
)

// A parent's "My kids" section on /ether/me (admin.MyKids). Every call goes
// through parentKid, so a parent reaches only a linked kid that is a Kids
// account right now, and uses the same functions as the owner's Kids
// section: applyKids for the age group, GrantBonus for bonus time and
// messageViewer (stopThenMessage for a stop) for messages. Each change is
// recorded in the audit log with the parent as the actor.

// myKidsPortal implements admin.MyKids.
type myKidsPortal struct{ a *App }

type selfContentGuideReply struct {
	Enabled   bool              `json:"contentGuideEnabled"`
	Limits    map[string]string `json:"contentGuideMax"`
	Unknown   string            `json:"contentGuideUnknown"`
	Available bool              `json:"contentGuideAvailable"`
}

func (m myKidsPortal) selfGuide(ctx context.Context, viewerID int64) (selfContentGuideReply, error) {
	_, policy, status, err := m.a.kidsStatusOf(ctx, viewerID)
	if err != nil {
		return selfContentGuideReply{}, err
	}
	if status.State == "kids" {
		return selfContentGuideReply{}, admin.MyKidsInvalid("A parent manages this account's Parents Guide limits.")
	}
	return selfContentGuideReply{
		Enabled: policy.ContentGuideEnabled, Limits: cloneGuideMap(policy.ContentGuideMax),
		Unknown: policy.ContentGuideUnknown, Available: m.a.contentGuidePluginAvailable(ctx),
	}, nil
}

func (m myKidsPortal) SelfContentGuide(ctx context.Context, viewerID int64) (any, error) {
	return m.selfGuide(ctx, viewerID)
}

func (m myKidsPortal) SaveSelfContentGuide(ctx context.Context, viewerID int64, fields map[string]json.RawMessage) (any, error) {
	u, err := m.a.users.ActiveUser(ctx, viewerID)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, core.ErrNotFound
	}
	var guide safety.Policy
	for key, raw := range fields {
		switch key {
		case "contentGuideEnabled":
			if err := json.Unmarshal(raw, &guide.ContentGuideEnabled); err != nil {
				return nil, admin.MyKidsInvalid("Choose whether to use Parents Guide limits.")
			}
		case "contentGuideMax":
			if err := json.Unmarshal(raw, &guide.ContentGuideMax); err != nil {
				return nil, admin.MyKidsInvalid("Choose valid category limits.")
			}
		case "contentGuideUnknown":
			if err := json.Unmarshal(raw, &guide.ContentGuideUnknown); err != nil {
				return nil, admin.MyKidsInvalid("Choose what to do when no guide is cached.")
			}
		default:
			return nil, admin.MyKidsInvalid("Only Parents Guide settings can be changed here.")
		}
	}
	if err := m.a.safety.Patch(ctx, viewerID, func(p *safety.Policy) error {
		if p.KidProfile && !u.IsOwner {
			return errors.New("a parent manages this account's Parents Guide limits")
		}
		if _, ok := fields["contentGuideEnabled"]; ok {
			p.ContentGuideEnabled = guide.ContentGuideEnabled
		}
		if _, ok := fields["contentGuideMax"]; ok {
			p.ContentGuideMax = guide.ContentGuideMax
		}
		if _, ok := fields["contentGuideUnknown"]; ok {
			p.ContentGuideUnknown = guide.ContentGuideUnknown
		}
		return nil
	}); err != nil {
		return nil, admin.MyKidsInvalid(upperFirstText(err.Error()))
	}
	return m.selfGuide(ctx, viewerID)
}

// maxParentBonus is the most bonus time a parent adds at once: 12 hours.
const maxParentBonus = 12 * 60

// myKidStream is one stream a kid is watching now.
type myKidStream struct {
	Title    string `json:"title"`
	State    string `json:"state"`
	App      string `json:"app,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	Device   string `json:"device,omitempty"`
}

// myKid is one kid in a parent's list.
type myKid struct {
	ID      int64               `json:"id"`
	Name    string              `json:"name"`
	Age     string              `json:"age"`
	Rating  string              `json:"rating"`
	Watch   *safety.WatchStatus `json:"watch,omitempty"`
	Playing []myKidStream       `json:"playing"`
}

// parentBedtime is the bedtime a parent edits. The time zone stays the
// owner's.
type parentBedtime struct {
	Time        string `json:"time"`
	WeekendTime string `json:"weekendTime,omitempty"`
	WakeTime    string `json:"wakeTime"`
	Days        []int  `json:"days,omitempty"`
	Timezone    string `json:"timezone,omitempty"`
}

// parentPolicy is the part of a kid's settings a parent may change, as
// GET answers it and PUT takes it (any subset of the fields).
type parentPolicy struct {
	DailyMinutesSchoolDay int                   `json:"dailyMinutesSchoolDay"`
	DailyMinutesWeekend   int                   `json:"dailyMinutesWeekend"`
	Weekend               string                `json:"weekend"`
	EpisodesInARow        int                   `json:"episodesInARow"`
	Bedtime               *parentBedtime        `json:"bedtime"`
	StopAtBedtime         bool                  `json:"stopAtBedtime"`
	LimitWarnings         []safety.LimitWarning `json:"limitWarnings"`
	LimitWarningsOff      bool                  `json:"limitWarningsOff"`
	BedtimeStopMessage    string                `json:"bedtimeStopMessage"`
	LimitStopMessage      string                `json:"limitStopMessage"`
	PausedStopMinutes     int                   `json:"pausedStopMinutes"`
	KidsAge               string                `json:"kidsAge"`
	MaxContentRating      string                `json:"maxContentRating"`
	ContentGuideEnabled   bool                  `json:"contentGuideEnabled"`
	ContentGuideMax       map[string]string     `json:"contentGuideMax"`
	ContentGuideUnknown   string                `json:"contentGuideUnknown"`
}

// parentPolicyReply is GET and PUT /api/me/kids/{id}/policy's answer. The
// fields beside policy are read-only.
type parentPolicyReply struct {
	ID     int64        `json:"id"`
	Name   string       `json:"name"`
	Policy parentPolicy `json:"policy"`
	// Timezone is the kid's time zone, which the owner sets.
	Timezone string `json:"timezone"`
	// AllowedHours is true while the owner limits the kid to allowed
	// hours instead of a bedtime; a parent cannot add a bedtime then.
	AllowedHours          bool `json:"allowedHours"`
	ContentGuideAvailable bool `json:"contentGuideAvailable"`
}

func parentPolicyOf(kid *core.User, p safety.Policy) parentPolicyReply {
	out := parentPolicyReply{
		ID:   kid.ID,
		Name: viewerDisplayName(kid),
		Policy: parentPolicy{
			DailyMinutesSchoolDay: p.DailyMinutesSchoolDay,
			DailyMinutesWeekend:   p.DailyMinutesWeekend,
			Weekend:               p.Weekend,
			EpisodesInARow:        p.EpisodesInARow,
			StopAtBedtime:         p.StopAtBedtime,
			LimitWarnings:         slices.Clone(p.LimitWarnings),
			LimitWarningsOff:      p.LimitWarningsOff,
			BedtimeStopMessage:    p.BedtimeStopMessage,
			LimitStopMessage:      p.LimitStopMessage,
			PausedStopMinutes:     p.PausedStopMinutes,
			KidsAge:               safety.NormalizeKidsAge(p.KidsAge),
			MaxContentRating:      contentrating.LevelOf(kid.MaxContentRating).Key(),
			ContentGuideEnabled:   p.ContentGuideEnabled,
			ContentGuideMax:       cloneGuideMap(p.ContentGuideMax),
			ContentGuideUnknown:   p.ContentGuideUnknown,
		},
		Timezone:              p.Timezone,
		AllowedHours:          p.Bedtime == nil && len(p.AllowedHours) > 0,
		ContentGuideAvailable: false,
	}
	if out.Policy.Weekend == "" {
		out.Policy.Weekend = core.WeekendSatSun
	}
	if out.Policy.LimitWarnings == nil {
		out.Policy.LimitWarnings = []safety.LimitWarning{}
	}
	if b := p.Bedtime; b != nil {
		out.Policy.Bedtime = &parentBedtime{Time: b.Time, WeekendTime: b.WeekendTime, WakeTime: b.WakeTime, Days: slices.Clone(b.Days), Timezone: b.Timezone}
		if b.Timezone != "" {
			out.Timezone = b.Timezone
		}
	}
	return out
}

func cloneGuideMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

// kidStreams lists what kidID is watching now.
func (a *App) kidStreams(ctx context.Context, kidID int64) []myKidStream {
	out := []myKidStream{}
	if a.playback == nil {
		return out
	}
	for _, s := range (ownerPlayback{Playback: a.playback, app: a}).Sessions(ctx) {
		if s == nil || s.UserID != kidID || !core.SessionVisible(s) {
			continue
		}
		title := strings.TrimSpace(s.TitleName)
		if title == "" && s.LiveChannel != nil {
			title = strings.TrimSpace(s.LiveChannel.Name)
		}
		device := strings.TrimSpace(s.Client.DeviceName)
		if device == "" {
			device = strings.TrimSpace(s.Client.Device)
		}
		out = append(out, myKidStream{Title: title, State: string(core.PlaySessionLiveness(s)), App: strings.TrimSpace(s.Client.Product), Protocol: string(s.Client.Protocol), Device: device})
	}
	return out
}

func (m myKidsPortal) Kids(ctx context.Context, parentID int64) (any, error) {
	a := m.a
	ids, err := a.safety.KidsOf(ctx, parentID)
	if err != nil {
		return nil, err
	}
	out := []myKid{}
	for _, id := range ids {
		kid, p, err := a.parentKid(ctx, parentID, id)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		row := myKid{ID: id, Name: viewerDisplayName(kid), Age: safety.NormalizeKidsAge(p.KidsAge), Rating: contentrating.LevelOf(kid.MaxContentRating).Key(), Playing: a.kidStreams(ctx, id)}
		if watch, err := a.safety.WatchStatus(ctx, id, p, time.Now()); err == nil {
			row.Watch = &watch
		}
		out = append(out, row)
	}
	return map[string]any{"kids": out}, nil
}

func (m myKidsPortal) KidPolicy(ctx context.Context, parentID, kidID int64) (any, error) {
	kid, p, err := m.a.parentKid(ctx, parentID, kidID)
	if err != nil {
		return nil, err
	}
	return m.withGuideAvailability(ctx, parentPolicyOf(kid, p)), nil
}

func (m myKidsPortal) withGuideAvailability(ctx context.Context, reply parentPolicyReply) parentPolicyReply {
	reply.ContentGuideAvailable = m.a.contentGuidePluginAvailable(ctx)
	return reply
}

// parentEdit is a validated PUT: the fields named, and their values.
type parentEdit struct {
	fields map[string]bool
	body   parentPolicy
	// bedtimeOff is a bedtime of null.
	bedtimeOff bool
	rating     string
}

func decodeParentEdit(fields map[string]json.RawMessage) (parentEdit, error) {
	edit := parentEdit{fields: map[string]bool{}}
	for key, raw := range fields {
		var err error
		switch key {
		case "dailyMinutesSchoolDay":
			err = json.Unmarshal(raw, &edit.body.DailyMinutesSchoolDay)
		case "dailyMinutesWeekend":
			err = json.Unmarshal(raw, &edit.body.DailyMinutesWeekend)
		case "weekend":
			if err = json.Unmarshal(raw, &edit.body.Weekend); err == nil && !core.ValidWeekend(edit.body.Weekend) {
				return edit, admin.MyKidsInvalid("Choose Saturday and Sunday, or Friday and Saturday.")
			}
		case "episodesInARow":
			err = json.Unmarshal(raw, &edit.body.EpisodesInARow)
		case "bedtime":
			if string(raw) == "null" {
				edit.bedtimeOff = true
			} else {
				var b parentBedtime
				if err = json.Unmarshal(raw, &b); err == nil {
					edit.body.Bedtime = &b
				}
			}
		case "stopAtBedtime":
			err = json.Unmarshal(raw, &edit.body.StopAtBedtime)
		case "limitWarnings":
			err = json.Unmarshal(raw, &edit.body.LimitWarnings)
		case "limitWarningsOff":
			err = json.Unmarshal(raw, &edit.body.LimitWarningsOff)
		case "bedtimeStopMessage":
			err = json.Unmarshal(raw, &edit.body.BedtimeStopMessage)
		case "limitStopMessage":
			err = json.Unmarshal(raw, &edit.body.LimitStopMessage)
		case "pausedStopMinutes":
			err = json.Unmarshal(raw, &edit.body.PausedStopMinutes)
		case "kidsAge":
			if err = json.Unmarshal(raw, &edit.body.KidsAge); err == nil && !slices.Contains(safety.KidsAgeGroups, edit.body.KidsAge) {
				return edit, admin.MyKidsInvalid("Choose an age group.")
			}
		case "maxContentRating":
			if err = json.Unmarshal(raw, &edit.body.MaxContentRating); err == nil {
				// A parent chooses within the kids range only: from G and
				// TV-Y up to PG-13 and TV-14. Unrestricted is not in it.
				if !safety.KidsRatingOK(edit.body.MaxContentRating) {
					return edit, admin.MyKidsInvalid("Choose a rating from G up to PG-13.")
				}
				edit.rating = contentrating.LevelOf(edit.body.MaxContentRating).Key()
			}
		case "contentGuideEnabled":
			err = json.Unmarshal(raw, &edit.body.ContentGuideEnabled)
		case "contentGuideMax":
			err = json.Unmarshal(raw, &edit.body.ContentGuideMax)
			if err == nil {
				if len(edit.body.ContentGuideMax) > len(safety.GuideCategories) {
					return edit, admin.MyKidsInvalid("Choose valid Parents Guide categories.")
				}
				for category, level := range edit.body.ContentGuideMax {
					if !slices.Contains(safety.GuideCategories, category) || !slices.Contains(safety.GuideLevels, level) {
						return edit, admin.MyKidsInvalid("Choose a valid Parents Guide severity for each category.")
					}
				}
			}
		case "contentGuideUnknown":
			err = json.Unmarshal(raw, &edit.body.ContentGuideUnknown)
			if err == nil && edit.body.ContentGuideUnknown != safety.GuideUnknownAllow && edit.body.ContentGuideUnknown != safety.GuideUnknownBlock {
				return edit, admin.MyKidsInvalid("Choose whether to allow or block titles without a cached guide.")
			}
		default:
			return edit, admin.MyKidsInvalid(fmt.Sprintf("Only the server owner can change %q.", key))
		}
		if err != nil {
			return edit, admin.MyKidsInvalid(fmt.Sprintf("%q has the wrong kind of value.", key))
		}
		edit.fields[key] = true
	}
	return edit, nil
}

// apply merges the edit into p. Fields it does not name stay as they are.
func (e parentEdit) apply(p *safety.Policy) error {
	if e.fields["dailyMinutesSchoolDay"] {
		p.DailyMinutesSchoolDay = e.body.DailyMinutesSchoolDay
	}
	if e.fields["dailyMinutesWeekend"] {
		p.DailyMinutesWeekend = e.body.DailyMinutesWeekend
	}
	if e.fields["weekend"] {
		p.Weekend = e.body.Weekend
	}
	if e.fields["episodesInARow"] {
		p.EpisodesInARow = e.body.EpisodesInARow
	}
	if e.fields["bedtime"] {
		if e.bedtimeOff {
			p.Bedtime = nil
		} else {
			if p.Bedtime == nil && len(p.AllowedHours) > 0 {
				// A bedtime replaces allowed hours, which are the owner's.
				return admin.MyKidsInvalid("The server owner set allowed hours for this kid. Ask them to change it.")
			}
			zone := p.Timezone
			if p.Bedtime != nil && p.Bedtime.Timezone != "" {
				zone = p.Bedtime.Timezone
			}
			b := e.body.Bedtime
			p.Bedtime = &core.Bedtime{Time: b.Time, WeekendTime: b.WeekendTime, WakeTime: b.WakeTime, Days: slices.Clone(b.Days), Timezone: zone}
		}
	}
	if e.fields["stopAtBedtime"] {
		p.StopAtBedtime = e.body.StopAtBedtime
	}
	if e.fields["limitWarnings"] {
		p.LimitWarnings = slices.Clone(e.body.LimitWarnings)
	}
	if e.fields["limitWarningsOff"] {
		p.LimitWarningsOff = e.body.LimitWarningsOff
	}
	if e.fields["bedtimeStopMessage"] {
		p.BedtimeStopMessage = e.body.BedtimeStopMessage
	}
	if e.fields["limitStopMessage"] {
		p.LimitStopMessage = e.body.LimitStopMessage
	}
	if e.fields["pausedStopMinutes"] {
		p.PausedStopMinutes = e.body.PausedStopMinutes
	}
	if e.fields["contentGuideEnabled"] {
		p.ContentGuideEnabled = e.body.ContentGuideEnabled
	}
	if e.fields["contentGuideMax"] {
		p.ContentGuideMax = cloneGuideMap(e.body.ContentGuideMax)
	}
	if e.fields["contentGuideUnknown"] {
		p.ContentGuideUnknown = e.body.ContentGuideUnknown
	}
	return nil
}

// policyEdited reports whether the edit names a field stored in the policy
// (everything but the age group and the rating).
func (e parentEdit) policyEdited() bool {
	for key := range e.fields {
		if key != "kidsAge" && key != "maxContentRating" {
			return true
		}
	}
	return false
}

func (m myKidsPortal) SaveKidPolicy(ctx context.Context, parentID, kidID int64, fields map[string]json.RawMessage) (any, error) {
	a := m.a
	kid, before, err := a.parentKid(ctx, parentID, kidID)
	if err != nil {
		return nil, err
	}
	edit, err := decodeParentEdit(fields)
	if err != nil {
		return nil, err
	}
	beforeRating := kid.MaxContentRating
	// The age group goes first, through the owner's switch: it moves the
	// values still at the old group's defaults, then the fields named here
	// apply on top.
	if edit.fields["kidsAge"] && edit.body.KidsAge != safety.NormalizeKidsAge(before.KidsAge) {
		if _, err := a.setKidsAge(ctx, kidID, edit.body.KidsAge, "", true); err != nil {
			return nil, err
		}
	}
	if edit.policyEdited() {
		if err := a.safety.Patch(ctx, kidID, func(p *safety.Policy) error {
			if !p.KidProfile {
				return core.ErrNotFound
			}
			return edit.apply(p)
		}); errors.Is(err, core.ErrNotFound) {
			return nil, err
		} else if err != nil {
			return nil, admin.MyKidsInvalid(upperFirstText(err.Error()))
		}
	}
	if edit.rating != "" {
		u, err := a.users.User(ctx, kidID)
		if err != nil || u == nil {
			return nil, core.ErrNotFound
		}
		if contentrating.LevelOf(u.MaxContentRating) != contentrating.LevelOf(edit.rating) {
			if err := a.users.SetManagedViewerMaxRating(ctx, kidID, u.MaxContentRating, edit.rating); err != nil {
				return nil, err
			}
		}
	}
	kid, err = a.users.User(ctx, kidID)
	if err != nil || kid == nil {
		return nil, core.ErrNotFound
	}
	after := a.safety.Get(kidID)
	if changed := parentChanges(before, after, beforeRating, kid.MaxContentRating); len(changed) > 0 {
		a.recordParentAction(ctx, parentID, kid, "parent.policy",
			fmt.Sprintf("changed %s's %s", viewerDisplayName(kid), joinEnglish(changed)),
			map[string]any{"kidId": kidID, "changed": changed})
	}
	return m.withGuideAvailability(ctx, parentPolicyOf(kid, after)), nil
}

// parentChanges names, in plain words, what differs between before and
// after among the settings a parent may change.
func parentChanges(before, after safety.Policy, beforeRating, afterRating string) []string {
	var out []string
	add := func(changed bool, name string) {
		if changed && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	add(before.DailyMinutesSchoolDay != after.DailyMinutesSchoolDay || before.DailyMinutesWeekend != after.DailyMinutesWeekend, "daily limit")
	add(before.Weekend != after.Weekend, "weekend")
	add(before.EpisodesInARow != after.EpisodesInARow, "episodes in a row")
	add(!reflect.DeepEqual(before.Bedtime, after.Bedtime) || before.StopAtBedtime != after.StopAtBedtime, "bedtime")
	add(!reflect.DeepEqual(before.LimitWarnings, after.LimitWarnings) || before.LimitWarningsOff != after.LimitWarningsOff, "warnings")
	add(before.BedtimeStopMessage != after.BedtimeStopMessage || before.LimitStopMessage != after.LimitStopMessage, "stop messages")
	add(before.PausedStopMinutes != after.PausedStopMinutes, "paused stop")
	add(before.ContentGuideEnabled != after.ContentGuideEnabled || !reflect.DeepEqual(before.ContentGuideMax, after.ContentGuideMax) || before.ContentGuideUnknown != after.ContentGuideUnknown, "Parents Guide limits")
	add(safety.NormalizeKidsAge(before.KidsAge) != safety.NormalizeKidsAge(after.KidsAge), "age group")
	add(contentrating.LevelOf(beforeRating) != contentrating.LevelOf(afterRating), "content rating")
	return out
}

// joinEnglish joins words as "a", "a and b" or "a, b and c".
func joinEnglish(words []string) string {
	switch len(words) {
	case 0:
		return ""
	case 1:
		return words[0]
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

func upperFirstText(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func (m myKidsPortal) KidBonus(ctx context.Context, parentID, kidID int64, minutes int) (any, error) {
	a := m.a
	kid, p, err := a.parentKid(ctx, parentID, kidID)
	if err != nil {
		return nil, err
	}
	if minutes <= 0 || minutes > maxParentBonus {
		return nil, admin.MyKidsInvalid("Add between 1 minute and 12 hours.")
	}
	watch, err := a.safety.GrantBonus(ctx, kidID, p, minutes, time.Now())
	if err != nil {
		return nil, admin.MyKidsInvalid(upperFirstText(err.Error()))
	}
	a.recordParentAction(ctx, parentID, kid, "parent.bonus",
		fmt.Sprintf("added %s of bonus time for %s", minutesText(minutes), viewerDisplayName(kid)),
		map[string]any{"kidId": kidID, "minutes": minutes})
	return watch, nil
}

// minutesText is "45 min", "1 h" or "1 h 30 min".
func minutesText(minutes int) string {
	h, m := minutes/60, minutes%60
	switch {
	case h == 0:
		return fmt.Sprintf("%d min", m)
	case m == 0:
		return fmt.Sprintf("%d h", h)
	}
	return fmt.Sprintf("%d h %d min", h, m)
}

func (m myKidsPortal) MessageKid(ctx context.Context, parentID, kidID int64, message string, stop bool) (any, error) {
	a := m.a
	kid, _, err := a.parentKid(ctx, parentID, kidID)
	if err != nil {
		return nil, err
	}
	text, valid := validStreamMessage(message)
	if !valid {
		return nil, admin.MyKidsInvalid("Write a message of 1 to 4096 characters.")
	}
	result := a.messageViewer(ctx, parentID, kidID, text, stop)
	// The audit log never keeps the message itself.
	label := fmt.Sprintf("sent %s a message", viewerDisplayName(kid))
	action := "parent.message"
	if stop {
		label = fmt.Sprintf("stopped %s's streams with a message", viewerDisplayName(kid))
		action = "parent.stop"
	}
	a.recordParentAction(ctx, parentID, kid, action, label,
		map[string]any{"kidId": kidID, "streams": result.Streams, "stopped": result.Stopped})
	return result, nil
}

// recordParentAction stores one parent change in the audit log, with the
// parent as the actor: "Sam changed Ali's bedtime". label follows the
// parent's name.
func (a *App) recordParentAction(ctx context.Context, parentID int64, kid *core.User, action, label string, details map[string]any) {
	store := a.auditLog()
	if store == nil {
		return
	}
	parent := a.auditlogViewerName(ctx, parentID)
	if parent == "" {
		parent = "A parent"
	}
	raw, _ := json.Marshal(details)
	store.Record(auditlog.Entry{
		Category: "viewer",
		Action:   action,
		Label:    parent + " " + label,
		Actor:    parent,
		ActorID:  parentID,
		Target:   viewerDisplayName(kid),
		Details:  raw,
	})
}
