package kit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

// FixtureCase is one recorded test fixture in tests/fixtures.json.
type FixtureCase struct {
	Name            string            `json:"name"`
	Method          string            `json:"method"`
	Path            string            `json:"path"`
	Query           map[string]string `json:"query,omitempty"`
	Headers         map[string]string `json:"headers,omitempty"`
	Body            json.RawMessage   `json:"body,omitempty"`
	FollowRedirects bool              `json:"followRedirects,omitempty"` // Remote HTTP fixtures only.
	WantStatus      int               `json:"wantStatus"`
	WantFields      map[string]any    `json:"wantFields,omitempty"`
}

// UnmarshalJSON preserves the precision of numbers in recorded expectations.
func (tc *FixtureCase) UnmarshalJSON(raw []byte) error {
	type fixtureCase FixtureCase
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode((*fixtureCase)(tc))
}

// FixtureSuite is the schema of tests/fixtures.json.
type FixtureSuite struct {
	Cases []FixtureCase `json:"cases"`
}

// CaseResult is the outcome of one fixture test case.
type CaseResult struct {
	Name       string  `json:"name"`
	OK         bool    `json:"ok"`
	Status     int     `json:"status"`
	DurationMS float64 `json:"durationMs"`
	Error      string  `json:"error,omitempty"`
}

// TestReport is the outcome of RunTests.
type TestReport struct {
	PluginID    string       `json:"pluginId"`
	OK          bool         `json:"ok"`
	Cases       []CaseResult `json:"cases"`
	Integration *CaseResult  `json:"integration,omitempty"`
}

// Text formats the test report as plain human-readable lines.
func (tr TestReport) Text() string {
	var b strings.Builder
	status := "PASS"
	if !tr.OK {
		status = "FAIL"
	}
	fmt.Fprintf(&b, "%s: %s (%d cases)\n", status, tr.PluginID, len(tr.Cases))
	for _, c := range tr.Cases {
		mark := "ok"
		if !c.OK {
			mark = "fail"
		}
		if c.Error != "" {
			fmt.Fprintf(&b, "  %s %s (%.2fms): %s\n", mark, c.Name, c.DurationMS, c.Error)
		} else {
			fmt.Fprintf(&b, "  %s %s -> %d (%.2fms)\n", mark, c.Name, c.Status, c.DurationMS)
		}
	}
	if tr.Integration != nil {
		mark := "ok"
		if !tr.Integration.OK {
			mark = "fail"
		}
		if tr.Integration.Error != "" {
			fmt.Fprintf(&b, "  %s integration (%s): %s\n", mark, tr.Integration.Name, tr.Integration.Error)
		} else {
			fmt.Fprintf(&b, "  %s integration (%s, %.1fms)\n", mark, tr.Integration.Name, tr.Integration.DurationMS)
		}
	}
	return b.String()
}

// RunTests runs the plugin's recorded fixtures through the hosted runtime
// (or conformal check when no fixtures file is present), and when etherBin
// is non-empty, runs an integration check against a headless Ether process.
func RunTests(ctx context.Context, pkg *Package, etherBin string) (TestReport, error) {
	if pkg == nil || len(pkg.ManifestRaw) == 0 {
		return TestReport{}, fmt.Errorf("kit: test: empty package")
	}
	man, err := plugins.ParseManifest(pkg.ManifestRaw)
	if err != nil {
		return TestReport{}, err
	}
	pkg.Manifest = man
	out := TestReport{PluginID: man.ID, OK: true}

	var suite FixtureSuite
	if raw, ok := pkg.Files["tests/fixtures.json"]; ok {
		if err := json.Unmarshal(raw, &suite); err != nil {
			return out, fmt.Errorf("kit: parse tests/fixtures.json: %w", err)
		}
	}

	if man.Ether != nil && man.Ether.Runtime.Kind == "hosted" {
		eng := wasm.NewEngine(nil)
		defer func() { _ = eng.Close() }()

		host := newRecordingHost(man, pkg.Files)
		var plug *wasm.Plugin
		if man.Ether.Runtime.Module != "" {
			mod, ok := pkg.Files[man.Ether.Runtime.Module]
			if !ok {
				return out, fmt.Errorf("kit: missing WASM module %q", man.Ether.Runtime.Module)
			}
			plug, err = eng.LoadWASM(man.ID, man.Version, mod, host, wasm.Limits{})
		} else {
			jsSrc, compErr := loadOrCompileEntry(man.Ether.Runtime.Entry, pkg.Files)
			if compErr != nil {
				return out, compErr
			}
			plug, err = eng.LoadJS(man.ID, man.Version, jsSrc, host, wasm.Limits{})
		}
		if err != nil {
			return out, err
		}
		defer func() { _ = plug.Close() }()

		for _, tc := range suite.Cases {
			res := runFixtureCase(ctx, plug, tc)
			if !res.OK {
				out.OK = false
			}
			out.Cases = append(out.Cases, res)
		}
	}

	if man.Ether != nil && man.Ether.Runtime.Kind == "remote" && len(suite.Cases) > 0 {
		base := strings.TrimRight(strings.TrimSpace(os.Getenv("ETHER_PLUGIN_URL")), "/")
		if base == "" {
			return out, fmt.Errorf("kit: remote plugins require ETHER_PLUGIN_URL pointing to the running plugin")
		}
		for _, tc := range suite.Cases {
			result := runRemoteFixtureCase(ctx, base, tc)
			if !result.OK {
				out.OK = false
			}
			out.Cases = append(out.Cases, result)
		}
	}
	if len(out.Cases) == 0 {
		if man.Ether == nil || man.Ether.Runtime.Kind != "hosted" {
			return out, fmt.Errorf("kit: recorded fixtures require a hosted runtime; remote plugins must be tested against their own server")
		}
		return out, fmt.Errorf("kit: no recorded fixtures found in tests/fixtures.json")
	}

	if strings.TrimSpace(etherBin) != "" {
		ir := runHeadlessEtherIntegration(ctx, pkg, etherBin)
		out.Integration = &ir
		if !ir.OK {
			out.OK = false
		}
	}

	return out, nil
}

func runFixtureCase(ctx context.Context, plug *wasm.Plugin, tc FixtureCase) CaseResult {
	method := tc.Method
	if method == "" {
		method = "GET"
	}
	q := map[string][]string{}
	for k, v := range tc.Query {
		q[k] = []string{v}
	}
	t0 := time.Now()
	resp, _, err := plug.CallDetailed(ctx, wasm.Request{
		Method:  method,
		Path:    tc.Path,
		Query:   q,
		Headers: tc.Headers,
		Body:    tc.Body,
	})
	dur := float64(time.Since(t0).Microseconds()) / 1000.0
	res := CaseResult{Name: tc.Name, Status: resp.Status, DurationMS: dur}
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Error = checkFixtureResponse(tc, resp.Status, bytes.NewReader(resp.Body), true)
	res.OK = res.Error == ""
	return res
}

// runRemoteFixtureCase sends the same recorded request to an explicitly
// supplied remote development server; it never starts a plugin process.
func runRemoteFixtureCase(ctx context.Context, base string, tc FixtureCase) (result CaseResult) {
	start := time.Now()
	result = CaseResult{Name: tc.Name}
	defer func() { result.DurationMS = float64(time.Since(start).Microseconds()) / 1000 }()
	method := tc.Method
	if method == "" {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, base+tc.Path, bytes.NewReader(tc.Body))
	if err != nil {
		result.Error = err.Error()
		return result
	}
	if len(tc.Query) > 0 {
		q, err := url.ParseQuery(req.URL.RawQuery)
		if err != nil {
			result.Error = "invalid query in fixture path: " + err.Error()
			return result
		}
		for k, v := range tc.Query {
			q.Add(k, v)
		}
		req.URL.RawQuery = q.Encode()
	}
	for k, v := range tc.Headers {
		req.Header.Set(k, v)
	}
	if _, recorded := req.Header["Content-Type"]; !recorded && len(tc.Body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 30 * time.Second}
	if !tc.FollowRedirects {
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	defer resp.Body.Close()
	result.Status = resp.StatusCode
	result.Error = checkFixtureResponse(tc, result.Status, resp.Body, false)
	result.OK = result.Error == ""
	return result
}

func checkFixtureResponse(tc FixtureCase, status int, body io.Reader, hosted bool) string {
	want := tc.WantStatus
	if want == 0 {
		want = http.StatusOK
	}
	if status != want {
		return fmt.Sprintf("status = %d, want %d", status, want)
	}
	if len(tc.WantFields) == 0 {
		return ""
	}
	maxBodySize := int64(4 << 20)
	if hosted {
		maxBodySize = wasm.MaxResponseBytes
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxBodySize+1))
	if err != nil {
		return "could not read response body: " + err.Error()
	}
	if int64(len(raw)) > maxBodySize {
		return fmt.Sprintf("response body exceeds %d MiB", maxBodySize>>20)
	}
	// Hosted plugins may return the document as a JSON-encoded string.
	if hosted && bytes.HasPrefix(bytes.TrimSpace(raw), []byte{'"'}) {
		raw, _ = unwrapResponseBytes(raw) // raw is nonempty
	}
	if !json.Valid(raw) {
		return "response body must contain one complete JSON value"
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var doc map[string]any
	if err := decoder.Decode(&doc); err != nil || doc == nil {
		return "response body must be a JSON object to check fields"
	}
	for _, k := range slices.Sorted(maps.Keys(tc.WantFields)) {
		got, present := doc[k]
		if !present {
			return fmt.Sprintf("response is missing field %q", k)
		}
		// Round-trip programmatically constructed expectations to the same JSON
		// types as file-based expectations, including numbers inside containers.
		wantJSON, err := json.Marshal(tc.WantFields[k])
		if err != nil {
			return fmt.Sprintf("expected value for field %q is not valid JSON: %v", k, err)
		}
		var wantValue any
		wantDecoder := json.NewDecoder(bytes.NewReader(wantJSON))
		wantDecoder.UseNumber()
		if err := wantDecoder.Decode(&wantValue); err != nil {
			return fmt.Sprintf("could not read expected value for field %q: %v", k, err)
		}
		if !equalFixtureValue(got, wantValue) {
			gotJSON, _ := json.Marshal(got)
			return fmt.Sprintf("field %q = %s, want %s", k, gotJSON, wantJSON)
		}
	}
	return ""
}

func equalFixtureValue(got, want any) bool {
	switch got := got.(type) {
	case json.Number:
		want, ok := want.(json.Number)
		return ok && (got == want || equalFixtureNumber(got, want))
	case map[string]any:
		want, ok := want.(map[string]any)
		return ok && maps.EqualFunc(got, want, equalFixtureValue)
	case []any:
		want, ok := want.([]any)
		return ok && slices.EqualFunc(got, want, equalFixtureValue)
	default:
		return reflect.DeepEqual(got, want)
	}
}

func equalFixtureNumber(got, want json.Number) bool {
	gotDigits, gotExponent := fixtureDecimal(got)
	wantDigits, wantExponent := fixtureDecimal(want)
	return gotDigits == wantDigits && gotExponent.Cmp(wantExponent) == 0
}

// fixtureDecimal normalizes a valid JSON number into signed significant
// digits and a power of ten, without expanding that power into a large number.
func fixtureDecimal(number json.Number) (string, *big.Int) {
	mantissa := number.String()
	exponent := new(big.Int)
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		exponent.SetString(mantissa[i+1:], 10)
		mantissa = mantissa[:i]
	}
	negative := strings.HasPrefix(mantissa, "-")
	mantissa = strings.TrimPrefix(mantissa, "-")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return "0", exponent.SetInt64(0)
	}
	significant := strings.TrimRight(digits, "0")
	exponent.Add(exponent, big.NewInt(int64(len(digits)-len(significant)-len(fraction))))
	if negative {
		significant = "-" + significant
	}
	return significant, exponent
}

func runHeadlessEtherIntegration(ctx context.Context, pkg *Package, etherBin string) (res CaseResult) {
	t0 := time.Now()
	res = CaseResult{Name: "headless-ether", OK: true}
	defer func() {
		res.DurationMS = float64(time.Since(t0).Microseconds()) / 1000.0
	}()

	pkgBytes, err := Pack(pkg)
	if err != nil {
		res.OK = false
		res.Error = "pack: " + err.Error()
		return res
	}

	tmpDir, err := os.MkdirTemp("", "ether-plugin-test-*")
	if err != nil {
		res.OK = false
		res.Error = err.Error()
		return res
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	port, err := freePort()
	if err != nil {
		res.OK = false
		res.Error = err.Error()
		return res
	}
	cfg := config.Defaults(tmpDir)
	cfg.Server.Port = port
	cfg.Server.BindAddress = "127.0.0.1"
	cfg.Server.LogLevel = "error"
	cfg.Plex.UseUPnP = false
	const token = "headless-fixture-owner-token"
	cfg.Plex.Token = token
	cfg.Plex.OwnerPlexID = 12345
	cfg.Plex.OwnerUsername = "fixture-owner"
	cfgBytes, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(tmpDir, "config.json"), cfgBytes, 0o600); err != nil {
		res.OK = false
		res.Error = err.Error()
		return res
	}

	runCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(runCtx, etherBin, "--data-dir", tmpDir)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		res.OK = false
		res.Error = "start ether: " + err.Error()
		return res
	}
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: 150 * time.Second}
	ready := false
	for i := 0; i < 200; i++ {
		req, _ := http.NewRequestWithContext(runCtx, http.MethodGet, baseURL+"/ether/api/plugins/", nil)
		req.Header.Set("X-Ether-Admin-Token", token)
		req.Header.Set("X-Ether-Request", "1")
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !ready {
		res.OK = false
		res.Error = "headless ether did not become ready"
		return res
	}

	req, err := http.NewRequestWithContext(runCtx, http.MethodPost, baseURL+"/ether/api/plugins/install", bytes.NewReader(pkgBytes))
	if err != nil {
		res.OK = false
		res.Error = err.Error()
		return res
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Ether-Admin-Token", token)
	req.Header.Set("X-Ether-Request", "1")
	resp, err := client.Do(req)
	if err != nil {
		res.OK = false
		res.Error = "install request: " + err.Error()
		return res
	}
	defer resp.Body.Close()
	res.Status = resp.StatusCode
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		res.OK = false
		res.Error = fmt.Sprintf("install returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		return res
	}
	return res
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}
