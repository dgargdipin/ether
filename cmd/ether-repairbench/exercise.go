package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/stream"
)

type exerciseResult struct {
	Sample          string       `json:"sample"`
	Scenario        string       `json:"scenario"`
	Cache           string       `json:"cache"`
	Outcome         string       `json:"outcome"`
	Verified        bool         `json:"verified"`
	TargetBytes     int          `json:"targetBytes"`
	Seconds         float64      `json:"seconds"`
	DownloadedBytes int64        `json:"downloadedBytes"`
	Calls           int64        `json:"calls"`
	MetadataBytes   int64        `json:"metadataBytes"`
	TargetReadBytes int64        `json:"targetReadBytes"`
	WarmSeconds     float64      `json:"warmSeconds"`
	WarmBytes       int64        `json:"warmBytes"`
	Engine          stream.Stats `json:"engine"`
}

func exercise(ctx context.Context, dir string, fetch core.ArticleFetcher, budget int64, sampleNo int) error {
	names, err := filepath.Glob(filepath.Join(dir, "sample-*.nzb"))
	if err != nil {
		return err
	}
	sort.Strings(names)
	if sampleNo > 0 {
		names = []string{filepath.Join(dir, fmt.Sprintf("sample-%03d.nzb", sampleNo))}
	}
	out, err := os.OpenFile(filepath.Join(dir, "exercise.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ledger := &byteBudget{limit: budget}
	encoder := json.NewEncoder(out)
	eligible := 0
	for _, path := range names {
		ok, err := exerciseSample(ctx, path, fetch, ledger, log, encoder)
		if err != nil {
			return err
		}
		if ok {
			eligible++
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if eligible == 0 {
		return errors.New("no eligible samples")
	}
	return nil
}

func exerciseSample(ctx context.Context, path string, fetch core.ArticleFetcher, ledger *byteBudget, log *slog.Logger, out *json.Encoder) (bool, error) {
	r := exerciseResult{Sample: filepath.Base(path), Scenario: "natural", Cache: "cold"}
	if r.Outcome = experimentFailure(ctx, nil, false); r.Outcome != "" {
		return false, out.Encode(r)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		r.Outcome = "sample-unreadable"
		return false, out.Encode(r)
	}
	doc, err := nzb.Parse(body)
	if err != nil {
		r.Outcome = "invalid-sample"
		return false, out.Encode(r)
	}
	var file *nzb.File
	for _, f := range doc.Files {
		if f.Info.Kind.IsPayload() && (file == nil || f.Bytes() > file.Bytes()) {
			file = f
		}
	}
	if file == nil {
		r.Outcome = "no-payload"
		return false, out.Encode(r)
	}
	if len(file.Segments) < 8 {
		r.Outcome = "too-few-articles"
		return false, out.Encode(r)
	}

	a := file.Segments[len(file.Segments)/2]
	baseCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	reference := newBudgetFetcher(fetch, ledger, ledger.limit, doc)
	want, header, err := reference.BodyPart(baseCtx, a.MessageID, file.Groups, core.PriorityPrefetch)
	r.Outcome = experimentFailure(baseCtx, err, reference.exhausted.Load())
	cancel()
	r.DownloadedBytes = reference.bytes.Load()
	r.Calls = reference.calls.Load()
	if r.Outcome != "" {
		return true, out.Encode(r)
	}
	if err != nil || len(want) == 0 || header.Begin < 1 {
		r.Outcome = "reference-article-unavailable"
		return true, out.Encode(r)
	}
	r.Outcome = "reference-ready"
	r.TargetBytes = len(want)
	if err := out.Encode(r); err != nil {
		return true, err
	}
	for _, variant := range []string{"selective", "whole", "summary"} {
		r := exerciseResult{Sample: r.Sample, Scenario: "injected-single-article-" + variant, Cache: "cold", TargetBytes: len(want)}
		if r.Outcome = experimentFailure(ctx, nil, ledger.remaining() <= 0); r.Outcome == "" {
			runExerciseVariant(ctx, fetch, ledger, log, doc, body, file, a.MessageID, header.Begin-1, want, variant, &r)
		}
		if err := out.Encode(r); err != nil {
			return true, err
		}
		fmt.Printf("exercise %s %s %s verified=%v seconds=%.3f bytes=%d summarySaved=%d\n", r.Sample, variant, r.Outcome, r.Verified, r.Seconds, r.DownloadedBytes, r.Engine.RepairSummaryBytes)
	}
	return true, nil
}

func runExerciseVariant(ctx context.Context, fetch core.ArticleFetcher, ledger *byteBudget, log *slog.Logger, doc *nzb.NZB, body []byte, file *nzb.File, deniedID string, target int64, want []byte, variant string, r *exerciseResult) {
	remaining := ledger.remaining()
	budget := min(remaining, 4<<30)
	ff := newBudgetFetcher(fetch, ledger, ledger.limit-remaining+budget, doc)
	ff.deny = map[string]bool{deniedID: true}
	cfg := config.Repair{Enabled: true, WholeSlices: variant == "whole", AheadWait: config.Duration(3 * time.Minute), MaxDownloadBytes: budget}
	if variant == "summary" {
		cfg.SummaryRows = 8
	}
	eng := stream.New(ff, nil, stream.Options{Repair: cfg, HotBufferBytes: 8 << 20, ReadParallel: 4, Retries: -1}, log)
	runCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	err := eng.InitRepair(runCtx, "experiment", body)
	r.MetadataBytes = ff.bytes.Load()
	start := time.Now()
	var warmErr error
	if err == nil && variant == "summary" {
		warmErr = warmPrefix(runCtx, eng, body, file.Index, min(target, 32<<20))
	}
	r.WarmSeconds = time.Since(start).Seconds()
	r.WarmBytes = ff.bytes.Load() - r.MetadataBytes
	if err == nil && warmErr == nil {
		start = time.Now()
		dst := make([]byte, len(want))
		var n int
		n, err = eng.ReadPostedFile(runCtx, "experiment", body, file.Index, target, dst)
		r.Verified = err == nil && n == len(dst) && bytes.Equal(dst, want)
		r.Seconds = time.Since(start).Seconds()
	}
	eng.Close()
	r.Engine = eng.Stats()
	r.DownloadedBytes = ff.bytes.Load()
	r.TargetReadBytes = r.DownloadedBytes - r.WarmBytes - r.MetadataBytes
	r.Calls = ff.calls.Load()
	switch outcome := experimentFailure(runCtx, errors.Join(err, warmErr), ff.exhausted.Load()); {
	case r.Verified:
		r.Outcome = "repaired"
	case outcome != "":
		r.Outcome = outcome
	case warmErr != nil:
		r.Outcome = "warm-up-failed"
	case err != nil && r.Engine.RepairAttempts == 0:
		r.Outcome = "metadata-unavailable"
	default:
		r.Outcome = "failed"
	}
}

func warmPrefix(ctx context.Context, eng *stream.Engine, body []byte, fileIndex int, end int64) error {
	buf := make([]byte, min(end, 1<<20))
	for off := int64(0); off < end; {
		n, err := eng.ReadPostedFile(ctx, "experiment", body, fileIndex, off, buf[:min(int64(len(buf)), end-off)])
		off += int64(n)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}
