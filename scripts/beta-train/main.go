// beta-train cuts and publishes a beta from a commit verified by CI and Play.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	betaRef        = "refs/remotes/origin/beta"
	fragmentsPath  = "release-notes/unreleased.md"
	fragmentHeader = "# Unreleased"
	tagMarker      = "Ether beta train release notes"
	trailer        = "Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>"
)

var (
	commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)
	versionRE = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-beta\.([1-9][0-9]*))?$`)
)

type train struct {
	ctx  context.Context
	dir  string
	repo string
	dry  bool
}

type playResult struct {
	SHA        string    `json:"sha"`
	Version    string    `json:"version"`
	Passed     bool      `json:"passed"`
	FinishedAt time.Time `json:"finishedAt"`
}

type tag struct {
	name   string
	number [3]int
	beta   int
}

func main() {
	gatePath := flag.String("play-gate", "", "JSON result from the Play gate (required)")
	repo := flag.String("repo", "braedonsaunders/ether", "GitHub repository for origin")
	dry := flag.Bool("dry-run", false, "show decisions without pushing or approving anything")
	timeout := flag.Duration("timeout", 4*time.Hour, "maximum time for a train run")
	flag.Parse()
	if *gatePath == "" || *timeout <= 0 || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	t := train{ctx: ctx, repo: *repo, dry: *dry}
	if err := t.run(*gatePath); err != nil {
		fmt.Fprintln(os.Stderr, "beta-train:", err)
		os.Exit(1)
	}
}

func (t train) command(input, name string, args ...string) (string, error) {
	out, err := t.commandOutput(input, name, args...)
	return strings.TrimSpace(out), err
}

func (t train) commandOutput(input, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(t.ctx, name, args...)
	cmd.Dir = t.dir
	cmd.Stdin = strings.NewReader(input)
	b, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", name, args[0], err, strings.TrimSpace(string(b)))
	}
	return string(b), nil
}

func (t train) git(args ...string) (string, error) { return t.command("", "git", args...) }
func (t train) explain(format string, args ...any) {
	if t.dry {
		fmt.Printf(format+"\n", args...)
	}
}

func (t train) run(gatePath string) error {
	origin, err := t.git("remote", "get-url", "origin")
	if err != nil {
		return err
	}
	// Keep the caller's checkout and refs untouched, including on dry runs.
	dir, err := os.MkdirTemp("", "ether-beta-train-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	t.dir = dir
	if _, err := t.git("init", "-q"); err != nil {
		return err
	}
	if _, err := t.git("remote", "add", "origin", origin); err != nil {
		return err
	}
	if _, err := t.git("fetch", "--quiet", "--tags", "origin", "refs/heads/beta:"+betaRef); err != nil {
		return err
	}
	head, err := t.git("rev-parse", betaRef)
	if err != nil {
		return err
	}
	t.explain("origin/beta is %s.", head)

	beta, stable, err := t.lastTags()
	if err != nil {
		return err
	}
	t.explain("Latest beta tag: %s. Latest stable tag: %s.", displayTag(beta), displayTag(stable))
	if beta.name != "" {
		handled, err := t.resume(beta)
		if handled || err != nil {
			return err
		}
	}

	play, err := readPlayResult(gatePath)
	if err != nil {
		return err
	}
	t.explain("Play gate: passed=%t, commit=%s, version=%s, finished=%s.",
		play.Passed, play.SHA, play.Version, play.FinishedAt.Format(time.RFC3339))
	if !play.Passed {
		t.explain("No candidate: Play did not pass.")
		return nil
	}
	var base string
	if beta.name != "" {
		base, err = t.git("rev-parse", "refs/tags/"+beta.name+"^{commit}")
	} else if stable.name != "" {
		base, err = t.git("merge-base", head, "refs/tags/"+stable.name+"^{commit}")
	}
	if err != nil {
		return err
	}
	candidate, err := t.candidate(head, base, play.SHA)
	if err != nil || candidate == "" {
		return err
	}
	version, err := t.git("show", head+":release-notes/beta-version")
	if err != nil {
		return err
	}
	next, err := nextTag(version, beta, stable)
	if err != nil {
		return err
	}
	t.explain("Next tag is %s on %s. Checking the certification matrix at that commit.", next, candidate)
	if _, err := t.git("checkout", "--quiet", "--detach", candidate); err != nil {
		return err
	}
	if _, err := t.command("", "go", "run", "./scripts/certification-gate", "-tag", next); err != nil {
		return err
	}
	t.explain("Certification passed for %s.", next)
	return t.cut(head, base, candidate, next)
}

func readPlayResult(path string) (playResult, error) {
	var result playResult
	data, err := os.ReadFile(path)
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return result, fmt.Errorf("read Play gate result: %w", err)
	}
	if !commitSHA.MatchString(result.SHA) || result.Version == "" || result.FinishedAt.IsZero() {
		return result, errors.New("Play gate result needs a full commit SHA, version and finishedAt")
	}
	return result, nil
}

func parseTag(name string) (tag, bool) {
	match := versionRE.FindStringSubmatch(name)
	if match == nil {
		return tag{}, false
	}
	v := tag{name: name}
	for i, part := range match[1:4] {
		n, err := strconv.Atoi(part)
		if err != nil {
			return tag{}, false
		}
		v.number[i] = n
	}
	if match[4] != "" {
		n, err := strconv.Atoi(match[4])
		if err != nil {
			return tag{}, false
		}
		v.beta = n
	}
	return v, true
}

func displayTag(v tag) string {
	if v.name == "" {
		return "none"
	}
	return v.name
}

func (t train) lastTags() (beta, stable tag, err error) {
	raw, err := t.git("tag", "--list", "v*")
	if err != nil {
		return beta, stable, err
	}
	for name := range strings.Lines(raw) {
		v, ok := parseTag(strings.TrimSpace(name))
		if !ok {
			continue
		}
		if v.beta == 0 {
			if stable.name == "" || slices.Compare(v.number[:], stable.number[:]) > 0 {
				stable = v
			}
			continue
		}
		order := slices.Compare(v.number[:], beta.number[:])
		if beta.name == "" || order > 0 || (order == 0 && v.beta > beta.beta) {
			beta = v
		}
	}
	return beta, stable, nil
}

func nextTag(version string, beta, stable tag) (string, error) {
	target, ok := parseTag(version)
	if !ok || target.beta != 0 || target.number[2] != 0 {
		return "", fmt.Errorf("release-notes/beta-version must contain vX.Y.0, got %q", version)
	}
	if stable.name != "" && slices.Compare(target.number[:2], stable.number[:2]) <= 0 {
		target.number = [3]int{stable.number[0], stable.number[1] + 1, 0}
	}
	// Continue a newer series if the version file has not caught up yet.
	if beta.name != "" && slices.Compare(target.number[:2], beta.number[:2]) < 0 {
		target.number = [3]int{beta.number[0], beta.number[1], 0}
	}
	n := 1
	if target.number == beta.number {
		n = beta.beta + 1
	}
	return fmt.Sprintf("v%d.%d.0-beta.%d", target.number[0], target.number[1], n), nil
}
