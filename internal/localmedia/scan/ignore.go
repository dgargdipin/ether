package scan

import (
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ignoreSet holds .plexignore/.etherignore patterns for one directory.
// Patterns are gitignore-style: `*` within a name, `**` across folders, a
// trailing `/` for folders only, a leading `/` anchored at the directory
// holding the ignore file, `!` to un-ignore, `#` comments.
type ignoreSet struct {
	base  string // rel dir holding the ignore files
	rules []ignoreRule
}

type ignoreRule struct {
	pattern string
	negate  bool
	dirOnly bool
	rooted  bool
}

// ignoreChain evaluates ancestor ignore sets from root down to the current
// directory so rules in parent directories apply to all descendants and
// deeper ignore files (or .etherignore over .plexignore) can override them.
type ignoreChain []*ignoreSet

func loadIgnores(absDir, relDir string, open func(string) (*os.File, error)) *ignoreSet {
	var rules []ignoreRule
	// Load .plexignore first, then .etherignore so .etherignore overrides.
	for _, name := range []string{".plexignore", ".etherignore"} {
		file, err := open(filepath.Join(absDir, name))
		if err != nil {
			continue
		}
		data, err := io.ReadAll(file)
		_ = file.Close()
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			r := ignoreRule{pattern: line}
			if strings.HasPrefix(r.pattern, "!") {
				r.negate = true
				r.pattern = r.pattern[1:]
			}
			if strings.HasSuffix(r.pattern, "/") {
				r.dirOnly = true
				r.pattern = strings.TrimSuffix(r.pattern, "/")
			}
			if strings.HasPrefix(r.pattern, "/") {
				r.rooted = true
				r.pattern = strings.TrimPrefix(r.pattern, "/")
			}
			if r.pattern == "" {
				continue
			}
			rules = append(rules, r)
		}
	}
	if len(rules) == 0 {
		return nil
	}
	return &ignoreSet{base: relDir, rules: rules}
}

// ignoresFor returns the ancestor ignore chain for rel, caching only the
// active path from root to rel so memory stays O(tree depth).
func (run *scanRun) ignoresFor(rel, diskRel string) ignoreChain {
	type step struct{ rel, diskRel string }
	steps := []step{{rel: "", diskRel: ""}}
	if rel != "" {
		relParts := strings.Split(rel, "/")
		diskParts := strings.Split(diskRel, "/")
		if len(diskParts) != len(relParts) {
			diskParts = relParts
		}
		var curRel, curDisk string
		for i := range relParts {
			curRel = joinRel(curRel, relParts[i])
			curDisk = joinRel(curDisk, diskParts[i])
			steps = append(steps, step{rel: curRel, diskRel: curDisk})
		}
	}
	matched := 0
	for matched < len(steps) && matched < len(run.ignoreStack) && run.ignoreStack[matched].rel == steps[matched].rel {
		matched++
	}
	run.ignoreStack = run.ignoreStack[:matched]
	for i := matched; i < len(steps); i++ {
		st := steps[i]
		abs := run.root.Path
		if st.diskRel != "" {
			abs = filepath.Join(run.root.Path, filepath.FromSlash(st.diskRel))
		}
		run.ignoreStack = append(run.ignoreStack, cachedIgnore{
			rel: st.rel,
			set: loadIgnores(abs, st.rel, run.links.Open),
		})
	}
	var chain ignoreChain
	for _, ci := range run.ignoreStack {
		if ci.set != nil {
			chain = append(chain, ci.set)
		}
	}
	return chain
}

// isAncestorIgnored reports whether rel or any of its ancestor directories
// is ignored by an ancestor .plexignore/.etherignore (used by targeted Rescan).
func (run *scanRun) isAncestorIgnored(rel, diskRel string) bool {
	if rel == "" {
		return false
	}
	relParts := strings.Split(rel, "/")
	diskParts := strings.Split(diskRel, "/")
	if len(diskParts) != len(relParts) {
		diskParts = relParts
	}
	var parentRel, parentDisk, curRel string
	for i := range relParts {
		chain := run.ignoresFor(parentRel, parentDisk)
		curRel = joinRel(curRel, relParts[i])
		if chain.ignored(curRel, true) {
			return true
		}
		parentRel = curRel
		parentDisk = joinRel(parentDisk, diskParts[i])
	}
	return false
}

func (c ignoreChain) ignored(rel string, isDir bool) bool {
	if len(c) == 0 {
		return false
	}
	ignored := false
	for _, set := range c {
		ignored = set.eval(rel, isDir, ignored)
	}
	return ignored
}

func (set *ignoreSet) eval(rel string, isDir bool, ignored bool) bool {
	if set == nil || len(set.rules) == 0 {
		return ignored
	}
	// Patterns apply to the path relative to the ignore file's directory.
	relToBase := rel
	if set.base != "" {
		if !strings.HasPrefix(rel, set.base+"/") {
			return ignored
		}
		relToBase = strings.TrimPrefix(rel, set.base+"/")
	}
	for _, r := range set.rules {
		if r.dirOnly && !isDir {
			continue
		}
		if matchPattern(r.pattern, relToBase, r.rooted) {
			ignored = !r.negate
		}
	}
	return ignored
}

func matchPattern(pattern, rel string, rooted bool) bool {
	if strings.Contains(pattern, "**") {
		return matchDoubleStar(pattern, rel)
	}
	if rooted || strings.Contains(pattern, "/") {
		ok, _ := path.Match(pattern, rel)
		return ok
	}
	// Unrooted single-segment pattern: match the entry name itself.
	ok, _ := path.Match(pattern, path.Base(rel))
	return ok
}

func matchDoubleStar(pattern, rel string) bool {
	patSegs := strings.Split(pattern, "/")
	pathSegs := strings.Split(rel, "/")
	// Memoise (pi, si) so pathological patterns with multiple ** stay O(P*S).
	cols := len(pathSegs) + 1
	memo := make([]uint8, (len(patSegs)+1)*cols)
	var match func(pi, si int) bool
	match = func(pi, si int) bool {
		idx := pi*cols + si
		if memo[idx] != 0 {
			return memo[idx] == 2
		}
		var res bool
		switch {
		case pi == len(patSegs):
			res = si == len(pathSegs)
		case patSegs[pi] == "**":
			// Match zero segments or consume one segment and stay on **.
			res = match(pi+1, si) || (si < len(pathSegs) && match(pi, si+1))
		case si == len(pathSegs):
			res = false
		default:
			seg := strings.ReplaceAll(patSegs[pi], "**", "*")
			ok, _ := path.Match(seg, pathSegs[si])
			res = ok && match(pi+1, si+1)
		}
		if res {
			memo[idx] = 2
		} else {
			memo[idx] = 1
		}
		return res
	}
	return match(0, 0)
}
