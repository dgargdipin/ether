package plex

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type dvrWireFixture struct {
	frontend.LiveTV
	frontend.LiveDVR
	denied    bool
	programme frontend.LiveTVProgramme
	job       frontend.LiveRecording
	rule      frontend.LiveRecordingRule
	cancelled []string
}

func (d *dvrWireFixture) LiveRecordAccess(_ context.Context, u *frontend.Viewer) error {
	if d.denied || !u.IsOwner {
		return frontend.ErrLiveRecordingNotAllowed
	}
	return nil
}

func (d *dvrWireFixture) LiveDVRDefaults(_ context.Context, _ *frontend.Viewer, _ *frontend.LiveRecordingOptions) (frontend.LiveRecordingOptions, error) {
	return frontend.LiveRecordingOptions{}, nil
}

func (d *dvrWireFixture) LiveDVRLibrary(_ context.Context, _ *frontend.Viewer, movie, _ bool) (core.LibraryID, error) {
	if movie {
		return 28, nil
	}
	return 27, nil
}

func (d *dvrWireFixture) LiveRecordings(context.Context, *frontend.Viewer, time.Time, time.Time) ([]frontend.LiveRecording, []frontend.LiveRecordingRule, error) {
	var jobs []frontend.LiveRecording
	var rules []frontend.LiveRecordingRule
	if d.job.ID != "" {
		jobs = append(jobs, d.job)
	}
	if d.rule.ID != "" {
		rules = append(rules, d.rule)
	}
	return jobs, rules, nil
}

func (d *dvrWireFixture) CreateLiveSubscription(_ context.Context, _ *frontend.Viewer, id string, series bool, opts frontend.LiveRecordingOptions) (frontend.LiveRecording, frontend.LiveRecordingRule, bool, error) {
	if id != d.programme.ID {
		return frontend.LiveRecording{}, frontend.LiveRecordingRule{}, false, frontend.ErrNotFound
	}
	if series {
		created := d.rule.ID == ""
		d.rule = frontend.LiveRecordingRule{ID: "rule", ProgrammeID: id, Title: d.programme.Item.Title, Options: opts}
		return frontend.LiveRecording{}, d.rule, created, nil
	}
	created := d.job.ID == ""
	d.job = frontend.LiveRecording{ID: "job", ProgrammeID: id, ChannelID: d.programme.ChannelID,
		Title: d.programme.Item.Title, Start: d.programme.Start, End: d.programme.End, Status: "scheduled", Programme: d.programme, Options: opts}
	return d.job, frontend.LiveRecordingRule{}, created, nil
}

func (d *dvrWireFixture) UpdateLiveSubscription(_ context.Context, _ *frontend.Viewer, _ string, _ bool, opts frontend.LiveRecordingOptions) error {
	d.rule.Options = opts
	return nil
}

func (d *dvrWireFixture) CancelLiveRecording(_ context.Context, _ *frontend.Viewer, id string) error {
	if d.job.ID != id {
		return frontend.ErrNotFound
	}
	d.cancelled = append(d.cancelled, id)
	d.job = frontend.LiveRecording{}
	return nil
}

func (d *dvrWireFixture) DeleteLiveRecordingRule(context.Context, *frontend.Viewer, string) error {
	d.rule = frontend.LiveRecordingRule{}
	return nil
}

func TestLiveDVRSubscriptionWire(t *testing.T) {
	f, service, channel := liveFixture(t)
	ctx := t.Context()
	live := service.Frontend()
	rows, err := live.GuideForChannels(ctx, &frontend.Viewer{ID: 1, IsOwner: true}, fixedNow, fixedNow.Add(time.Minute), []string{channel.ID})
	if err != nil || len(rows) == 0 {
		t.Fatalf("guide: %v %v", rows, err)
	}
	d := &dvrWireFixture{LiveTV: live, programme: rows[0]}
	f.srv.setLiveTV(d)
	headers := map[string]string{"Accept": "application/json"}
	providers := func() string { return f.request(t, http.MethodGet, "/media/providers", headers).Body.String() }
	if !strings.Contains(providers(), `"flavor":"record"`) {
		t.Fatal("recording provider feature missing")
	}
	prefs := f.request(t, http.MethodPut, "/livetv/dvrs/1/prefs?startOffsetMinutes=2", headers)
	if prefs.Code != http.StatusOK || !strings.Contains(prefs.Body.String(), `"Dvr"`) {
		t.Fatalf("DVR preference write: %d %s", prefs.Code, prefs.Body)
	}
	const path = "/media/subscriptions"
	template := path + "/template?guid=" + url.QueryEscape("ether://livetv/"+rows[0].ID)
	resp := f.request(t, http.MethodGet, template, headers)
	if resp.Code != http.StatusOK {
		t.Fatalf("template: %d %s", resp.Code, resp.Body)
	}
	fr := f.request(t, http.MethodGet, template, map[string]string{"Accept": "application/json", "X-Plex-Language": "fr"})
	if fr.Code != http.StatusOK || !strings.Contains(fr.Body.String(), "Cet épisode") {
		t.Fatalf("French template: %d %s", fr.Code, fr.Body)
	}
	templates := decodeJSON(t, resp)["SubscriptionTemplate"].([]any)
	subscriptions := templates[0].(map[string]any)["MediaSubscription"].([]any)
	if len(subscriptions) != 2 {
		t.Fatalf("expected one episode and one series template: %s", resp.Body)
	}
	for _, raw := range subscriptions {
		sub := raw.(map[string]any)
		kind := int(sub["type"].(float64))
		if sub["targetLibrarySectionID"] != float64(27) || sub["targetSectionLocationID"] != float64(27) ||
			sub["librarySectionTitle"] != "Recorded TV" || sub["Setting"] == nil {
			t.Fatalf("template fields: %s", resp.Body)
		}
		if kind == dvrSeries {
			if sub["Directory"] == nil || sub["Video"] != nil {
				t.Fatalf("series template should carry Directory (not Video): %s", resp.Body)
			}
			for _, sRaw := range sub["Setting"].([]any) {
				st := sRaw.(map[string]any)
				switch st["id"] {
				case "onlyNewAirings":
					if st["type"] != "int" || st["value"] != "0" {
						t.Fatalf("onlyNewAirings setting = %v", st)
					}
				case "startTimeslot":
					enum, _ := st["enumValues"].(string)
					if !strings.Contains(enum, "%3A") {
						t.Fatalf("startTimeslot enumValues missing %%3A encoding: %q", enum)
					}
				case "lineupChannel":
					enum, _ := st["enumValues"].(string)
					if !strings.Contains(enum, channel.ID+":7 Owner channel") {
						t.Fatalf("lineupChannel missing readable label: %q", enum)
					}
				}
			}
		} else if sub["Video"] == nil || sub["Directory"] != nil {
			t.Fatalf("episode template should carry Video (not Directory): %s", resp.Body)
		}
		create := path + "?targetLibrarySectionID=27&type=" + strconv.Itoa(kind) + "&" + sub["parameters"].(string)
		first := f.request(t, http.MethodPost, create, headers)
		retry := f.request(t, http.MethodPost, create, headers)
		if first.Code != http.StatusOK || retry.Code != http.StatusConflict {
			t.Fatalf("create/retry: %d %s / %d", first.Code, first.Body, retry.Code)
		}
	}
	rulePath := path + "/" + dvrSubscriptionKey("rule")
	updated := f.request(t, http.MethodPut, rulePath+"?prefs[onlyNewAirings]=1&prefs[autoDeletionItemPolicyUnwatchedLibrary]=3&prefs[lineupChannel]="+channel.ID, headers)
	if updated.Code != http.StatusOK || d.rule.Options.NewOnly == nil || !*d.rule.Options.NewOnly || *d.rule.Options.KeepLatest != 3 || d.rule.Options.ChannelID == nil || *d.rule.Options.ChannelID != channel.ID {
		t.Fatalf("update: %d %s", updated.Code, updated.Body)
	}
	// Explicit empty prefs[lineupChannel]= clears channel restriction back to Any.
	cleared := f.request(t, http.MethodPut, rulePath+"?prefs[lineupChannel]=", headers)
	if cleared.Code != http.StatusOK || d.rule.Options.ChannelID == nil || *d.rule.Options.ChannelID != "" {
		t.Fatalf("clear channel: %d %+v", cleared.Code, d.rule.Options.ChannelID)
	}
	// Invalid startTimeslot between 1440 and 1e9 is rejected with 400.
	if badSlot := f.request(t, http.MethodPut, rulePath+"?prefs[startTimeslot]=2000", headers); badSlot.Code != http.StatusBadRequest {
		t.Fatalf("invalid startTimeslot: %d", badSlot.Code)
	}
	list := f.request(t, http.MethodGet, path+"?includeGrabs=1", headers)
	if list.Code != http.StatusOK {
		t.Fatalf("list: %d %s", list.Code, list.Body)
	}
	subs := decodeJSON(t, list)["MediaSubscription"].([]any)
	if len(subs) != 2 || !strings.Contains(list.Body.String(), `"MediaGrabOperation"`) {
		t.Fatalf("list with includeGrabs: %s", list.Body)
	}
	for _, accept := range []string{"application/json", "application/xml"} {
		scheduled := f.request(t, http.MethodGet, path+"/scheduled", map[string]string{"Accept": accept})
		if scheduled.Code != http.StatusOK || !strings.Contains(scheduled.Body.String(), "MediaGrabOperation") ||
			!strings.Contains(scheduled.Body.String(), "beginsAt") || !strings.Contains(scheduled.Body.String(), "scheduled") ||
			!strings.Contains(scheduled.Body.String(), dvrGrabberIdentifier) {
			t.Fatalf("%s schedule: %d %s", accept, scheduled.Code, scheduled.Body)
		}
	}
	opPath := "/media/grabbers/operations/dvr-job"
	if op := f.request(t, http.MethodGet, opPath, headers); op.Code != http.StatusOK || !strings.Contains(op.Body.String(), `"id":"dvr-job"`) {
		t.Fatalf("grab operation get: %d %s", op.Code, op.Body)
	}
	d.denied = true
	if strings.Contains(providers(), `"flavor":"record"`) {
		t.Fatal("recording provider feature exposed without permission")
	}
	if deniedList := f.request(t, http.MethodGet, path, headers); deniedList.Code != http.StatusOK ||
		strings.Contains(deniedList.Body.String(), dvrSubscriptionKey("rule")) {
		t.Fatalf("shared rolling-subscription endpoint exposed a recording: %d %s", deniedList.Code, deniedList.Body)
	}
	for _, route := range []struct{ method, target string }{
		{http.MethodGet, template}, {http.MethodGet, path + "/scheduled"},
		{http.MethodPost, path}, {http.MethodGet, rulePath}, {http.MethodPut, rulePath},
		{http.MethodDelete, rulePath}, {http.MethodPost, path + "/process"},
		{http.MethodGet, opPath}, {http.MethodDelete, opPath},
		{http.MethodGet, "/livetv/dvrs/1/prefs"}, {http.MethodPut, "/livetv/dvrs/1/prefs"},
	} {
		if denied := f.request(t, route.method, route.target, headers); denied.Code != http.StatusForbidden {
			t.Errorf("%s %s without recording access: %d %s", route.method, route.target, denied.Code, denied.Body)
		}
	}
	d.denied = false
	if delOp := f.request(t, http.MethodDelete, opPath, headers); delOp.Code != http.StatusOK || d.job.ID != "" {
		t.Fatalf("grab operation delete: %d %s", delOp.Code, delOp.Body)
	}
	if deleted := f.request(t, http.MethodDelete, rulePath, headers); deleted.Code != http.StatusOK || d.rule.ID != "" {
		t.Fatalf("delete: %d %s", deleted.Code, deleted.Body)
	}
}

type countingGuideLiveTV struct {
	frontend.LiveTV
	programme  frontend.LiveTVProgramme
	guideCalls int
}

func (c *countingGuideLiveTV) GuideForChannels(_ context.Context, _ *frontend.Viewer, from, until time.Time, channelIDs []string) ([]frontend.LiveTVProgramme, error) {
	c.guideCalls++
	if len(channelIDs) > 0 && channelIDs[0] != c.programme.ChannelID {
		return nil, nil
	}
	if c.programme.End.After(from) && c.programme.Start.Before(until) {
		return []frontend.LiveTVProgramme{c.programme}, nil
	}
	return nil, nil
}

func TestLiveDVRMovieAndGUIDHints(t *testing.T) {
	f, service, channel := liveFixture(t)
	start := fixedNow.Add(30 * time.Minute)
	movieProg := frontend.LiveTVProgramme{
		ID:        channel.ID + "-" + strconv.FormatInt(start.UnixMilli(), 10),
		ChannelID: channel.ID,
		Start:     start,
		End:       start.Add(2 * time.Hour),
		Item: frontend.LiveTVItem{
			Title:  "Noir Classic",
			GUID:   "plex://movie/noir-classic-1944",
			Genres: []string{"Film"},
		},
	}
	counting := &countingGuideLiveTV{LiveTV: service.Frontend(), programme: movieProg}
	d := &dvrWireFixture{LiveTV: counting, programme: movieProg}
	f.srv.setLiveTV(d)
	// Populate the GUID hint cache just as a prior guide response does.
	f.srv.liveGUIDHints.note(movieProg)

	headers := map[string]string{"Accept": "application/json"}
	tpl := f.request(t, http.MethodGet, "/media/subscriptions/template?guid="+url.QueryEscape(movieProg.Item.GUID), headers)
	if tpl.Code != http.StatusOK {
		t.Fatalf("movie template: %d %s", tpl.Code, tpl.Body)
	}
	if counting.guideCalls != 1 {
		t.Fatalf("expected single targeted lookup via liveGUIDHints, got %d guide scans", counting.guideCalls)
	}
	templates := decodeJSON(t, tpl)["SubscriptionTemplate"].([]any)
	subs := templates[0].(map[string]any)["MediaSubscription"].([]any)
	if len(subs) != 1 {
		t.Fatalf("expected single movie template, got %s", tpl.Body)
	}
	sub := subs[0].(map[string]any)
	if int(sub["type"].(float64)) != dvrMovie || sub["targetLibrarySectionID"] != float64(28) ||
		sub["librarySectionTitle"] != "Recorded Movies" || sub["Video"] == nil || sub["Directory"] != nil {
		t.Fatalf("movie template fields: %s", tpl.Body)
	}
	// Series creation for a movie must be rejected with 400.
	badSeries := "/media/subscriptions?targetLibrarySectionID=28&type=2&" + sub["parameters"].(string)
	if resp := f.request(t, http.MethodPost, badSeries, headers); resp.Code != http.StatusBadRequest {
		t.Fatalf("series for movie: %d %s", resp.Code, resp.Body)
	}
	// Movie creation (type=1) succeeds and targets section 28.
	create := "/media/subscriptions?targetLibrarySectionID=28&type=1&" + sub["parameters"].(string)
	if resp := f.request(t, http.MethodPost, create, headers); resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), `"type":1`) {
		t.Fatalf("movie create: %d %s", resp.Code, resp.Body)
	}
}
