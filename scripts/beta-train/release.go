package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/updater"
)

const notesCommitPrefix = "Write release notes for "
const notesCommitPattern = "^" + notesCommitPrefix + `v[0-9]+\.[0-9]+\.0-beta\.[0-9]+$`

type workflowRun struct {
	ID         int64  `json:"databaseId"`
	SHA        string `json:"headSha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	URL        string `json:"url"`
}

func (t train) runs(workflow, branch string, options ...string) ([]workflowRun, error) {
	args := []string{"run", "list", "--repo", t.repo, "--workflow", workflow, "--branch", branch,
		"--event", "push", "--json", "databaseId,headSha,status,conclusion,url"}
	raw, err := t.command("", "gh", append(args, options...)...)
	if err != nil {
		return nil, err
	}
	var runs []workflowRun
	err = json.Unmarshal([]byte(raw), &runs)
	return runs, err
}

func (t train) isAncestor(ancestor, descendant string) (bool, error) {
	cmd := exec.CommandContext(t.ctx, "git", "merge-base", "--is-ancestor", ancestor, descendant)
	cmd.Dir = t.dir
	out, err := cmd.CombinedOutput()
	if err == nil {
		return true, nil
	}
	if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("check ancestry of %s and %s: %w: %s", ancestor, descendant, err, out)
}

func (t train) candidate(head, base, play string) (string, error) {
	if _, err := t.git("cat-file", "-e", play+"^{commit}"); err != nil {
		// Play can certify a descendant before it is merged into beta.
		if _, err := t.git("fetch", "--quiet", "--no-tags", "origin", play); err != nil {
			return "", fmt.Errorf("fetch the Play gate commit %s: %w", play, err)
		}
	}
	if base != "" {
		onBranch, err := t.isAncestor(base, head)
		if err != nil {
			return "", err
		}
		if !onBranch {
			return "", fmt.Errorf("origin/beta does not contain last beta %s", base)
		}
	}
	runs, err := t.runs("ci.yml", "beta", "--status", "success", "--limit", "1000")
	if err != nil {
		return "", err
	}
	t.explain("Found %d successful beta push CI runs.", len(runs))
	green := make(map[string]int64, len(runs))
	for _, run := range runs {
		green[run.SHA] = run.ID
	}
	history := head
	if base != "" {
		history = base + ".." + head
	}
	commits, err := t.git("rev-list", "--topo-order", history)
	if err != nil {
		return "", err
	}
	for _, sha := range strings.Fields(commits) {
		if green[sha] == 0 {
			continue
		}
		passed, err := t.isAncestor(sha, play)
		if err != nil {
			return "", err
		}
		if !passed {
			t.explain("Skipping %s: Play has not passed on a descendant.", sha)
			continue
		}
		// The tagged workflow must know how to read train-generated notes.
		if _, err := t.git("cat-file", "-e", sha+":scripts/beta-train-notes.sh"); err != nil {
			t.explain("Skipping %s: it predates the beta release workflow.", sha)
			continue
		}
		if base != "" {
			changes, err := t.git("log", "-1", "--format=%H", "--invert-grep",
				"--extended-regexp", "--grep="+notesCommitPattern, base+".."+sha)
			if err != nil {
				return "", err
			}
			if changes == "" {
				t.explain("No release changes since the last tag at %s.", base)
				return "", nil
			}
		}
		t.explain("Candidate %s passed push CI (run %d) and is covered by Play.", sha, green[sha])
		return sha, nil
	}
	t.explain("No new commit has both a green push CI run and a Play pass.")
	return "", nil
}

func (t train) fragments(commit string) (string, error) {
	text, err := t.git("show", commit+":"+fragmentsPath)
	if err != nil {
		return "", err
	}
	heading, body, _ := strings.Cut(text, "\n")
	if heading != fragmentHeader {
		return "", fmt.Errorf("%s must start with %s", fragmentsPath, fragmentHeader)
	}
	return strings.TrimSpace(body), nil
}

// remainingFragments carries the section heading forward when the cut falls
// between two bullets under the same heading.
func remainingFragments(covered, current string) string {
	remaining := strings.TrimSpace(strings.TrimPrefix(current, covered))
	if remaining == "" || strings.HasPrefix(remaining, "## ") {
		return remaining
	}
	lines := strings.Split(covered, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "## ") {
			return lines[i] + "\n\n" + remaining
		}
	}
	return remaining
}

func draftAppendix(draft, fragments string) string {
	if fragments == "" {
		return ""
	}
	// Keep fragment groups nested under the final section in the draft.
	lines := strings.Split(fragments, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "## ") {
			lines[i] = "#" + line
		}
	}
	separator := "\n\n"
	if strings.HasSuffix(draft, "\n\n") {
		separator = ""
	} else if strings.HasSuffix(draft, "\n") {
		separator = "\n"
	}
	return separator + "## Also in this beta\n\n" + strings.Join(lines, "\n") + "\n"
}

func (t train) cut(head, base, candidate, name string) error {
	fragments, err := t.fragments(candidate)
	if err != nil {
		return err
	}
	current, err := t.fragments(head)
	if err != nil {
		return err
	}
	if fragments != "" && current != fragments && !strings.HasPrefix(current, fragments+"\n") {
		// A coordinator can edit existing bullets. Wait for Play and CI on
		// the edited text so the train can clear the correct entries.
		return fmt.Errorf("%s changed after the candidate; wait for CI and Play to cover the edits", fragmentsPath)
	}
	remaining := remainingFragments(fragments, current)
	reset := fragmentHeader + "\n"
	if remaining != "" {
		reset += "\n" + remaining + "\n"
	}
	notesPath := "release-notes/" + name + ".md"
	existing, err := t.git("ls-tree", "--name-only", head, "--", notesPath)
	if err != nil {
		return err
	}
	if fragments == "" {
		span := candidate
		if base != "" {
			span = base + ".." + candidate
		}
		subjects, err := t.git("log", "--first-parent", "--merges", "-10", "--format=- %s", span)
		if err != nil {
			return err
		}
		if subjects == "" {
			subjects, err = t.git("log", "--first-parent", "-10", "--format=- %s",
				"--invert-grep", "--extended-regexp", "--grep="+notesCommitPattern, span)
			if err != nil {
				return err
			}
		}
		fragments = subjects
		t.explain("No fragments for the candidate. Using recent commit subjects.")
	}
	notes := "# Ether " + name + "\n\n" + fragments + "\n"
	var appendix string
	if existing != "" {
		draft, err := t.commandOutput("", "git", "show", head+":"+notesPath)
		if err != nil {
			return err
		}
		appendix = draftAppendix(draft, fragments)
		notes = draft + appendix
		t.explain("Would append to the existing draft %s.", notesPath)
	} else {
		t.explain("Would create %s.", notesPath)
	}
	if len(notes) > updater.MaxReleaseNotesBytes {
		return fmt.Errorf("%s is %d bytes (limit %d); trim the beta notes before tagging", notesPath, len(notes), updater.MaxReleaseNotesBytes)
	}
	t.explain("Would leave uncovered fragments in %s and commit the notes on beta.", fragmentsPath)
	t.explain("Would atomically push that notes commit and the annotated tag on %s.", candidate)
	t.explain("Would wait for release.yml to request approval for release-publish, approve it, and verify publication.")
	if t.dry {
		fmt.Printf("\n%s\nRemaining in %s:\n\n%s", notes, fragmentsPath, reset)
		return nil
	}

	if _, err := t.git("checkout", "--quiet", "--detach", head); err != nil {
		return err
	}
	path := filepath.Join(t.dir, notesPath)
	if existing != "" {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			return err
		}
		_, writeErr := f.WriteString(appendix)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return err
		}
	} else if err := os.WriteFile(path, []byte(notes), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(t.dir, fragmentsPath), []byte(reset), 0o644); err != nil {
		return err
	}
	if _, err := t.git("add", "--", notesPath, fragmentsPath); err != nil {
		return err
	}
	if _, err := t.git("commit", "-m", notesCommitPrefix+name, "-m", trailer); err != nil {
		return err
	}
	if _, err := t.command(tagMarker+"\n\n"+notes, "git", "tag", "--annotate", "--cleanup=verbatim",
		"--file=-", name, candidate); err != nil {
		return err
	}
	if _, err := t.git("push", "--quiet", "--atomic", "origin", "HEAD:refs/heads/beta", "refs/tags/"+name); err != nil {
		return err
	}
	return t.publish(name, candidate)
}

func (t train) resume(v tag) (bool, error) {
	message, err := t.git("for-each-ref", "--format=%(contents:subject)", "refs/tags/"+v.name)
	if err != nil || message != tagMarker {
		return false, err
	}
	sha, err := t.git("rev-parse", "refs/tags/"+v.name+"^{commit}")
	if err != nil {
		return false, err
	}
	run, err := t.releaseRun(v.name, sha)
	if err != nil {
		return false, err
	}
	if run.Status == "completed" && run.Conclusion == "success" {
		t.explain("Previous train release %s finished successfully.", v.name)
		return false, nil
	}
	t.explain("Would resume publication of train tag %s on %s.", v.name, sha)
	if t.dry {
		return true, nil
	}
	return true, t.publish(v.name, sha)
}

func (t train) releaseRun(name, candidate string) (workflowRun, error) {
	runs, err := t.runs("release.yml", name, "--commit", candidate, "--limit", "1")
	if err != nil || len(runs) == 0 {
		return workflowRun{}, err
	}
	return runs[0], nil
}

type pendingDeployment struct {
	Environment struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"environment"`
	CanApprove bool `json:"current_user_can_approve"`
}

func (t train) publish(name, candidate string) error {
	approved := false
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		run, err := t.releaseRun(name, candidate)
		if err != nil {
			return err
		}
		switch {
		case run.Status == "completed":
			if run.Conclusion != "success" {
				return fmt.Errorf("%s release finished with %s: %s", name, run.Conclusion, run.URL)
			}
			fmt.Printf("Published %s\nCommit %s\nRelease workflow %s\n", name, candidate, run.URL)
			return nil
		case run.ID != 0 && !approved:
			approved, err = t.approve(run.ID)
			if err != nil {
				return err
			}
		}
		select {
		case <-t.ctx.Done():
			return fmt.Errorf("waiting for %s release workflow: %w", name, t.ctx.Err())
		case <-ticker.C:
		}
	}
}

func (t train) approve(runID int64) (bool, error) {
	endpoint := fmt.Sprintf("repos/%s/actions/runs/%d/pending_deployments", t.repo, runID)
	raw, err := t.command("", "gh", "api", "--method", "GET", endpoint)
	if err != nil {
		return false, err
	}
	var deployments []pendingDeployment
	if err := json.Unmarshal([]byte(raw), &deployments); err != nil {
		return false, err
	}
	for _, deployment := range deployments {
		if deployment.Environment.Name != "release-publish" {
			continue
		}
		if !deployment.CanApprove {
			return false, fmt.Errorf("the coordinator's GitHub account cannot approve release-publish for run %d", runID)
		}
		body := fmt.Sprintf(`{"environment_ids":[%d],"state":"approved","comment":"Approved by the rolling beta train."}`, deployment.Environment.ID)
		_, err := t.command(body, "gh", "api", "--method", "POST", endpoint, "--input", "-")
		return err == nil, err
	}
	return false, nil
}
