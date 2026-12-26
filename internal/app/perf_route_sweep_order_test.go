package app

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	routeSweepReverseEnv             = "ETHER_ROUTE_SWEEP_REVERSE"
	routeSweepOrderCheckEnv          = "ETHER_ROUTE_SWEEP_ORDER_CHECK"
	routeSweepOrderReverseFixtureEnv = "ETHER_ROUTE_SWEEP_ORDER_REVERSE_PG_FIXTURE_SUFFIX"
)

// TestRouteSweepColdOrder sweeps the routes ETHER_ROUTE_SWEEP_ORDER_CHECK
// selects twice, each in a process of its own with one worker: first to last,
// then last to first. Every cold sample starts its own App, so a viewer's cold
// request must cost the same whether the owner's requests ran before it or
// not. A cache that outlives an App (or a database the next life reuses)
// shows up here as a different cold statement count.
func TestRouteSweepColdOrder(t *testing.T) {
	only := os.Getenv(routeSweepOrderCheckEnv)
	if only == "" {
		t.Skip("set " + routeSweepOrderCheckEnv + " to the routes to sweep in both orders")
	}
	dir := t.TempDir()
	run := func(name, reverse string) map[string]string {
		report := filepath.Join(dir, name+".txt")
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run", "^TestRouteScalingSweep$", "-test.count=1", "-test.timeout=0")
		if *perfGateFlag != "" {
			cmd.Args = append(cmd.Args, "-perf-gate="+*perfGateFlag)
		}
		cmd.Env = append(os.Environ(),
			"ETHER_ROUTE_SWEEP_ONLY="+only, "ETHER_ROUTE_SWEEP_WORKERS=1",
			"ETHER_ROUTE_SWEEP_REPORT="+report, "ETHER_PERF_GATE_KEEP=", "ETHER_ROUTE_SWEEP_KEEP_PLAN=",
			routeSweepReverseEnv+"="+reverse, routeSweepOrderCheckEnv+"=")
		// A restored PostgreSQL sweep seals its fixture before cloning it.
		// Start the reversed sweep from a different writable copy when supplied.
		if suffix := os.Getenv(routeSweepOrderReverseFixtureEnv); reverse == "1" && suffix != "" {
			cmd.Env = append(cmd.Env, "ETHER_ROUTE_SWEEP_PG_FIXTURE_SUFFIX="+suffix)
		}
		out, err := cmd.CombinedOutput()
		cold, readErr := routeSweepColdStatements(report)
		if readErr != nil || len(cold) == 0 {
			// The scale verdict can fail independently of cold ordering.
			t.Fatalf("%s sweep left no comparable cold rows (%v, %v):\n%s", name, err, readErr, routeSweepTail(out, 4000))
		}
		return cold
	}
	forward, reversed := run("forward", "0"), run("reversed", "1")
	for row, statements := range forward {
		if other, ok := reversed[row]; !ok {
			t.Errorf("%s: measured only first to last", row)
		} else if other != statements {
			t.Errorf("%s: cold statements %s first to last, %s last to first", row, statements, other)
		}
	}
	for row := range reversed {
		if _, ok := forward[row]; !ok {
			t.Errorf("%s: measured only last to first", row)
		}
	}
	t.Logf("compared %d cold rows", len(forward))
}

// routeSweepColdStatements reads the cold rows of a finished sweep report:
// surface, client, request and scenario, to their statements at each size.
func routeSweepColdStatements(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	rows := map[string]string{}
	restricted := false
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 1<<24)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "| ") {
			continue
		}
		// | Surface | Client | Request | Scenario | Cache | HTTP S/L | Statements S/L | ...
		cells := strings.Split(strings.ReplaceAll(line, `\|`, "\x00"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if len(cells) < 8 || cells[5] != "cold" {
			continue
		}
		row := strings.Join(cells[1:5], " | ")
		small, large, _ := strings.Cut(cells[6], "/")
		if len(small) != 3 || len(large) != 3 || small[0] != '2' || large[0] != '2' {
			return nil, fmt.Errorf("%s: cold status %s", row, cells[6])
		}
		restricted = restricted || strings.HasSuffix(cells[2], " restricted")
		if _, exists := rows[row]; exists {
			return nil, fmt.Errorf("duplicate cold row: %s", row)
		}
		rows[row] = cells[7]
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !restricted || len(rows) < 2 {
		return nil, fmt.Errorf("expected both owner and restricted cold rows")
	}
	return rows, nil
}

func routeSweepTail(b []byte, n int) string {
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b)
}
