package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func postgresShardLines(t *testing.T, packageName string) []*line {
	t.Helper()
	var workflow struct {
		Jobs struct {
			Postgres struct {
				Strategy struct {
					Matrix struct {
						Package []string
						Include []struct {
							Package string
							Shard   string
							Run     string
							Skip    string
						}
					}
				}
			}
		}
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", workflowPath))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
	matrix := workflow.Jobs.Postgres.Strategy.Matrix
	if slices.Contains(matrix.Package, packageName) {
		t.Fatalf("the PostgreSQL base matrix would run %s separately from its shards", packageName)
	}
	var lines []*line
	for _, row := range matrix.Include {
		if row.Package != packageName {
			continue
		}
		l := &line{shard: row.Shard}
		if row.Run != "" {
			l.run, err = parsePattern(row.Run)
			if err != nil {
				t.Fatalf("%s -run: %v", row.Shard, err)
			}
		}
		if row.Skip != "" {
			l.skip, err = parsePattern(row.Skip)
			if err != nil {
				t.Fatalf("%s -skip: %v", row.Shard, err)
			}
		}
		lines = append(lines, l)
	}
	return lines
}

func TestPostgresAppUpgradeAndEarlyShards(t *testing.T) {
	const (
		upgrade   = "app-upgrade"
		older     = "app-upgrade-older"
		preListen = "app-upgrade-pre-listen"
	)
	appLines := postgresShardLines(t, "app")

	const app = "github.com/braedonsaunders/ether/internal/app"
	packages, err := importPaths("linux", []string{app + "/..."})
	if err != nil {
		t.Fatal(err)
	}
	moved := map[string]string{
		"TestOnlineUpgradeFromOlderReleasesMatchesOffline":            older,
		"TestOnlineUpgradeFromOlderReleasesBySwapsMatchesOffline":     older,
		"TestOnlineUpgradeFromOlderReleasesMatchesOfflinePostgres":    older,
		"TestUpgradeFromReleaseWorkBeforeListeningIsConstant":         preListen,
		"TestUpgradeFromReleaseWorkBeforeListeningIsConstantPostgres": preListen,
	}
	oldRun := regexp.MustCompile("^Test(Upgrade|Online)")
	first := regexp.MustCompile("^Test[A-C]")
	second := regexp.MustCompile("^Test[D-F]")
	for _, pkg := range packages {
		names, err := listTests("linux", pkg)
		if err != nil {
			t.Fatal(err)
		}
		if pkg == app {
			for name := range moved {
				if !slices.Contains(names, name) {
					t.Errorf("%s is missing from the app tests", name)
				}
			}
			// Similar future test names still belong to the original shard.
			names = append(names, "TestOnlineUpgradeFromOlderReleasesMatchesOfflineExtra", "TestUpgradeFromReleaseWorkBeforeListeningIsConstantPostgresExtra")
		}
		for _, name := range names {
			var want string
			switch {
			case oldRun.MatchString(name):
				want = upgrade
				if shard := moved[name]; pkg == app && shard != "" {
					want = shard
				}
			case first.MatchString(name):
				want = "app-1"
			case second.MatchString(name):
				want = "app-1-df"
			}
			var selected []string
			for _, l := range appLines {
				if !l.whole(name) && !l.some(name) {
					continue
				}
				if want != "" {
					selected = append(selected, l.shard)
					if l.some(name) || l.partial(name) {
						t.Errorf("%s.%s must run with all its subtests in %s", pkg, name, l.shard)
					}
				} else if strings.HasPrefix(l.shard, upgrade) || l.shard == "app-1" || l.shard == "app-1-df" {
					t.Errorf("%s selects %s.%s outside the original shards", l.shard, pkg, name)
				}
			}
			if want != "" && !slices.Equal(selected, []string{want}) {
				t.Errorf("%s.%s must run exactly once in %s, found %v", pkg, name, want, selected)
			}
		}
	}
}

func TestPostgresDebridShards(t *testing.T) {
	const (
		debrid  = "github.com/braedonsaunders/ether/internal/debrid"
		removal = "TestRemovalRuleKeepProtection"
	)
	lines := postgresShardLines(t, "debrid")
	var shards []string
	for _, l := range lines {
		shards = append(shards, l.shard)
	}
	if want := []string{"debrid-a-j", "debrid-k-q", "debrid-rest", "debrid-removal-immediate", "debrid-removal-deferred", "debrid-removal-recovery"}; !slices.Equal(shards, want) {
		t.Fatalf("PostgreSQL debrid shards = %v, want %v", shards, want)
	}

	// The removal matrix names its rows by path first, then by the
	// remaining dimensions. Keep every row under each path in one shard.
	for path, want := range map[string]string{
		"immediate": "debrid-removal-immediate", "deferred": "debrid-removal-deferred",
		"startup": "debrid-removal-recovery", "ready-loser": "debrid-removal-recovery",
		"blocked-link": "debrid-removal-recovery", "queued": "debrid-removal-recovery",
	} {
		var selected []string
		for _, l := range lines {
			if l.whole(removal) {
				t.Fatalf("%s runs the entire removal matrix in addition to the split shards", l.shard)
			}
			if l.some(removal) && len(l.run.elems) == 2 && !l.skip.set() && l.run.elems[1].MatchString(path) {
				selected = append(selected, l.shard)
			}
		}
		if !slices.Equal(selected, []string{want}) {
			t.Errorf("%s/%s must run exactly once in %s, found %v", removal, path, want, selected)
		}
	}

	packages, err := importPaths("linux", []string{debrid + "/..."})
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, pkg := range packages {
		names, err := listTests("linux", pkg)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			var selected []string
			for _, l := range lines {
				if pkg == debrid && name == removal && l.some(name) {
					counts[l.shard]++
					continue
				}
				if l.some(name) || l.partial(name) {
					t.Errorf("%s.%s must run with all its subtests in %s", pkg, name, l.shard)
				}
				if l.whole(name) {
					selected = append(selected, l.shard)
					counts[l.shard]++
				}
			}
			if !(pkg == debrid && name == removal) && len(selected) != 1 {
				t.Errorf("%s.%s must run exactly once, found %v", pkg, name, selected)
			}
		}
	}
	for _, shard := range shards {
		if counts[shard] == 0 {
			t.Errorf("%s selects no tests", shard)
		}
		t.Logf("%s selects %d entries", shard, counts[shard])
	}
}

func TestPostgresLiveTVShards(t *testing.T) {
	const (
		livetv = "github.com/braedonsaunders/ether/internal/livetv"
		early  = "livetv-e-h-import"
		late   = "livetv-i-l"
	)
	lines := postgresShardLines(t, "livetv")
	packages, err := importPaths("linux", []string{livetv + "/..."})
	if err != nil {
		t.Fatal(err)
	}
	original := regexp.MustCompile(`^Test[E-L]`)
	earlyTests := regexp.MustCompile(`^Test([E-H]|Import)`)
	for _, pkg := range packages {
		names, err := listTests("linux", pkg)
		if err != nil {
			t.Fatal(err)
		}
		if pkg == livetv {
			// Cover the unused J and K initials as well as future import tests.
			names = append(names, "TestJFutureLiveTVCase", "TestKFutureLiveTVCase", "TestImportFutureLiveTVCase")
		}
		for _, name := range names {
			inOriginal := original.MatchString(name)
			var selected []string
			for _, l := range lines {
				if !l.whole(name) && !l.some(name) {
					continue
				}
				if inOriginal {
					selected = append(selected, l.shard)
					if l.some(name) || l.partial(name) {
						t.Errorf("%s.%s must run with all its subtests in %s", pkg, name, l.shard)
					}
				} else if l.shard == early || l.shard == late {
					t.Errorf("%s selects %s.%s outside the original E-L shard", l.shard, pkg, name)
				}
			}
			if !inOriginal {
				continue
			}
			want := late
			if earlyTests.MatchString(name) {
				want = early
			}
			if !slices.Equal(selected, []string{want}) {
				t.Errorf("%s.%s must run exactly once in %s, found %v", pkg, name, want, selected)
			}
		}
	}
}
