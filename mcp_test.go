package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ------ Web /curate?sort=velocity pins ------
//
// Written and run green BEFORE serveCurateVelocity was split into
// runCurateVelocity (shared with the MCP search_papers tool) and the web writer.
// They pin the exact status, headers and body bytes the page receives, so the
// refactor cannot change what the web sees.

// jsonEsc returns the six-character JSON escape (backslash, u, four hex
// digits) Go's encoder writes for &, < and >. Built from parts so the literal
// escape stays in the source.
func jsonEsc(hex string) string { return "\\" + "u" + hex }

func TestWebCurateVelocityBytesPinned(t *testing.T) {
	jsonHeader := http.Header{"Content-Type": {"application/json; charset=utf-8"}}
	cases := []struct {
		name     string
		mode     string // FAKE_CLI_MODE
		vel      string // FAKE_CURATE_VEL
		cliJSON  string // FAKE_CLI_JSON (mode json)
		wantCode int
		wantBody string
	}{
		{"velocity ok", "curate", "rows", "", http.StatusOK,
			`{"rows":[{"doi":"10.1/a","velocity":2.5},{"doi":"10.1/b","velocity":null}],"sort":"velocity"}` + "\n"},
		{"velocity falls back to per-year", "curate", "refresh", "", http.StatusOK,
			`{"notice":"Citation velocity is not available yet (yearly citation counts have not been loaded). Showing papers ranked by citations per year instead.","rows":[{"doi":"10.1/per-year","citations_per_year":3}],"sort":"per-year","sort_fallback":"per-year"}` + "\n"},
		{"velocity with the unsynced notice", "curate", "partial", "", http.StatusOK,
			`{"notice":"4683 of 7997 matched works have no current yearly citation counts; they are listed last.","rows":[{"doi":"10.1/a","velocity":2.5},{"doi":"10.1/b","velocity":null}],"sort":"velocity"}` + "\n"},
		{"velocity rows with entities", "json", "", `[{"title":"A &amp; B &lt;i&gt;","velocity":1.50}]`, http.StatusOK,
			`{"rows":[{"title":"A ` + jsonEsc("0026") + ` B ` + jsonEsc("003c") + `i` + jsonEsc("003e") + `","velocity":1.50}],"sort":"velocity"}` + "\n"},
		{"velocity other failure", "curate", "fail", "", http.StatusBadGateway,
			`{"error":"analytics failed"}` + "\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			useFakeCLI(t, c.mode)
			t.Setenv("FAKE_CURATE_VEL", c.vel)
			t.Setenv("FAKE_CLI_JSON", c.cliJSON)
			captureLog(t)
			rec := serve(handleCurate, "/curate?topic=malaria&sort=velocity")
			if rec.Code != c.wantCode {
				t.Errorf("status %d, want %d", rec.Code, c.wantCode)
			}
			if !reflect.DeepEqual(rec.Header(), jsonHeader) {
				t.Errorf("headers %v, want %v", rec.Header(), jsonHeader)
			}
			if got := rec.Body.String(); got != c.wantBody {
				t.Errorf("body\n got %q\nwant %q", got, c.wantBody)
			}
		})
	}
}

// TestWebRoutesUnchangedByMCP pins the five analytics routes through newMux:
// the exact argv each one sends (the args fake echoes it as the body) and the
// exact body for the two routes that post-process rows. Written and run green
// before /mcp was mounted.
func TestWebRoutesUnchangedByMCP(t *testing.T) {
	jsonHeader := http.Header{"Content-Type": {"application/json; charset=utf-8"}}
	cases := []struct {
		name, mode, cliJSON, target, wantBody string
	}{
		{"affiliations argv", "args", "", "/affiliations?journal=lancet&years=3&threshold=2&limit=40&minPrior=4",
			`["affiliation-growth","--json","--db","data.db","--journal","lancet","--years","3","--threshold","2","--limit","40"]`},
		{"authors argv", "args", "", "/authors?institution=Oxford&journal=lancet&limit=30&minWorks=3",
			`["rank-authors","--json","--db","data.db","--institution","Oxford","--journal","lancet","--limit","150"]`},
		{"authors argv capped", "args", "", "/authors?limit=200",
			`["rank-authors","--json","--db","data.db","--limit","500"]`},
		{"drift argv", "args", "", "/drift?window1=2015:2019&window2=2020:2024&topN=12&journal=lancet",
			`["drift","--json","--db","data.db","--window1","2015:2019","--window2","2020:2024","--top-n","12","--journal","lancet"]`},
		{"curate argv", "args", "", "/curate?topic=malaria&journal=lancet&sort=date&limit=7",
			`["curate","--topic","malaria","--json","--db","data.db","--limit","7","--data-source","local","--journal","lancet","--sort","date"]`},
		{"mesh argv", "args", "", "/mesh?org=Oxford&limit=9",
			`["mesh","--json","--db","data.db","--org","Oxford","--limit","9"]`},
		{"authors filter and cut", "json",
			`[{"author_id":"A1","author_name":"X &amp; Y","works":5,"total_citations":10,"avg_citations":2},{"author_id":"A2","author_name":"Z","works":1,"total_citations":9,"avg_citations":9},{"author_id":"A3","author_name":"W","works":2,"total_citations":4,"avg_citations":2}]`,
			"/authors?limit=1",
			`[{"author_id":"A1","author_name":"X ` + jsonEsc("0026") + ` Y","avg_citations":2,"total_citations":10,"works":5}]` + "\n"},
		{"affiliations low_base order", "json",
			`[{"institution":"Low","recent_count":9,"prior_count":1,"growth":8},{"institution":"High","recent_count":20,"prior_count":10,"growth":10}]`,
			"/affiliations",
			`[{"growth":10,"institution":"High","low_base":false,"prior_count":10,"recent_count":20},{"growth":8,"institution":"Low","low_base":true,"prior_count":1,"recent_count":9}]` + "\n"},
		{"drift passthrough", "json", `[{"topic":"","window1_count":1,"window2_count":2,"window1_share":0.10,"window2_share":0.20,"delta_share":0.10}]`,
			"/drift?window1=2015:2019&window2=2020:2024",
			`[{"topic":"","window1_count":1,"window2_count":2,"window1_share":0.10,"window2_share":0.20,"delta_share":0.10}]`},
		{"mesh empty", "json", "[]\n", "/mesh?org=Nowhere", `[]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			useFakeCLI(t, c.mode)
			t.Setenv("FAKE_CLI_JSON", c.cliJSON)
			t.Setenv("THELANCET_DB", "")
			captureLog(t)
			rec := httptest.NewRecorder()
			newMux().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.target, nil))
			if rec.Code != http.StatusOK {
				t.Errorf("status %d, want 200; body %q", rec.Code, rec.Body.String())
			}
			if !reflect.DeepEqual(rec.Header(), jsonHeader) {
				t.Errorf("headers %v, want %v", rec.Header(), jsonHeader)
			}
			if got := rec.Body.String(); got != c.wantBody {
				t.Errorf("body\n got %q\nwant %q", got, c.wantBody)
			}
		})
	}
}

// ------ MCP tests ------
//
// These tests talk to /mcp with the official SDK's own CLIENT, through
// newMux, so they measure what a real MCP host sees: the route, the protocol,
// the tool list and the tool results.
//
// The child CLI is this test binary itself: init below turns it into a stub
// when BIBLIOVERA_MCP_STUB=1 (init runs before TestMain in semaphore_test.go,
// so that file needs no new mode). The stub reads:
//
//   - BIBLIOVERA_MCP_STUB_STDOUT: a file whose bytes it prints to stdout.
//   - BIBLIOVERA_MCP_STUB_STDERR: a line it prints to stderr.
//   - BIBLIOVERA_MCP_STUB_EXIT: its exit code.
//   - BIBLIOVERA_MCP_STUB_ARGV: a file it appends its argv to, one JSON array
//     per run, so a test can read the exact argv and count the runs.
//   - BIBLIOVERA_MCP_STUB_VELOCITY: for a run whose argv contains "velocity":
//     refresh (the real refresh hint on stderr, exit 1) or partial (the
//     unsynced-counts line on stderr, then the normal stdout).
//   - BIBLIOVERA_MCP_STUB_BLOCK_ON / _BLOCK_DIR: a run whose argv contains that
//     value creates <dir>/entered and waits until <dir>/release exists.

func init() {
	if os.Getenv("BIBLIOVERA_MCP_STUB") == "1" {
		os.Exit(runMCPStub())
	}
}

const (
	stubRefreshHint = "Error: curating: --sort velocity needs yearly citation counts, which this local store does not have yet; run 'thelancet-pp-cli refresh' to fetch them, or sort by citations, date or per-year"
	stubUnsynced    = "4683 of 7997 matched works have no current yearly citation counts; run thelancet-pp-cli refresh to include them"
)

func runMCPStub() int {
	args := os.Args[1:]
	if p := os.Getenv("BIBLIOVERA_MCP_STUB_ARGV"); p != "" {
		b, _ := json.Marshal(args)
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, _ = f.Write(append(b, '\n'))
			_ = f.Close()
		}
	}
	if blk := os.Getenv("BIBLIOVERA_MCP_STUB_BLOCK_ON"); blk != "" && slices.Contains(args, blk) {
		dir := os.Getenv("BIBLIOVERA_MCP_STUB_BLOCK_DIR")
		_ = os.WriteFile(filepath.Join(dir, "entered"), nil, 0o600)
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if slices.Contains(args, "velocity") {
		switch os.Getenv("BIBLIOVERA_MCP_STUB_VELOCITY") {
		case "refresh":
			fmt.Fprintln(os.Stderr, stubRefreshHint)
			return 1
		case "partial":
			fmt.Fprintln(os.Stderr, stubUnsynced)
		}
	}
	if p := os.Getenv("BIBLIOVERA_MCP_STUB_STDOUT"); p != "" {
		b, _ := os.ReadFile(p)
		_, _ = os.Stdout.Write(b)
	}
	if s := os.Getenv("BIBLIOVERA_MCP_STUB_STDERR"); s != "" {
		fmt.Fprintln(os.Stderr, s)
	}
	code := 0
	_, _ = fmt.Sscanf(os.Getenv("BIBLIOVERA_MCP_STUB_EXIT"), "%d", &code)
	return code
}

// mcpStub is one test's fake CLI: what it prints and where it records argv.
type mcpStub struct {
	argvPath string
	blockDir string
}

// useMCPStub points CLI_BIN at the stub, which prints stdout, writes stderr
// and exits with code. THELANCET_DB is emptied so --db is data.db.
func useMCPStub(t *testing.T, stdout string, code int, stderr string) *mcpStub {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	outPath := filepath.Join(dir, "stdout")
	if err := os.WriteFile(outPath, []byte(stdout), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &mcpStub{argvPath: filepath.Join(dir, "argv.log"), blockDir: dir}
	t.Setenv("CLI_BIN", exe)
	t.Setenv("FAKE_CLI_MODE", "")
	t.Setenv("THELANCET_DB", "")
	t.Setenv("BIBLIOVERA_MCP_STUB", "1")
	t.Setenv("BIBLIOVERA_MCP_STUB_STDOUT", outPath)
	t.Setenv("BIBLIOVERA_MCP_STUB_STDERR", stderr)
	t.Setenv("BIBLIOVERA_MCP_STUB_EXIT", fmt.Sprint(code))
	t.Setenv("BIBLIOVERA_MCP_STUB_ARGV", s.argvPath)
	t.Setenv("BIBLIOVERA_MCP_STUB_VELOCITY", "")
	t.Setenv("BIBLIOVERA_MCP_STUB_BLOCK_ON", "")
	t.Setenv("BIBLIOVERA_MCP_STUB_BLOCK_DIR", dir)
	useSemaphore(t, 4, time.Second)
	return s
}

// calls returns the argv of every stub run so far.
func (s *mcpStub) calls(t *testing.T) [][]string {
	t.Helper()
	raw, err := os.ReadFile(s.argvPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var argv []string
		if err := json.Unmarshal([]byte(line), &argv); err != nil {
			t.Fatalf("argv log line %q: %v", line, err)
		}
		out = append(out, argv)
	}
	return out
}

func (s *mcpStub) count(t *testing.T) int { t.Helper(); return len(s.calls(t)) }

func (s *mcpStub) lastArgv(t *testing.T) []string {
	t.Helper()
	c := s.calls(t)
	if len(c) == 0 {
		return nil
	}
	return c[len(c)-1]
}

// serveTest serves newMux on a test server.
func serveTest(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(newMux())
	t.Cleanup(ts.Close)
	return ts
}

// connectMCP connects the SDK client to the /mcp route of ts.
func connectMCP(t *testing.T, ts *httptest.Server) *mcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	client := mcp.NewClient(&mcp.Implementation{Name: "bibliovera-test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", MaxRetries: -1}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// callToolErr calls a tool and returns its single text content. It does not
// use t, so it can run in a goroutine.
func callToolErr(cs *mcp.ClientSession, name string, args map[string]any) (text string, isError bool, structured bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", false, false, err
	}
	if len(res.Content) != 1 {
		return "", false, false, fmt.Errorf("%s: got %d content blocks, want 1", name, len(res.Content))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return "", false, false, fmt.Errorf("%s: content is %T, want *mcp.TextContent", name, res.Content[0])
	}
	return tc.Text, res.IsError, res.StructuredContent != nil, nil
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	text, isErr, structured, err := callToolErr(cs, name, args)
	if err != nil {
		t.Fatalf("%s %.80v: %v", name, args, err)
	}
	if structured {
		t.Errorf("%s: structuredContent is set; the JSON must be sent once, as text", name)
	}
	return text, isErr
}

func callErr(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	text, isErr := callTool(t, cs, name, args)
	if !isErr {
		t.Fatalf("%s %.80v: isError is false, text %.300q", name, args, text)
	}
	return text
}

// mcpResult is the envelope every tool returns.
type mcpResult struct {
	Notice       string            `json:"notice"`
	Status       string            `json:"status"`
	Sort         string            `json:"sort"`
	SortFallback string            `json:"sort_fallback"`
	MinWorks     *int              `json:"min_works"`
	MinPrior     *int              `json:"min_prior"`
	Window1      string            `json:"window1"`
	Window2      string            `json:"window2"`
	Requested    int               `json:"requested"`
	Returned     int               `json:"returned"`
	Truncated    *bool             `json:"truncated"`
	Rows         []json.RawMessage `json:"rows"`
}

func callOK(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (mcpResult, string) {
	t.Helper()
	text, isErr := callTool(t, cs, name, args)
	if isErr {
		t.Fatalf("%s %.80v: isError, text %q", name, args, text)
	}
	var res mcpResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("%s: result is not the JSON envelope: %v (%.300q)", name, err, text)
	}
	if res.Truncated == nil || res.Rows == nil {
		t.Fatalf("%s: envelope lacks truncated or rows: %.300q", name, text)
	}
	if !strings.HasPrefix(text, `{"notice":"`) {
		t.Errorf("%s: result does not start with {\"notice\": %.120q", name, text)
	}
	if strings.Contains(text, "\n") {
		t.Errorf("%s: result is not compact JSON: %.200q", name, text)
	}
	return res, text
}

func rowStrings(res mcpResult) []string {
	out := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		out[i] = string(r)
	}
	return out
}

// The notice sentences, written out here rather than taken from mcp.go so a
// change to either side fails a test.
const (
	wantNoticeMirror = "ℹ️ LOCAL MIRROR — rows come from a local OpenAlex mirror of Lancet journals that is refreshed periodically, not live data; counts are as of the last refresh. Tell the user."
	wantNoticeNone   = "ℹ️ NO RECORDS — nothing in the local mirror matched. This is not evidence that no such work exists."
	wantTailAuthors  = "Authors with fewer than min_works works in the mirror are left out."
	wantTailGrowth   = "Ranked by growth (recent_count minus prior_count), NOT by total output. Rows with low_base true have a small prior_count (below min_prior), so their growth is unreliable; they are listed last. recent_count counts works in the newest 5 publication years of the mirror and prior_count the 5 years before; the years themselves are not returned, and the newest year can be partial."
	wantTailDrift    = `Shares are fractions of the works in each window; delta_share = window2_share minus window1_share. A row with topic "" means works without a topic.`
	wantTailPairs    = "Pairs are author display names, not IDs. Both authors have at least one affiliation record in this mirror matching org; shared_works counts all works they share in this mirror, including works where neither lists that institution."
	wantFallback     = "Citation velocity is not available yet (yearly citation counts have not been loaded). Showing papers ranked by citations per year instead."
	wantUnsynced     = "4683 of 7997 matched works have no current yearly citation counts; they are listed last."
)

// Fixtures in the CLI's row shapes (thelancet-pp-cli internal/lancet
// queries.go; authors as the page reads them: strings or {name} objects).
const (
	fixtureWorks = `[` +
		`{"title":"Malaria &amp;amp; vaccines","doi":"10.1016/S0140-6736(24)00001-1","journal":"The Lancet","year":2024,"cited_by_count":0,"topic":"Malaria","pub_date":"2024-03-01","citations_per_year":0,"velocity":null,"citations_last_year":null,"acceleration":null,"fwci":1.50,"citation_normalized_percentile":null,"authors":["A One","B Two","C Three","D Four","E Five"]},` +
		`{"title":"T2","doi":"10.1/b","journal":"J","year":2021,"cited_by_count":12,"topic":"Malaria","pub_date":"2021-01-01","citations_per_year":2.40,"velocity":3.25,"citations_last_year":4,"acceleration":-0.5,"fwci":null,"citation_normalized_percentile":0.97,"authors":[{"name":"Ann Lee","id":"A1"},{"author_name":"Bob"},{"x":1},{"display_name":"Dee"}]},` +
		`{"title":"T3","doi":"10.1/c","journal":"J","year":2020,"cited_by_count":3,"topic":"","pub_date":"","citations_per_year":0.5,"velocity":0,"extra_metric":7},` +
		`{"title":"T4","doi":"10.1/d","journal":"J","year":2019,"cited_by_count":1,"topic":"X","pub_date":null,"citations_per_year":0.2,"authors":null}` +
		`]` + "\n"

	fixtureAuthors = `[` +
		`{"author_id":"A1","author_name":"X &amp;amp; Y","works":5,"total_citations":100,"avg_citations":20},` +
		`{"author_id":"A2","author_name":"Solo","works":1,"total_citations":90,"avg_citations":90},` +
		`{"author_id":"A3","author_name":"Edge","works":2,"total_citations":80,"avg_citations":40.0},` +
		`{"author_id":"A4","author_name":"Four","works":3,"total_citations":70,"avg_citations":23.333333333333332},` +
		`{"author_id":"A5","author_name":"Five","works":2,"total_citations":60,"avg_citations":30}` +
		`]` + "\n"

	fixtureGrowth = `[` +
		`{"institution":"Low A","recent_count":9,"prior_count":1,"growth":8},` +
		`{"institution":"Edge","recent_count":12,"prior_count":5,"growth":7},` +
		`{"institution":"Low B","recent_count":6,"prior_count":0,"growth":6},` +
		`{"institution":"High","recent_count":15,"prior_count":10,"growth":5}` +
		`]` + "\n"

	fixtureDrift = `[{"topic":"Malaria","window1_count":10,"window2_count":30,"window1_share":0.10,"window2_share":0.25,"delta_share":0.15},` +
		`{"topic":"","window1_count":5,"window2_count":2,"window1_share":0.05,"window2_share":0.0166,"delta_share":-0.0334}]` + "\n"

	fixturePairs = `[{"author_a":"A &amp; B","author_b":"C &lt;D&gt;","shared_works":7},{"author_a":"E","author_b":"F","shared_works":2}]` + "\n"
)

// toolCalls is one valid call per tool, for the tests that run all five.
var toolCalls = []struct {
	name    string
	args    map[string]any
	fixture string
}{
	{"search_papers", map[string]any{"topic": "malaria"}, fixtureWorks},
	{"rank_authors", map[string]any{}, fixtureAuthors},
	{"institution_growth", map[string]any{}, fixtureGrowth},
	{"topic_drift", map[string]any{"window1": "2015:2019", "window2": "2020:2024"}, fixtureDrift},
	{"collaboration_pairs", map[string]any{"org": "Oxford"}, fixturePairs},
}

// Exactly the five tools, read-only, closed-world, with the right fields.
func TestMCPListsFiveReadOnlyTools(t *testing.T) {
	useMCPStub(t, "[]", 0, "")
	cs := connectMCP(t, serveTest(t))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	type want struct{ required, props []string }
	wantTools := map[string]want{
		"search_papers":       {[]string{"topic"}, []string{"journal", "limit", "sort", "topic"}},
		"rank_authors":        {nil, []string{"institution", "journal", "limit", "min_works"}},
		"institution_growth":  {nil, []string{"journal", "limit", "min_prior"}},
		"topic_drift":         {[]string{"window1", "window2"}, []string{"journal", "top_n", "window1", "window2"}},
		"collaboration_pairs": {[]string{"org"}, []string{"limit", "org"}},
	}
	if len(res.Tools) != len(wantTools) {
		t.Fatalf("got %d tools, want %d", len(res.Tools), len(wantTools))
	}
	for _, tool := range res.Tools {
		w, ok := wantTools[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tool.Name)
			continue
		}
		a := tool.Annotations
		switch {
		case a == nil:
			t.Errorf("%s: no annotations", tool.Name)
		case !a.ReadOnlyHint, !a.IdempotentHint:
			t.Errorf("%s: readOnlyHint=%v idempotentHint=%v, want both true", tool.Name, a.ReadOnlyHint, a.IdempotentHint)
		case a.DestructiveHint == nil || *a.DestructiveHint:
			t.Errorf("%s: destructiveHint is not false", tool.Name)
		case a.OpenWorldHint == nil || *a.OpenWorldHint:
			t.Errorf("%s: openWorldHint is not false (the tools read only the local mirror)", tool.Name)
		}
		if tool.OutputSchema != nil {
			t.Errorf("%s: has an outputSchema; the result must not be duplicated as structuredContent", tool.Name)
		}
		b, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("%s: marshal schema: %v", tool.Name, err)
		}
		var schema struct {
			Required   []string `json:"required"`
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatalf("%s: read schema: %v", tool.Name, err)
		}
		got := append([]string(nil), schema.Required...)
		sort.Strings(got)
		if len(got) != len(w.required) || (len(got) > 0 && !reflect.DeepEqual(got, w.required)) {
			t.Errorf("%s: required = %v, want %v", tool.Name, schema.Required, w.required)
		}
		var props []string
		for k := range schema.Properties {
			props = append(props, k)
		}
		sort.Strings(props)
		if !reflect.DeepEqual(props, w.props) {
			t.Errorf("%s: properties = %v, want %v", tool.Name, props, w.props)
		}
		if tool.Name == "search_papers" {
			if e := schema.Properties["sort"].Enum; !reflect.DeepEqual(e, []string{"citations", "date", "per-year", "velocity"}) {
				t.Errorf("search_papers: sort enum = %v", e)
			}
		}
	}
}

// The server instructions and the descriptions carry what Claude must know.
func TestMCPInstructionsAndDescriptions(t *testing.T) {
	useMCPStub(t, "[]", 0, "")
	cs := connectMCP(t, serveTest(t))
	ins := cs.InitializeResult().Instructions
	for _, w := range []string{"Bibliovera", "local OpenAlex mirror", "Lancet", "not live", "notice", "read it first", `"none"`, "not proof", "RESULTS CUT", "incomplete", "server busy, retry shortly", "wait a few seconds"} {
		if !strings.Contains(ins, w) {
			t.Errorf("instructions do not contain %q: %q", w, ins)
		}
	}
	if name := cs.InitializeResult().ServerInfo.Name; name != "bibliovera" {
		t.Errorf("server name %q, want bibliovera", name)
	}
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"search_papers":       {"local mirror", "authors", "author_count", "velocity", "per-year", "up to 100"},
		"rank_authors":        {"min_works", "up to 100", "cannot filter by topic"},
		"institution_growth":  {"recent_count minus prior_count", "NOT by total output", "low_base", "up to 200", "newest 5 publication years"},
		"topic_drift":         {"YYYY:YYYY", "delta_share", "window2_share minus window1_share", "up to 40"},
		"collaboration_pairs": {"display names", "shared_works", "up to 100", "at least one affiliation"},
	}
	for _, tool := range res.Tools {
		for _, w := range append(want[tool.Name], `"notice"`, "server busy, retry shortly") {
			if !strings.Contains(tool.Description, w) {
				t.Errorf("%s description does not contain %q: %q", tool.Name, w, tool.Description)
			}
		}
	}
}

// Each tool runs exactly the argv the design names, with trimmed input.
func TestMCPArgv(t *testing.T) {
	cases := []struct {
		name, tool string
		args       map[string]any
		want       []string
		requested  int
	}{
		{"search default", "search_papers", map[string]any{"topic": " malaria "},
			[]string{"curate", "--topic", "malaria", "--json", "--db", "data.db", "--limit", "25", "--data-source", "local", "--sort", "citations"}, 25},
		{"search all", "search_papers", map[string]any{"topic": "malaria", "journal": " lancet ", "sort": "date", "limit": 7},
			[]string{"curate", "--topic", "malaria", "--json", "--db", "data.db", "--limit", "7", "--data-source", "local", "--journal", "lancet", "--sort", "date"}, 7},
		{"search per-year", "search_papers", map[string]any{"topic": "malaria", "sort": "per-year", "limit": 100},
			[]string{"curate", "--topic", "malaria", "--json", "--db", "data.db", "--limit", "100", "--data-source", "local", "--sort", "per-year"}, 100},
		{"search velocity", "search_papers", map[string]any{"topic": "malaria", "sort": "velocity", "limit": 1},
			[]string{"curate", "--topic", "malaria", "--json", "--db", "data.db", "--limit", "1", "--data-source", "local", "--sort", "velocity"}, 1},
		{"authors default", "rank_authors", map[string]any{},
			[]string{"rank-authors", "--json", "--db", "data.db", "--limit", "125"}, 25},
		{"authors all", "rank_authors", map[string]any{"institution": " Oxford ", "journal": "lancet", "limit": 4, "min_works": 1},
			[]string{"rank-authors", "--json", "--db", "data.db", "--institution", "Oxford", "--journal", "lancet", "--limit", "20"}, 4},
		{"authors max", "rank_authors", map[string]any{"limit": 100},
			[]string{"rank-authors", "--json", "--db", "data.db", "--limit", "500"}, 100},
		{"growth default", "institution_growth", map[string]any{},
			[]string{"affiliation-growth", "--json", "--db", "data.db", "--limit", "25"}, 25},
		{"growth all", "institution_growth", map[string]any{"journal": "lancet", "limit": 200, "min_prior": 0},
			[]string{"affiliation-growth", "--json", "--db", "data.db", "--journal", "lancet", "--limit", "200"}, 200},
		{"drift default", "topic_drift", map[string]any{"window1": "2015:2019", "window2": " 2020:2024 "},
			[]string{"drift", "--json", "--db", "data.db", "--window1", "2015:2019", "--window2", "2020:2024", "--top-n", "15"}, 15},
		{"drift all", "topic_drift", map[string]any{"window1": "2000:2000", "window2": "2001:2010", "top_n": 40, "journal": "lancet"},
			[]string{"drift", "--json", "--db", "data.db", "--window1", "2000:2000", "--window2", "2001:2010", "--top-n", "40", "--journal", "lancet"}, 40},
		{"pairs default", "collaboration_pairs", map[string]any{"org": " Oxford "},
			[]string{"mesh", "--json", "--db", "data.db", "--org", "Oxford", "--limit", "25"}, 25},
		{"pairs max", "collaboration_pairs", map[string]any{"org": "Oxford", "limit": 100},
			[]string{"mesh", "--json", "--db", "data.db", "--org", "Oxford", "--limit", "100"}, 100},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stub := useMCPStub(t, "[]\n", 0, "")
			cs := connectMCP(t, serveTest(t))
			res, _ := callOK(t, cs, c.tool, c.args)
			if got := stub.calls(t); len(got) != 1 || !reflect.DeepEqual(got[0], c.want) {
				t.Errorf("argv = %q, want exactly one run %q", got, c.want)
			}
			if res.Requested != c.requested {
				t.Errorf("requested = %d, want %d", res.Requested, c.requested)
			}
		})
	}
}

// Invalid input is a tool error naming only the field, and no CLI runs.
func TestMCPInvalidInputStartsNoProcess(t *testing.T) {
	stub := useMCPStub(t, "[]\n", 0, "")
	cs := connectMCP(t, serveTest(t))
	text := func(field string, max int) string {
		return fmt.Sprintf("invalid argument: %s must be 1..%d characters, no control characters, not starting with '-'", field, max)
	}
	num := func(field string, lo, hi int) string {
		return fmt.Sprintf("invalid argument: %s must be %d..%d", field, lo, hi)
	}
	window := func(field string) string {
		return "invalid argument: " + field + " must be YYYY:YYYY, for example 2015:2019"
	}
	long := func(n int) string { return strings.Repeat("é", n) }
	w := map[string]any{"window1": "2015:2019", "window2": "2020:2024"}
	with := func(base map[string]any, k string, v any) map[string]any {
		m := map[string]any{k: v}
		for bk, bv := range base {
			if bk != k {
				m[bk] = bv
			}
		}
		return m
	}
	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"search_papers", map[string]any{"topic": ""}, text("topic", 200)},
		{"search_papers", map[string]any{"topic": "   "}, text("topic", 200)},
		{"search_papers", map[string]any{"topic": "-x"}, text("topic", 200)},
		{"search_papers", map[string]any{"topic": " --help"}, text("topic", 200)},
		{"search_papers", map[string]any{"topic": long(201)}, text("topic", 200)},
		{"search_papers", map[string]any{"topic": "a\x00b"}, text("topic", 200)},
		{"search_papers", map[string]any{"topic": "a\nb"}, text("topic", 200)},
		{"search_papers", map[string]any{"topic": "a\xc2\x85b"}, text("topic", 200)},
		{"search_papers", map[string]any{"topic": "x", "journal": long(101)}, text("journal", 100)},
		{"search_papers", map[string]any{"topic": "x", "journal": "a\tb"}, text("journal", 100)},
		{"search_papers", map[string]any{"topic": "x", "journal": "-j"}, text("journal", 100)},
		{"search_papers", map[string]any{"topic": "x", "limit": 0}, num("limit", 1, 100)},
		{"search_papers", map[string]any{"topic": "x", "limit": 101}, num("limit", 1, 100)},
		{"search_papers", map[string]any{"topic": "x", "limit": -1}, num("limit", 1, 100)},
		{"rank_authors", map[string]any{"institution": long(201)}, text("institution", 200)},
		{"rank_authors", map[string]any{"institution": "a\x1bb"}, text("institution", 200)},
		{"rank_authors", map[string]any{"journal": long(101)}, text("journal", 100)},
		{"rank_authors", map[string]any{"min_works": 0}, num("min_works", 1, 10)},
		{"rank_authors", map[string]any{"min_works": 11}, num("min_works", 1, 10)},
		{"rank_authors", map[string]any{"limit": 0}, num("limit", 1, 100)},
		{"rank_authors", map[string]any{"limit": 101}, num("limit", 1, 100)},
		{"institution_growth", map[string]any{"journal": "a\x7fb"}, text("journal", 100)},
		{"institution_growth", map[string]any{"min_prior": -1}, num("min_prior", 0, 20)},
		{"institution_growth", map[string]any{"min_prior": 21}, num("min_prior", 0, 20)},
		{"institution_growth", map[string]any{"limit": 0}, num("limit", 1, 200)},
		{"institution_growth", map[string]any{"limit": 201}, num("limit", 1, 200)},
		{"topic_drift", with(w, "window1", ""), window("window1")},
		{"topic_drift", with(w, "window1", "2015-2019"), window("window1")},
		{"topic_drift", with(w, "window1", "2019:2015"), window("window1")},
		{"topic_drift", with(w, "window1", "15:19"), window("window1")},
		{"topic_drift", with(w, "window1", "1899:1950"), window("window1")},
		{"topic_drift", with(w, "window2", "2020:2024:2025"), window("window2")},
		{"topic_drift", with(w, "window2", "-2020:2024"), window("window2")},
		{"topic_drift", with(w, "top_n", 0), num("top_n", 1, 40)},
		{"topic_drift", with(w, "top_n", 41), num("top_n", 1, 40)},
		{"topic_drift", with(w, "journal", long(101)), text("journal", 100)},
		{"collaboration_pairs", map[string]any{"org": ""}, text("org", 200)},
		{"collaboration_pairs", map[string]any{"org": "  "}, text("org", 200)},
		{"collaboration_pairs", map[string]any{"org": "-o"}, text("org", 200)},
		{"collaboration_pairs", map[string]any{"org": long(201)}, text("org", 200)},
		{"collaboration_pairs", map[string]any{"org": "a\rb"}, text("org", 200)},
		{"collaboration_pairs", map[string]any{"org": "Oxford", "limit": 0}, num("limit", 1, 100)},
		{"collaboration_pairs", map[string]any{"org": "Oxford", "limit": 101}, num("limit", 1, 100)},
	}
	for _, c := range cases {
		if got := callErr(t, cs, c.tool, c.args); got != c.want {
			t.Errorf("%s %.60q: error %q, want %q", c.tool, c.args, got, c.want)
		}
	}
	// Schema-level refusals: a missing required field and a sort outside the
	// enum are refused by the SDK before the tool runs; the message names the
	// field.
	for _, c := range []struct {
		tool  string
		args  map[string]any
		field string
	}{
		{"search_papers", map[string]any{}, "topic"},
		{"search_papers", map[string]any{"topic": "x", "sort": "bogus"}, "sort"},
		{"topic_drift", map[string]any{"window1": "2015:2019"}, "window2"},
		{"collaboration_pairs", map[string]any{}, "org"},
	} {
		if got := callErr(t, cs, c.tool, c.args); !strings.Contains(got, c.field) {
			t.Errorf("%s %.60v: error %q does not name %q", c.tool, c.args, got, c.field)
		}
	}
	if n := stub.count(t); n != 0 {
		t.Fatalf("invalid input started %d CLI run(s), want 0", n)
	}

	// Positive controls: the limits themselves run the CLI once each.
	controls := []struct {
		tool string
		args map[string]any
		argi int
		want string
	}{
		{"search_papers", map[string]any{"topic": long(200)}, 2, long(200)},
		{"search_papers", map[string]any{"topic": "x", "journal": long(100)}, 11, long(100)},
		{"rank_authors", map[string]any{"institution": long(200), "min_works": 10}, 5, long(200)},
		{"institution_growth", map[string]any{"min_prior": 20}, 5, "25"},
		{"topic_drift", map[string]any{"window1": "1900:1900", "window2": "2100:2100", "top_n": 1}, 5, "1900:1900"},
		{"collaboration_pairs", map[string]any{"org": long(200), "limit": 1}, 5, long(200)},
	}
	for i, c := range controls {
		callOK(t, cs, c.tool, c.args)
		if n := stub.count(t); n != i+1 {
			t.Fatalf("control %s: %d runs, want %d", c.tool, n, i+1)
		}
		if got := stub.lastArgv(t); len(got) <= c.argi || got[c.argi] != c.want {
			t.Errorf("control %s: argv %q, want %q at %d", c.tool, got, c.want, c.argi)
		}
	}
}

// search_papers slims each row: nulls dropped, zeros kept, numbers exactly as
// the CLI printed them, a fixed field order, the first three author names and
// author_count.
func TestMCPSearchSlimRows(t *testing.T) {
	useMCPStub(t, fixtureWorks, 0, "")
	cs := connectMCP(t, serveTest(t))
	res, text := callOK(t, cs, "search_papers", map[string]any{"topic": "malaria"})
	want := []string{
		`{"title":"Malaria &amp; vaccines","doi":"10.1016/S0140-6736(24)00001-1","journal":"The Lancet","year":2024,"pub_date":"2024-03-01","cited_by_count":0,"citations_per_year":0,"topic":"Malaria","fwci":1.50,"authors":["A One","B Two","C Three"],"author_count":5}`,
		`{"title":"T2","doi":"10.1/b","journal":"J","year":2021,"pub_date":"2021-01-01","cited_by_count":12,"citations_per_year":2.40,"topic":"Malaria","velocity":3.25,"citations_last_year":4,"acceleration":-0.5,"citation_normalized_percentile":0.97,"authors":["Ann Lee","Bob","Dee"],"author_count":4}`,
		`{"title":"T3","doi":"10.1/c","journal":"J","year":2020,"pub_date":"","cited_by_count":3,"citations_per_year":0.5,"topic":"","velocity":0,"extra_metric":7}`,
		`{"title":"T4","doi":"10.1/d","journal":"J","year":2019,"cited_by_count":1,"citations_per_year":0.2,"topic":"X"}`,
	}
	if got := rowStrings(res); !reflect.DeepEqual(got, want) {
		t.Errorf("rows\n got %q\nwant %q", got, want)
	}
	head := `{"notice":"` + wantNoticeMirror + `","status":"ok","sort":"citations","requested":25,"returned":4,"truncated":false,"rows":[`
	if !strings.HasPrefix(text, head) {
		t.Errorf("envelope head\n got %.400s\nwant %s", text, head)
	}
	if strings.Contains(text, "null") {
		t.Errorf("a null field survived: %s", text)
	}
}

// rank_authors keeps authors with works >= min_works, cut to limit, rows as
// the CLI printed them.
func TestMCPRankAuthors(t *testing.T) {
	for _, c := range []struct {
		name string
		args map[string]any
		ids  []string
		min  int
	}{
		{"default min_works 2, limit cut", map[string]any{"limit": 2}, []string{"A1", "A3"}, 2},
		{"min_works 3", map[string]any{"min_works": 3}, []string{"A1", "A4"}, 3},
		{"min_works 1 keeps all", map[string]any{"min_works": 1}, []string{"A1", "A2", "A3", "A4", "A5"}, 1},
		{"edge works == min_works kept", map[string]any{}, []string{"A1", "A3", "A4", "A5"}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			useMCPStub(t, fixtureAuthors, 0, "")
			cs := connectMCP(t, serveTest(t))
			res, _ := callOK(t, cs, "rank_authors", c.args)
			var ids []string
			for _, r := range res.Rows {
				var row struct {
					ID string `json:"author_id"`
				}
				_ = json.Unmarshal(r, &row)
				ids = append(ids, row.ID)
			}
			if !reflect.DeepEqual(ids, c.ids) {
				t.Errorf("author ids %v, want %v", ids, c.ids)
			}
			if res.Returned != len(c.ids) || res.MinWorks == nil || *res.MinWorks != c.min {
				t.Errorf("returned %d min_works %v, want %d and %d", res.Returned, res.MinWorks, len(c.ids), c.min)
			}
			if res.Notice != wantNoticeMirror+" "+wantTailAuthors {
				t.Errorf("notice %q", res.Notice)
			}
		})
	}
	t.Run("row as printed", func(t *testing.T) {
		useMCPStub(t, fixtureAuthors, 0, "")
		cs := connectMCP(t, serveTest(t))
		res, _ := callOK(t, cs, "rank_authors", map[string]any{"limit": 3})
		want := []string{
			`{"author_id":"A1","author_name":"X &amp; Y","works":5,"total_citations":100,"avg_citations":20}`,
			`{"author_id":"A3","author_name":"Edge","works":2,"total_citations":80,"avg_citations":40.0}`,
			`{"author_id":"A4","author_name":"Four","works":3,"total_citations":70,"avg_citations":23.333333333333332}`,
		}
		if got := rowStrings(res); !reflect.DeepEqual(got, want) {
			t.Errorf("rows\n got %q\nwant %q", got, want)
		}
	})
}

// institution_growth flags every row with low_base and lists the low-base
// rows last; prior_count == min_prior is not low base.
func TestMCPInstitutionGrowth(t *testing.T) {
	for _, c := range []struct {
		name     string
		args     map[string]any
		want     []string
		minPrior int
	}{
		{"default min_prior 5", map[string]any{}, []string{
			`{"institution":"Edge","recent_count":12,"prior_count":5,"growth":7,"low_base":false}`,
			`{"institution":"High","recent_count":15,"prior_count":10,"growth":5,"low_base":false}`,
			`{"institution":"Low A","recent_count":9,"prior_count":1,"growth":8,"low_base":true}`,
			`{"institution":"Low B","recent_count":6,"prior_count":0,"growth":6,"low_base":true}`,
		}, 5},
		{"min_prior 0 keeps the CLI order", map[string]any{"min_prior": 0}, []string{
			`{"institution":"Low A","recent_count":9,"prior_count":1,"growth":8,"low_base":false}`,
			`{"institution":"Edge","recent_count":12,"prior_count":5,"growth":7,"low_base":false}`,
			`{"institution":"Low B","recent_count":6,"prior_count":0,"growth":6,"low_base":false}`,
			`{"institution":"High","recent_count":15,"prior_count":10,"growth":5,"low_base":false}`,
		}, 0},
		{"min_prior 6", map[string]any{"min_prior": 6}, []string{
			`{"institution":"High","recent_count":15,"prior_count":10,"growth":5,"low_base":false}`,
			`{"institution":"Low A","recent_count":9,"prior_count":1,"growth":8,"low_base":true}`,
			`{"institution":"Edge","recent_count":12,"prior_count":5,"growth":7,"low_base":true}`,
			`{"institution":"Low B","recent_count":6,"prior_count":0,"growth":6,"low_base":true}`,
		}, 6},
	} {
		t.Run(c.name, func(t *testing.T) {
			useMCPStub(t, fixtureGrowth, 0, "")
			cs := connectMCP(t, serveTest(t))
			res, _ := callOK(t, cs, "institution_growth", c.args)
			if got := rowStrings(res); !reflect.DeepEqual(got, c.want) {
				t.Errorf("rows\n got %q\nwant %q", got, c.want)
			}
			if res.MinPrior == nil || *res.MinPrior != c.minPrior {
				t.Errorf("min_prior %v, want %d", res.MinPrior, c.minPrior)
			}
			if res.Notice != wantNoticeMirror+" "+wantTailGrowth {
				t.Errorf("notice %q", res.Notice)
			}
		})
	}
}

// topic_drift and collaboration_pairs pass the rows through as printed.
func TestMCPDriftAndPairsRows(t *testing.T) {
	t.Run("drift", func(t *testing.T) {
		useMCPStub(t, fixtureDrift, 0, "")
		cs := connectMCP(t, serveTest(t))
		res, _ := callOK(t, cs, "topic_drift", map[string]any{"window1": "2015:2019", "window2": "2020:2024"})
		want := []string{
			`{"topic":"Malaria","window1_count":10,"window2_count":30,"window1_share":0.10,"window2_share":0.25,"delta_share":0.15}`,
			`{"topic":"","window1_count":5,"window2_count":2,"window1_share":0.05,"window2_share":0.0166,"delta_share":-0.0334}`,
		}
		if got := rowStrings(res); !reflect.DeepEqual(got, want) {
			t.Errorf("rows\n got %q\nwant %q", got, want)
		}
		if res.Window1 != "2015:2019" || res.Window2 != "2020:2024" {
			t.Errorf("windows %q %q", res.Window1, res.Window2)
		}
		if res.Notice != wantNoticeMirror+" "+wantTailDrift {
			t.Errorf("notice %q", res.Notice)
		}
	})
	t.Run("pairs", func(t *testing.T) {
		useMCPStub(t, fixturePairs, 0, "")
		cs := connectMCP(t, serveTest(t))
		res, text := callOK(t, cs, "collaboration_pairs", map[string]any{"org": "Oxford"})
		want := []string{
			`{"author_a":"A & B","author_b":"C <D>","shared_works":7}`,
			`{"author_a":"E","author_b":"F","shared_works":2}`,
		}
		if got := rowStrings(res); !reflect.DeepEqual(got, want) {
			t.Errorf("rows\n got %q\nwant %q", got, want)
		}
		if res.Notice != wantNoticeMirror+" "+wantTailPairs {
			t.Errorf("notice %q", res.Notice)
		}
		// Entities are decoded once by runCLI and written as UTF-8 text, not
		// as JSON escapes.
		if strings.Contains(text, jsonEsc("0026")) || strings.Contains(text, jsonEsc("003c")) {
			t.Errorf("result carries JSON escapes for & or <: %s", text)
		}
	})
}

// The CLI prints [] for no match: every tool answers status none.
func TestMCPNoneStatus(t *testing.T) {
	for _, tc := range toolCalls {
		t.Run(tc.name, func(t *testing.T) {
			useMCPStub(t, "[]\n", 0, "")
			cs := connectMCP(t, serveTest(t))
			res, text := callOK(t, cs, tc.name, tc.args)
			if res.Status != "none" || res.Notice != wantNoticeNone {
				t.Errorf("status %q notice %q, want none %q", res.Status, res.Notice, wantNoticeNone)
			}
			if !strings.HasSuffix(text, `"returned":0,"truncated":false,"rows":[]}`) {
				t.Errorf("no-match envelope tail: %s", text)
			}
		})
	}
	t.Run("rank_authors all filtered out", func(t *testing.T) {
		useMCPStub(t, fixtureAuthors, 0, "")
		cs := connectMCP(t, serveTest(t))
		res, _ := callOK(t, cs, "rank_authors", map[string]any{"min_works": 10})
		if res.Status != "none" || res.Returned != 0 {
			t.Errorf("status %q returned %d, want none 0", res.Status, res.Returned)
		}
	})
}

// Every tool answers status ok with rows, notice first.
func TestMCPOkStatusAndNoticeFirst(t *testing.T) {
	for _, tc := range toolCalls {
		t.Run(tc.name, func(t *testing.T) {
			useMCPStub(t, tc.fixture, 0, "")
			cs := connectMCP(t, serveTest(t))
			res, text := callOK(t, cs, tc.name, tc.args)
			if res.Status != "ok" || res.Returned == 0 || res.Returned != len(res.Rows) || *res.Truncated {
				t.Errorf("status %q returned %d rows %d truncated %v", res.Status, res.Returned, len(res.Rows), *res.Truncated)
			}
			if !strings.HasPrefix(res.Notice, wantNoticeMirror) {
				t.Errorf("notice %q does not start with the mirror notice", res.Notice)
			}
			if !strings.Contains(text, "ℹ️") {
				t.Errorf("emoji is not UTF-8 in %.120q", text)
			}
		})
	}
}

// sort=velocity: the fallback to per-year and the unsynced notice, as on the
// web page.
func TestMCPSearchVelocity(t *testing.T) {
	const perYear = `[{"title":"P","doi":"10.1/p","journal":"J","year":2020,"cited_by_count":4,"topic":"T","pub_date":"","citations_per_year":1.5}]` + "\n"
	t.Run("fallback", func(t *testing.T) {
		stub := useMCPStub(t, perYear, 0, "")
		t.Setenv("BIBLIOVERA_MCP_STUB_VELOCITY", "refresh")
		cs := connectMCP(t, serveTest(t))
		captureLog(t)
		res, text := callOK(t, cs, "search_papers", map[string]any{"topic": "malaria", "sort": "velocity"})
		if res.Sort != "per-year" || res.SortFallback != "per-year" {
			t.Errorf("sort %q sort_fallback %q, want per-year per-year", res.Sort, res.SortFallback)
		}
		if res.Notice != wantNoticeMirror+" "+wantFallback {
			t.Errorf("notice %q", res.Notice)
		}
		if !strings.Contains(text, `"status":"ok","sort":"per-year","sort_fallback":"per-year","requested":25,`) {
			t.Errorf("envelope fields: %.400s", text)
		}
		calls := stub.calls(t)
		if len(calls) != 2 || calls[0][len(calls[0])-1] != "velocity" || calls[1][len(calls[1])-1] != "per-year" {
			t.Errorf("runs %q, want velocity then per-year", calls)
		}
		if strings.Contains(text, "thelancet-pp-cli refresh") {
			t.Errorf("stderr reached the result: %s", text)
		}
	})
	t.Run("unsynced notice", func(t *testing.T) {
		useMCPStub(t, perYear, 0, "")
		t.Setenv("BIBLIOVERA_MCP_STUB_VELOCITY", "partial")
		cs := connectMCP(t, serveTest(t))
		captureLog(t)
		res, text := callOK(t, cs, "search_papers", map[string]any{"topic": "malaria", "sort": "velocity"})
		if res.Sort != "velocity" || res.SortFallback != "" {
			t.Errorf("sort %q sort_fallback %q, want velocity and none", res.Sort, res.SortFallback)
		}
		if res.Notice != wantNoticeMirror+" "+wantUnsynced {
			t.Errorf("notice %q", res.Notice)
		}
		if strings.Contains(text, "sort_fallback") {
			t.Errorf("sort_fallback present without a fallback: %s", text)
		}
	})
	t.Run("none after fallback keeps the sort note", func(t *testing.T) {
		useMCPStub(t, "[]\n", 0, "")
		t.Setenv("BIBLIOVERA_MCP_STUB_VELOCITY", "refresh")
		cs := connectMCP(t, serveTest(t))
		captureLog(t)
		res, _ := callOK(t, cs, "search_papers", map[string]any{"topic": "malaria", "sort": "velocity"})
		if res.Status != "none" || res.Notice != wantNoticeNone+" "+wantFallback {
			t.Errorf("status %q notice %q", res.Status, res.Notice)
		}
	})
	t.Run("other failure", func(t *testing.T) {
		useMCPStub(t, perYear, 1, "SECRET-VELOCITY-FAIL database is locked")
		cs := connectMCP(t, serveTest(t))
		captureLog(t)
		if got := callErr(t, cs, "search_papers", map[string]any{"topic": "malaria", "sort": "velocity"}); got != "analysis failed" {
			t.Errorf("error %q, want \"analysis failed\"", got)
		}
	})
}

// A failed or unusable CLI run is the fixed "analysis failed"; nothing the
// stub wrote reaches the client, and stderr stays in the log.
func TestMCPCLIFailureIsFixedMessage(t *testing.T) {
	const marker = "SECRET-STDERR-MARKER /root/.config/openalex.toml"
	for _, tc := range toolCalls {
		t.Run(tc.name+" exit 1", func(t *testing.T) {
			useMCPStub(t, "SECRET-STDOUT-MARKER\n", 1, marker)
			cs := connectMCP(t, serveTest(t))
			logs := captureLog(t)
			got := callErr(t, cs, tc.name, tc.args)
			if got != "analysis failed" {
				t.Errorf("error %q, want \"analysis failed\"", got)
			}
			if strings.Contains(got, "SECRET") || strings.Contains(got, "/root") {
				t.Errorf("error leaks CLI output: %q", got)
			}
			if !strings.Contains(logs.String(), "SECRET-STDERR-MARKER") {
				t.Errorf("stderr is not in the server log: %q", logs.String())
			}
		})
	}
	for _, out := range []string{"SECRET-GARBAGE not JSON\n", `{"SECRET-GARBAGE":true}`, `[1,2]`, `["x"]`} {
		t.Run(fmt.Sprintf("output %.20q", out), func(t *testing.T) {
			useMCPStub(t, out, 0, "")
			cs := connectMCP(t, serveTest(t))
			captureLog(t)
			for _, tc := range toolCalls {
				if got := callErr(t, cs, tc.name, tc.args); got != "analysis failed" {
					t.Errorf("%s: error %q, want \"analysis failed\"", tc.name, got)
				}
			}
		})
	}
	t.Run("stdout over the cap", func(t *testing.T) {
		useMCPStub(t, fixtureWorks, 0, "")
		old := cliStdoutCap
		cliStdoutCap = 16
		t.Cleanup(func() { cliStdoutCap = old })
		cs := connectMCP(t, serveTest(t))
		captureLog(t)
		if got := callErr(t, cs, "search_papers", map[string]any{"topic": "malaria"}); got != "analysis failed" {
			t.Errorf("error %q, want \"analysis failed\"", got)
		}
	})
}

// The error mapping for what a stub cannot produce: a stopped request and a
// full shared CLI semaphore.
func TestMCPCLIErrorMapping(t *testing.T) {
	captureLog(t)
	cases := []struct {
		err  error
		want string
	}{
		{errCLIBusy, "server busy, retry shortly"},
		{context.Canceled, "request stopped, try again"},
		{context.DeadlineExceeded, "request stopped, try again"},
		{fmt.Errorf("wrapped: %w", context.Canceled), "request stopped, try again"},
		{cliFailure{stderr: "SECRET"}, "analysis failed"},
		{errOutputTooLarge, "analysis failed"},
		{errors.New("CLI returned non-JSON output"), "analysis failed"},
	}
	for _, c := range cases {
		if got := mcpCLIError(context.Background(), c.err); got == nil || got.Error() != c.want {
			t.Errorf("mcpCLIError(%v) = %v, want %q", c.err, got, c.want)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := mcpCLIError(ctx, cliFailure{}); got == nil || got.Error() != "request stopped, try again" {
		t.Errorf("with a cancelled request: %v, want \"request stopped, try again\"", got)
	}
}

// A browser POST from another origin is refused before the SDK.
func TestMCPCrossOriginPostIsRefused(t *testing.T) {
	stub := useMCPStub(t, "[]", 0, "")
	ts := serveTest(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"collaboration_pairs","arguments":{"org":"Oxford"}}}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status %d, want 403", resp.StatusCode)
	}
	if n := stub.count(t); n != 0 {
		t.Errorf("a refused request ran the CLI %d time(s)", n)
	}
}

// A body over 64 KiB is refused with 413; one just under is read.
func TestMCPBodyOver64KiBIsRefused(t *testing.T) {
	stub := useMCPStub(t, "[]", 0, "")
	ts := serveTest(t)
	post := func(pad int) (int, string) {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"collaboration_pairs","arguments":{"org":"` + strings.Repeat("x", pad) + `"}}}`
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, b := post(64 << 10); code != http.StatusRequestEntityTooLarge {
		t.Errorf("65 KiB body: status %d, want 413; body %.200q", code, b)
	}
	// Control: 60 KiB is read and reaches the tool, which refuses the org.
	if code, b := post(60 << 10); code != http.StatusOK || !strings.Contains(b, "invalid argument: org") {
		t.Errorf("60 KiB body: status %d body %.200q, want 200 and the org refusal", code, b)
	}
	if n := stub.count(t); n != 0 {
		t.Errorf("CLI runs %d, want 0", n)
	}
}
