package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
)

var (
	errExpansionRoute = errors.New("expansion route unavailable during paging")
	errExpansionCycle = errors.New("expansion cursor repeated")
	errExpansionJob   = errors.New("child hydration needs a continuation job")
	errExpansionLimit = errors.New("expansion job reached its item limit")
)

type expansionPosition struct {
	Cursor string
	Skip   int // Items already written when the budget ran out inside this page.
	Browse bool
	Done   bool

	// Brent's cycle detector keeps a constant-size checkpoint across runs.
	Checkpoint string
	Span       uint64
	Window     uint64
}

func (p *expansionPosition) advance(next string) error {
	p.Skip = 0
	if next == "" {
		p.Done = true
		return nil
	}
	if p.Window == 0 {
		p.Checkpoint = p.Cursor
		p.Window = 1
	}
	if next == p.Cursor || next == p.Checkpoint {
		return errExpansionCycle
	}
	p.Span++
	if p.Span == p.Window {
		p.Checkpoint = next
		p.Span = 0
		p.Window *= 2
	}
	p.Cursor = next
	return nil
}

type expansionPage struct {
	Items []core.KindItem
	Next  string
	Job   string
	Body  json.RawMessage
}

func fetchExpansionPage(ctx context.Context, call func(context.Context, plugins.Request) (plugins.Response, error), pluginID, path string, request any, fallbackOnBadRequest bool) (expansionPage, bool, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return expansionPage{}, false, err
	}
	resp, err := call(ctx, plugins.Request{
		PluginID: pluginID, Method: http.MethodPost, Path: path, Body: body,
		Headers: map[string]string{"content-type": "application/json"},
	})
	if err != nil {
		return expansionPage{}, false, err
	}
	if resp.Status == http.StatusNotFound || resp.Status == http.StatusNotImplemented || (fallbackOnBadRequest && resp.Status == http.StatusBadRequest) {
		return expansionPage{}, true, nil
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return expansionPage{}, false, fmt.Errorf("expand %s %s: status %d", pluginID, path, resp.Status)
	}
	var response core.KindExpandResponse
	if len(resp.Body) > 0 {
		if err := json.Unmarshal(resp.Body, &response); err != nil {
			return expansionPage{}, false, err
		}
	}
	next := response.EffectiveCursor()
	if _, browse := request.(core.KindBrowseRequest); browse {
		next = strings.TrimSpace(response.NextCursor)
	}
	return expansionPage{Items: response.Items, Next: next, Job: strings.TrimSpace(response.Job), Body: body}, false, nil
}

type prepareExpansionItems func(int, []core.KindItem) ([]core.KindItem, error)

func (c *KindCatalog) runManagedExpansion(ctx context.Context, run *plugins.ExpandJobRunner, rec pluginitems.KindRecord, libID core.LibraryID, path, facet, value string, req core.KindExpandRequest, parent *core.KindItem, prepare prepareExpansionItems, visible func(bool)) error {
	fetch := func(_ int, pos *expansionPosition) (expansionPage, error) {
		req.Cursor = pos.Cursor
		page, unsupported, err := fetchExpansionPage(ctx, run.Call, rec.PluginID, path, req, false)
		if unsupported && (pos.Cursor != "" || pos.Skip > 0) {
			return expansionPage{}, errExpansionRoute
		}
		return page, err
	}
	label, name := facet, req.Value
	if req.ParentID != "" {
		label, name = req.Level, req.ParentID
	}
	progress := func(count int, more bool) {
		run.SetProgress(fmt.Sprintf("%s: %s (%d items)", label, name, count))
		visible(more)
	}
	return c.runExpansionPages(ctx, rec, libID, facet, value, parent, 1, fetch, prepare, run, progress, nil)
}

func (c *KindCatalog) runExpansionPages(ctx context.Context, rec pluginitems.KindRecord, libID core.LibraryID, facet, value string, parent *core.KindItem, branches int,
	fetch func(int, *expansionPosition) (expansionPage, error), prepare prepareExpansionItems, run *plugins.ExpandJobRunner,
	progress func(int, bool), firstRound func(),
) error {
	attempt, err := c.markExpansionRunning(ctx, rec, libID, facet, value)
	if err != nil {
		return err
	}
	positions := make([]expansionPosition, branches)
	if attempt.Resume != "" {
		var saved []expansionPosition
		if err := json.Unmarshal([]byte(attempt.Resume), &saved); err == nil && len(saved) == branches {
			positions = saved
		}
	}

	began := time.Now()
	var callTime, saveTime time.Duration
	added, accepted, pages := attempt.ItemsAdded, 0, 0
	remaining := MaxKindExpandItems
	var coverage pluginitems.ExpansionChildCoverage
	if parent != nil {
		coverage.ParentRef = parent.Ref
		coverage.DeclaredChildren = parent.ChildCount
	}
	storeItems := func(branch int, items []core.KindItem, more bool) error {
		if len(items) == 0 {
			return nil
		}
		saveStart := time.Now()
		defer func() { saveTime += time.Since(saveStart) }()
		items, err := prepare(branch, items)
		if err != nil {
			return err
		}
		for start := 0; start < len(items); start += pluginitems.MaxUpsertBatch {
			end := min(start+pluginitems.MaxUpsertBatch, len(items))
			acc, count, err := c.items.UpsertPinnedItemsWithAdded(ctx, rec.PluginID, rec.KindKey, items[start:end])
			accepted += acc
			added += count
			if err != nil {
				return err
			}
		}
		if parent != nil {
			for _, item := range items {
				if item.ID == parent.ID {
					coverage.DeclaredChildren = item.ChildCount
				}
			}
		}
		remaining -= len(items)
		c.items.BumpGeneration()
		if progress != nil {
			progress(accepted, more)
		}
		return nil
	}

	fetchOne := func(branch int) error {
		pos := &positions[branch]
		callStart := time.Now()
		page, err := fetch(branch, pos)
		callTime += time.Since(callStart)
		pages++
		if err != nil {
			return err
		}
		if pos.Skip > len(page.Items) {
			return errors.New("expansion page changed while resuming")
		}
		start := pos.Skip
		end := min(start+remaining, len(page.Items))
		if err := storeItems(branch, page.Items[start:end], end < len(page.Items) || page.Next != "" || page.Job != ""); err != nil {
			return err
		}
		pos.Skip = end
		if end < len(page.Items) {
			return nil
		}
		if page.Job != "" {
			if run == nil {
				return errExpansionJob
			}
			if remaining == 0 {
				return nil
			}
			before, _ := c.items.CountKindItems(ctx, rec.PluginID, rec.KindKey)
			addedBefore := added
			saveBefore := saveTime
			callStart := time.Now()
			err := run.RunContinuation(ctx, page.Job, page.Body, func(body json.RawMessage) error {
				var step core.KindExpandResponse
				if err := json.Unmarshal(body, &step); err != nil {
					return err
				}
				count := min(len(step.Items), remaining)
				if err := storeItems(branch, step.Items[:count], true); err != nil {
					return err
				}
				if count < len(step.Items) {
					return errExpansionLimit
				}
				return nil
			})
			callTime += time.Since(callStart) - (saveTime - saveBefore)
			countCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			after, _ := c.items.CountKindItems(countCtx, rec.PluginID, rec.KindKey)
			cancel()
			added += max(0, after-before-(added-addedBefore))
			if err != nil {
				return err
			}
		}
		return pos.advance(page.Next)
	}

	// Give each branch a first page before continuing any one branch.
	pageCounts := make([]int, branches)
	for i := range positions {
		if remaining == 0 || err != nil {
			break
		}
		if !positions[i].Done {
			err = fetchOne(i)
			pageCounts[i]++
		}
	}
	if firstRound != nil && err == nil && remaining > 0 {
		for _, pos := range positions {
			if !pos.Done {
				firstRound()
				break
			}
		}
	}
	for i := range positions {
		for err == nil && remaining > 0 && !positions[i].Done && pageCounts[i] < MaxKindExpandPages {
			err = fetchOne(i)
			pageCounts[i]++
		}
	}

	state, message, resume := pluginitems.ExpansionStateDone, "", ""
	if err != nil {
		state, message = pluginitems.ExpansionStateError, err.Error()
	} else {
		for _, p := range positions {
			if !p.Done {
				state = pluginitems.ExpansionStateCapped
				break
			}
		}
	}
	if state == pluginitems.ExpansionStateCapped {
		saved, _ := json.Marshal(positions)
		resume = string(saved)
	}
	finCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if finishErr := c.items.FinishFacetExpansion(finCtx, attempt, state, added, message, resume, coverage); finishErr != nil {
		c.log.Debug("could not record expansion result", "plugin", rec.PluginID, "kind", rec.KindKey, "err", finishErr)
	}
	logMessage := "facet expansion finished"
	logger := c.log
	if parent != nil {
		logMessage = "container expansion finished"
		logger = logger.With("container", parent.ID, "level", parent.Level)
	}
	logger.Info(logMessage, "plugin", rec.PluginID, "kind", rec.KindKey, "library", libID, "facet", facet,
		"state", state, "pages", pages, "added", added, "took", time.Since(began), "plugin_time", callTime, "save_time", saveTime, "err", message)
	c.items.BumpGeneration()
	return err
}
