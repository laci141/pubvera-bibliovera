package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The /mcp endpoint lets Claude (claude.ai, the desktop app, the mobile apps)
// call five of the analyses the web page offers, as MCP tools. Same design as
// pubvera-retractis' mcp.go (main dfa87b8).
//
// Tools (all read-only: they only read the local mirror through the analytics
// CLI and change nothing anywhere):
//
//   - search_papers {topic, journal, sort, limit}: `curate`, the same argv
//     as /curate, with --data-source local. sort=velocity goes through
//     runCurateVelocity, the same fallback to per-year as the page. Rows are
//     slimmed (see mcpSlimWork).
//   - rank_authors {institution, journal, min_works, limit}: `rank-authors`
//     with --limit min(limit*5, 500), then the min_works filter and the cut to
//     limit, as /authors.
//   - institution_growth {journal, min_prior, limit}: `affiliation-growth`,
//     with low_base on every row and the low-base rows last, as /affiliations.
//     years and threshold are not offered: what they change was not measured.
//   - topic_drift {window1, window2, top_n, journal}: `drift`, as /drift.
//   - collaboration_pairs {org, limit}: `mesh`, as /mesh.
//
// Every result is one compact JSON text {"notice", "status", ...tool fields,
// "returned", "truncated", "rows"}; status is ok or none (the CLI prints []
// for no match).
//
// Every CLI run goes through runCLI: the same four shared slots (cliSem), the
// analytics deadline, the same log line, stderr kept in the log, and HTML
// entities in display fields decoded exactly once (decodeEntities). This file
// reads no environment variable and no config file itself; the argv carries
// --db dbPath(), as every web handler's does.
//
// Cost (measured 2026-12-02 with the real CLI on the server's data.db):
//
//   - curate 25 rows: 18,384 B, 0.35 s; 100 rows: 69,520 B. Slimmed: 25 rows
//     8,922 B, 100 rows 35,243 B.
//   - rank-authors --limit 125: 20,048 B, 2.5 s; --limit 500: 79,299 B.
//   - affiliation-growth --limit 500: 62,282 B, about 2.4 s.
//   - drift --top-n 40: 9,337 B, 0.36 s. mesh --limit 500: 50,582 B, 2.5 s.
//   - 2 parallel rank-authors: 2.9 s in all; 4 parallel: 5.4 s (2 cores).
//   - None of the runs wrote an OpenAlex quota or network warning: these
//     commands read only the local DB, so there is no token bucket here.
//
// Why one slot: a heavy run takes about 2.5 s of one of the host's two cores.
// With mcpSlots = 1, /mcp holds at most one of the four shared CLI slots, so
// the web page keeps at least three. Cloudflare already limits each IP.
//
// Byte budget: a result is at most mcpResultBudget bytes, notice included.
// Rows are dropped from the end until it fits; the notice says so
// (⚠️ RESULTS CUT) and truncated is true. At the tools' maximum limits the
// measured outputs stay under it, so the cut should be rare.
//
// Transport choices, all set in newMCPHandler: Stateless (no Mcp-Session-Id,
// nothing kept between calls), JSONResponse (application/json, never a
// stream), MaxRequestBodyBytes 64 KiB, PropagateRequestCancellation.
//
// Access control is NOT in this file: Caddy admits /mcp only from Anthropic's
// egress range (configured outside this repo). What this file adds, in the
// order a call meets them: input validation, one MCP run at a time (mcpSem),
// a byte budget per result, and cross-origin protection against browsers.

// mcpSlots is how many MCP tool calls may run at once. One: see above. The run
// then also takes one of the four shared CLI slots in runCLI.
const mcpSlots = 1

// mcpSem is the MCP slot. A call that finds it taken waits up to mcpSlotWait
// (a judgement, about two heavy runs; a var so tests can shorten it) and then
// fails as busy.
var (
	mcpSem      = make(chan struct{}, mcpSlots)
	mcpSlotWait = 6 * time.Second
)

// mcpResultBudget caps the bytes of one tool result: the whole marshalled
// envelope, notice included.
const mcpResultBudget = 80000

// Argument ranges. Text caps reuse the web's maxNameChars (topic,
// institution, org) and maxJournalChars.
const (
	mcpDefaultLimit    = 25
	mcpMaxLimit        = 100 // search_papers, rank_authors, collaboration_pairs
	mcpMaxGrowthLimit  = 200
	mcpDefaultTopN     = 15
	mcpMaxTopN         = 40
	mcpDefaultMinWorks = 2
	mcpMaxMinWorks     = 10
	mcpDefaultMinPrior = 5
	mcpMaxMinPrior     = 20
	// mcpAuthorNames is how many author names a search_papers row keeps.
	mcpAuthorNames = 3
	// mcpMaxAuthorsCLI is the CLI --limit ceiling rank_authors asks for, as
	// /authors does.
	mcpMaxAuthorsCLI = 500
)

// The fixed notices.
const (
	mcpNoticeMirror = "ℹ️ LOCAL MIRROR — rows come from a local OpenAlex mirror of Lancet journals that is refreshed periodically, not live data; counts are as of the last refresh. Tell the user."
	mcpNoticeNone   = "ℹ️ NO RECORDS — nothing in the local mirror matched. This is not evidence that no such work exists."

	mcpTailAuthors = "Authors with fewer than min_works works in the mirror are left out."
	mcpTailGrowth  = "Ranked by growth (recent_count minus prior_count), NOT by total output. Rows with low_base true have a small prior_count (below min_prior), so their growth is unreliable; they are listed last. recent_count counts works in the newest 5 publication years of the mirror and prior_count the 5 years before; the years themselves are not returned, and the newest year can be partial."
	mcpTailDrift   = `Shares are fractions of the works in each window; delta_share = window2_share minus window1_share. A row with topic "" means works without a topic.`
	mcpTailPairs   = "Pairs are author display names, not IDs. Both authors have at least one affiliation record in this mirror matching org; shared_works counts all works they share in this mirror, including works where neither lists that institution."
)

// mcpNoticeCut is the notice of a result cut to the byte budget.
func mcpNoticeCut(returned, total int) string {
	return fmt.Sprintf("⚠️ RESULTS CUT — showing the first %d of %d rows because the result was too large; the list is incomplete. Tell the user.", returned, total)
}

// mcpInstructions is sent to the client at initialize.
const mcpInstructions = "Bibliovera analyses a local OpenAlex mirror of Lancet journals: papers by topic, top authors, fastest-growing institutions, topic drift between year windows and co-authorship pairs. " +
	"The mirror is refreshed periodically and is not live: counts are as of the last refresh. " +
	"Every tool result starts with a notice field: read it first and follow it. " +
	"Status \"none\" means nothing in the local mirror matched; it is not proof that no such work exists. " +
	"\"⚠️ RESULTS CUT\" means the list is incomplete and the user must be told. " +
	"An error \"server busy, retry shortly\" means wait a few seconds before calling again."

// mcpBusyRule ends every tool description.
const mcpBusyRule = "Read the \"notice\" field first and follow it. An error \"server busy, retry shortly\" means wait a few seconds and call again."

const (
	mcpSearchDescription = "Find papers on a topic in the local mirror of Lancet journals (an OpenAlex copy, not live), optionally in one journal. " +
		"sort: citations (default), date, per-year (citations per year) or velocity (recent citation momentum; when the mirror has no yearly counts yet it falls back to per-year and says so in sort_fallback and the notice). " +
		"Returns up to 100 rows (limit, default 25): title, doi, journal, year, pub_date, cited_by_count, citations_per_year, topic, other metrics when known (null fields are left out), " +
		"authors (the first 3 names) and author_count (how many authors the mirror lists for the work). " + mcpBusyRule
	mcpAuthorsDescription = "Rank authors in the local mirror of Lancet journals by citations, optionally within one institution (a name match) and one journal. " +
		"Authors with fewer than min_works works (default 2, 1 to 10) are left out, which drops one-off consortium names. " +
		"Returns up to 100 rows (limit, default 25): author_id, author_name, works, total_citations, avg_citations. " +
		"It cannot filter by topic; do not build a topic ranking by hand from paper lists. " + mcpBusyRule
	mcpGrowthDescription = "List institutions in the local mirror of Lancet journals ranked by growth, which is recent_count minus prior_count, NOT by total output. " +
		"Every row has low_base: true when prior_count is below min_prior (default 5, 0 to 20), so its growth rests on a small base and is unreliable; those rows are listed last. " +
		"Returns up to 200 rows (limit, default 25): institution, recent_count, prior_count, growth, low_base. Optionally in one journal. " +
		"recent_count counts works in the newest 5 publication years of the mirror (per journal when one is given) and prior_count the 5 years before; the years are not returned. " + mcpBusyRule
	mcpDriftDescription = "Compare topic shares in the local mirror of Lancet journals between two year windows, each YYYY:YYYY (for example window1 2015:2019 and window2 2020:2024), optionally in one journal. " +
		"Returns up to 40 topics (top_n, default 15): topic, window1_count, window2_count, window1_share, window2_share, delta_share. " +
		"Shares are fractions of the works in each window; delta_share = window2_share minus window1_share. A topic \"\" means works without a topic. " + mcpBusyRule
	mcpPairsDescription = "List co-author pairs within one institution (org, a name match) in the local mirror of Lancet journals, most shared works first. " +
		"Returns up to 100 pairs (limit, default 25): author_a, author_b, shared_works. " +
		"Authors are display names, not IDs; shared_works counts works in this mirror only. " +
		"Both authors have at least one affiliation record matching org, and shared_works counts all works they share, including works where neither lists that institution. " + mcpBusyRule
)

// Tool inputs. The jsonschema tags become the field descriptions Claude
// reads; a field without omitempty is required in the generated schema.
// Integers are pointers so that an absent value (the default) and 0 differ.

type mcpSearchInput struct {
	Topic   string `json:"topic" jsonschema:"the topic to search for, for example malaria; 1 to 200 characters"`
	Journal string `json:"journal,omitempty" jsonschema:"optional journal name to limit the search to, for example lancet; up to 100 characters"`
	Sort    string `json:"sort,omitempty" jsonschema:"citations (default), date, per-year or velocity"`
	Limit   *int   `json:"limit,omitempty" jsonschema:"rows to return, 1 to 100, default 25"`
}

type mcpAuthorsInput struct {
	Institution string `json:"institution,omitempty" jsonschema:"optional institution name to limit the ranking to, for example Oxford; up to 200 characters"`
	Journal     string `json:"journal,omitempty" jsonschema:"optional journal name, up to 100 characters"`
	MinWorks    *int   `json:"min_works,omitempty" jsonschema:"leave out authors with fewer works than this, 1 to 10, default 2"`
	Limit       *int   `json:"limit,omitempty" jsonschema:"rows to return, 1 to 100, default 25"`
}

type mcpGrowthInput struct {
	Journal  string `json:"journal,omitempty" jsonschema:"optional journal name, up to 100 characters"`
	MinPrior *int   `json:"min_prior,omitempty" jsonschema:"rows with a prior_count below this are flagged low_base and listed last, 0 to 20, default 5"`
	Limit    *int   `json:"limit,omitempty" jsonschema:"rows to return, 1 to 200, default 25"`
}

type mcpDriftInput struct {
	Window1 string `json:"window1" jsonschema:"the earlier year window, YYYY:YYYY, for example 2015:2019"`
	Window2 string `json:"window2" jsonschema:"the later year window, YYYY:YYYY, for example 2020:2024"`
	TopN    *int   `json:"top_n,omitempty" jsonschema:"topics to return, 1 to 40, default 15"`
	Journal string `json:"journal,omitempty" jsonschema:"optional journal name, up to 100 characters"`
}

type mcpPairsInput struct {
	Org   string `json:"org" jsonschema:"the institution name, for example Oxford; 1 to 200 characters"`
	Limit *int   `json:"limit,omitempty" jsonschema:"pairs to return, 1 to 100, default 25"`
}

// mcpSortValues are the sorts search_papers offers, as /curate does.
var mcpSortValues = []string{"citations", "date", "per-year", "velocity"}

// mcpSearchSchema is search_papers' input schema with sort as an enum.
func mcpSearchSchema() *jsonschema.Schema {
	s, err := jsonschema.For[mcpSearchInput](nil)
	if err != nil {
		panic(err)
	}
	enum := make([]any, len(mcpSortValues))
	for i, v := range mcpSortValues {
		enum[i] = v
	}
	s.Properties["sort"].Enum = enum
	return s
}

// readOnlyTool marks a tool as reading only. OpenWorldHint is false: the
// tools read the local mirror, nothing outside. DestructiveHint is set to
// false explicitly, because MCP reads a missing destructiveHint as true.
func readOnlyTool(name, title, description string) *mcp.Tool {
	openWorld, destructive := false, false
	return &mcp.Tool{
		Name:        name,
		Title:       title,
		Description: description,
		Annotations: &mcp.ToolAnnotations{
			Title:           title,
			ReadOnlyHint:    true,
			IdempotentHint:  true,
			DestructiveHint: &destructive,
			OpenWorldHint:   &openWorld,
		},
	}
}

// newMCPServer builds the MCP server with its five tools. One server serves
// every request: the handler is stateless and the tools keep no state.
func newMCPServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:    "bibliovera",
		Title:   "Bibliovera",
		Version: appVersion,
	}, &mcp.ServerOptions{Instructions: mcpInstructions})

	search := readOnlyTool("search_papers", "Search Lancet papers by topic", mcpSearchDescription)
	search.InputSchema = mcpSearchSchema()
	mcp.AddTool(s, search, mcpSearchPapers)
	mcp.AddTool(s, readOnlyTool("rank_authors", "Rank Lancet authors", mcpAuthorsDescription), mcpRankAuthors)
	mcp.AddTool(s, readOnlyTool("institution_growth", "Fastest-growing institutions", mcpGrowthDescription), mcpInstitutionGrowth)
	mcp.AddTool(s, readOnlyTool("topic_drift", "Topic drift between year windows", mcpDriftDescription), mcpTopicDrift)
	mcp.AddTool(s, readOnlyTool("collaboration_pairs", "Co-author pairs in an institution", mcpPairsDescription), mcpCollaborationPairs)
	return s
}

// newMCPHandler returns the HTTP handler for /mcp.
//
// The cross-origin wrapper refuses POSTs that a browser marks as coming from
// another site (Sec-Fetch-Site / Origin), so a web page cannot use a visitor's
// browser to call /mcp. Server-to-server calls, which is what Claude makes,
// carry neither header and pass.
func newMCPHandler() http.Handler {
	s := newMCPServer()
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		MaxRequestBodyBytes:          64 << 10,
		PropagateRequestCancellation: true,
	})
	return http.NewCrossOriginProtection().Handler(h)
}

// mcpTextArg trims a text argument and checks it: at most max runes, no
// control characters, and no leading '-' (the CLI's flag parser could read it
// as a flag). An empty optional argument is "not given". The error names only
// the field.
func mcpTextArg(field, v string, max int, required bool) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" && !required {
		return "", nil
	}
	bad := v == "" || utf8.RuneCountInString(v) > max || strings.HasPrefix(v, "-")
	if strings.IndexFunc(v, unicode.IsControl) >= 0 {
		bad = true
	}
	if bad {
		return "", fmt.Errorf("invalid argument: %s must be 1..%d characters, no control characters, not starting with '-'", field, max)
	}
	return v, nil
}

// mcpLimitArg returns def when v is absent, else v when it is in lo..hi.
func mcpLimitArg(field string, v *int, def, lo, hi int) (int, error) {
	if v == nil {
		return def, nil
	}
	if *v < lo || *v > hi {
		return 0, fmt.Errorf("invalid argument: %s must be %d..%d", field, lo, hi)
	}
	return *v, nil
}

// mcpWindowArg trims a year window and checks it with validYearWindow, the
// web's /drift check.
func mcpWindowArg(field, v string) (string, error) {
	v = strings.TrimSpace(v)
	if !validYearWindow(v) {
		return "", fmt.Errorf("invalid argument: %s must be YYYY:YYYY, for example 2015:2019", field)
	}
	return v, nil
}

// Tool error messages. runCLI's own errors are never passed on: they are
// written for the log.
var (
	errMCPBusy    = errors.New("server busy, retry shortly")
	errMCPStopped = errors.New("request stopped, try again")
	errMCPFailed  = errors.New("analysis failed")
)

// mcpAcquire takes the MCP slot, waiting up to mcpSlotWait for it.
func mcpAcquire(ctx context.Context) error {
	select {
	case mcpSem <- struct{}{}:
		return nil
	default:
	}
	t := time.NewTimer(mcpSlotWait)
	defer t.Stop()
	select {
	case mcpSem <- struct{}{}:
		return nil
	case <-t.C:
		return errCLIBusy
	case <-ctx.Done():
		return ctx.Err()
	}
}

func mcpRelease() { <-mcpSem }

// mcpCLIError is the short message a tool error carries for a failed run.
// A CLI failure's stderr is already in runCLI's log line; it never reaches
// the client.
func mcpCLIError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, errCLIBusy):
		return errMCPBusy
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), ctx.Err() != nil:
		return errMCPStopped
	default:
		log.Printf("mcp: analysis failed err=%v", err)
		return errMCPFailed
	}
}

// mcpText wraps a result text as the tool result.
func mcpText(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// mcpMarshal writes v as compact JSON. The emoji and the dash stay UTF-8
// characters, and SetEscapeHTML(false) keeps "&", "<" and ">" in titles as
// they are instead of JSON escapes.
func mcpMarshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// ------ rows ------

// mcpField is one key of a CLI row with its value's JSON bytes.
type mcpField struct {
	key string
	val json.RawMessage
}

// mcpRow is one CLI row with its keys in the order the CLI wrote them.
// Numbers keep the exact text the CLI printed (no float re-format).
type mcpRow []mcpField

// MarshalJSON writes the row's keys in order.
func (r mcpRow) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range r {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := mcpMarshal(f.key)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(f.val)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// get returns the value of key, or false when the row has no such key.
func (r mcpRow) get(key string) (json.RawMessage, bool) {
	for _, f := range r {
		if f.key == key {
			return f.val, true
		}
	}
	return nil, false
}

// mcpRowInt reads an integer field the way the web handlers do (jsonInt).
func mcpRowInt(r mcpRow, key string) int {
	v, _ := r.get(key)
	var x any
	if json.Unmarshal(v, &x) != nil {
		return 0
	}
	return jsonInt(x)
}

// mcpIsNull reports whether a value is JSON null.
func mcpIsNull(v json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(v), []byte("null"))
}

// mcpParseRows reads the CLI's JSON array of objects into rows. String values
// are re-encoded as plain UTF-8 JSON strings (runCLI has already decoded HTML
// entities once; nothing is decoded here). Anything but an array of objects
// is an error.
func mcpParseRows(raw []byte) ([]mcpRow, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	rows := make([]mcpRow, 0, len(items))
	for _, it := range items {
		row, err := mcpParseRow(it)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func mcpParseRow(raw json.RawMessage) (mcpRow, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("row is not a JSON object")
	}
	row := mcpRow{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errors.New("row key is not a string")
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		if len(val) > 0 && val[0] == '"' {
			var s string
			if err := json.Unmarshal(val, &s); err != nil {
				return nil, err
			}
			if val, err = mcpMarshal(s); err != nil {
				return nil, err
			}
		}
		row = append(row, mcpField{key: key, val: val})
	}
	return row, nil
}

// mcpWorkHead is the order a search_papers row starts with.
var mcpWorkHead = []string{"title", "doi", "journal", "year", "pub_date", "cited_by_count", "citations_per_year", "topic"}

// mcpSlimWork slims one curate row: every null field is dropped (a numeric
// zero is kept), the mcpWorkHead fields come first, then the other fields in
// the CLI's order, then authors (the first mcpAuthorNames names) and
// author_count (how many authors the CLI returned for the work).
func mcpSlimWork(r mcpRow) mcpRow {
	out := make(mcpRow, 0, len(r)+1)
	for _, k := range mcpWorkHead {
		if v, ok := r.get(k); ok && !mcpIsNull(v) {
			out = append(out, mcpField{key: k, val: v})
		}
	}
	for _, f := range r {
		if f.key == "authors" || slices.Contains(mcpWorkHead, f.key) || mcpIsNull(f.val) {
			continue
		}
		out = append(out, f)
	}
	if v, ok := r.get("authors"); ok && !mcpIsNull(v) {
		out = append(out, mcpSlimAuthors(v)...)
	}
	return out
}

// mcpSlimAuthors turns the CLI's authors array into the first mcpAuthorNames
// names plus author_count. An author is a string or an object with name,
// author_name or display_name (index.html reads both shapes). A value that is
// not an array is passed through as printed, without author_count.
func mcpSlimAuthors(v json.RawMessage) []mcpField {
	var list []json.RawMessage
	if json.Unmarshal(v, &list) != nil {
		return []mcpField{{key: "authors", val: v}}
	}
	names := make([]string, 0, mcpAuthorNames)
	for _, a := range list {
		if len(names) == mcpAuthorNames {
			break
		}
		if n := mcpAuthorName(a); n != "" {
			names = append(names, n)
		}
	}
	nb, err := mcpMarshal(names)
	if err != nil {
		return nil
	}
	return []mcpField{
		{key: "authors", val: nb},
		{key: "author_count", val: json.RawMessage(strconv.Itoa(len(list)))},
	}
}

func mcpAuthorName(a json.RawMessage) string {
	var s string
	if json.Unmarshal(a, &s) == nil {
		return strings.TrimSpace(s)
	}
	var o struct {
		Name        string `json:"name"`
		AuthorName  string `json:"author_name"`
		DisplayName string `json:"display_name"`
	}
	if json.Unmarshal(a, &o) != nil {
		return ""
	}
	for _, n := range []string{o.Name, o.AuthorName, o.DisplayName} {
		if n = strings.TrimSpace(n); n != "" {
			return n
		}
	}
	return ""
}

// ------ envelope ------

// mcpEnvelope is what every tool returns. The field order is the JSON key
// order, so "notice" is the first thing the model reads; a tool leaves the
// fields of the other tools empty and they are omitted.
type mcpEnvelope struct {
	Notice       string   `json:"notice"`
	Status       string   `json:"status"`
	Sort         string   `json:"sort,omitempty"`
	SortFallback string   `json:"sort_fallback,omitempty"`
	MinWorks     *int     `json:"min_works,omitempty"`
	MinPrior     *int     `json:"min_prior,omitempty"`
	Window1      string   `json:"window1,omitempty"`
	Window2      string   `json:"window2,omitempty"`
	Requested    int      `json:"requested"`
	Returned     int      `json:"returned"`
	Truncated    bool     `json:"truncated"`
	Rows         []mcpRow `json:"rows"`
}

// mcpJoin joins the non-empty sentences with one space.
func mcpJoin(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " ")
}

// mcpNotice returns the status and the notice for a result. tail is the
// tool's own caveat (said when there are rows); note is the sort notice from
// runCurateVelocity (said always).
func mcpNotice(returned, total int, truncated bool, tail, note string) (status, notice string) {
	switch {
	case returned == 0 && !truncated:
		return "none", mcpJoin(mcpNoticeNone, note)
	case truncated:
		return "ok", mcpJoin(mcpNoticeCut(returned, total), mcpNoticeMirror, tail, note)
	default:
		return "ok", mcpJoin(mcpNoticeMirror, tail, note)
	}
}

// mcpFit writes env with as many of rows as fit mcpResultBudget, cutting from
// the end. The rows are first trimmed by their own sizes, so the full
// marshal below only runs a few times even for a huge CLI output.
func mcpFit(env mcpEnvelope, rows []mcpRow, tail, note string) (string, error) {
	if rows == nil {
		rows = []mcpRow{}
	}
	k, size := 0, 0
	for k < len(rows) {
		b, err := mcpMarshal(rows[k])
		if err != nil {
			return "", errMCPFailed
		}
		if size+len(b)+1 > mcpResultBudget {
			break
		}
		size += len(b) + 1
		k++
	}
	for ; k >= 0; k-- {
		env.Rows = rows[:k]
		env.Returned = k
		env.Truncated = k < len(rows)
		env.Status, env.Notice = mcpNotice(k, len(rows), env.Truncated, tail, note)
		b, err := mcpMarshal(env)
		if err != nil {
			return "", errMCPFailed
		}
		if len(b) <= mcpResultBudget {
			return string(b), nil
		}
	}
	return "", errMCPFailed
}

// mcpRespond is the end of every tool: the budgeted envelope as the result.
func mcpRespond(tool string, env mcpEnvelope, rows []mcpRow, tail, note string) (*mcp.CallToolResult, any, error) {
	text, err := mcpFit(env, rows, tail, note)
	if err != nil {
		log.Printf("mcp: too large tool=%s rows=%d", tool, len(rows))
		return nil, nil, errMCPFailed
	}
	return mcpText(text), nil, nil
}

// mcpRows parses a run's output; output that is not an array of objects is
// logged by size only and answered with the fixed failure.
func mcpRows(tool string, raw []byte) ([]mcpRow, error) {
	rows, err := mcpParseRows(raw)
	if err != nil {
		log.Printf("mcp: unexpected data tool=%s bytes=%d", tool, len(raw))
		return nil, errMCPFailed
	}
	return rows, nil
}

// mcpBusy logs a refused slot and maps the error.
func mcpBusy(ctx context.Context, tool string, err error) error {
	log.Printf("mcp: busy tool=%s err=%v", tool, err)
	return mcpCLIError(ctx, err)
}

// ------ search_papers ------

func mcpSearchPapers(ctx context.Context, _ *mcp.CallToolRequest, in mcpSearchInput) (*mcp.CallToolResult, any, error) {
	topic, err := mcpTextArg("topic", in.Topic, maxNameChars, true)
	if err != nil {
		return nil, nil, err
	}
	journal, err := mcpTextArg("journal", in.Journal, maxJournalChars, false)
	if err != nil {
		return nil, nil, err
	}
	sortBy := strings.TrimSpace(in.Sort)
	if sortBy == "" {
		sortBy = "citations"
	}
	if !slices.Contains(mcpSortValues, sortBy) {
		return nil, nil, errors.New("invalid argument: sort must be citations, date, per-year or velocity")
	}
	limit, err := mcpLimitArg("limit", in.Limit, mcpDefaultLimit, 1, mcpMaxLimit)
	if err != nil {
		return nil, nil, err
	}
	if err := mcpAcquire(ctx); err != nil {
		return nil, nil, mcpBusy(ctx, "search_papers", err)
	}
	defer mcpRelease()

	// The same argv as handleCurate, --data-source local included.
	args := []string{"curate", "--topic", topic, "--json", "--db", dbPath(),
		"--limit", strconv.Itoa(limit), "--data-source", "local"}
	if journal != "" {
		args = append(args, "--journal", journal)
	}
	env := mcpEnvelope{Sort: sortBy, Requested: limit}
	var raw []byte
	var note string
	if sortBy == "velocity" {
		res, err := runCurateVelocity(ctx, args)
		if err != nil {
			return nil, nil, mcpCLIError(ctx, err)
		}
		raw, note = res.raw, res.notice
		env.Sort, env.SortFallback = res.sort, res.fallback
	} else {
		raw, _, err = runCLI(ctx, append(args, "--sort", sortBy))
		if err != nil {
			return nil, nil, mcpCLIError(ctx, err)
		}
	}
	rows, err := mcpRows("search_papers", raw)
	if err != nil {
		return nil, nil, err
	}
	for i := range rows {
		rows[i] = mcpSlimWork(rows[i])
	}
	return mcpRespond("search_papers", env, rows, "", note)
}

// ------ rank_authors ------

func mcpRankAuthors(ctx context.Context, _ *mcp.CallToolRequest, in mcpAuthorsInput) (*mcp.CallToolResult, any, error) {
	institution, err := mcpTextArg("institution", in.Institution, maxNameChars, false)
	if err != nil {
		return nil, nil, err
	}
	journal, err := mcpTextArg("journal", in.Journal, maxJournalChars, false)
	if err != nil {
		return nil, nil, err
	}
	minWorks, err := mcpLimitArg("min_works", in.MinWorks, mcpDefaultMinWorks, 1, mcpMaxMinWorks)
	if err != nil {
		return nil, nil, err
	}
	limit, err := mcpLimitArg("limit", in.Limit, mcpDefaultLimit, 1, mcpMaxLimit)
	if err != nil {
		return nil, nil, err
	}
	if err := mcpAcquire(ctx); err != nil {
		return nil, nil, mcpBusy(ctx, "rank_authors", err)
	}
	defer mcpRelease()

	// As handleAuthors: a candidate pool of limit*5, then the filter.
	cliLimit := min(limit*5, mcpMaxAuthorsCLI)
	args := []string{"rank-authors", "--json", "--db", dbPath()}
	if institution != "" {
		args = append(args, "--institution", institution)
	}
	if journal != "" {
		args = append(args, "--journal", journal)
	}
	args = append(args, "--limit", strconv.Itoa(cliLimit))
	raw, _, err := runCLI(ctx, args)
	if err != nil {
		return nil, nil, mcpCLIError(ctx, err)
	}
	rows, err := mcpRows("rank_authors", raw)
	if err != nil {
		return nil, nil, err
	}
	kept := make([]mcpRow, 0, len(rows))
	for _, r := range rows {
		if mcpRowInt(r, "works") >= minWorks {
			kept = append(kept, r)
		}
	}
	if len(kept) > limit {
		kept = kept[:limit]
	}
	env := mcpEnvelope{MinWorks: &minWorks, Requested: limit}
	return mcpRespond("rank_authors", env, kept, mcpTailAuthors, "")
}

// ------ institution_growth ------

func mcpInstitutionGrowth(ctx context.Context, _ *mcp.CallToolRequest, in mcpGrowthInput) (*mcp.CallToolResult, any, error) {
	journal, err := mcpTextArg("journal", in.Journal, maxJournalChars, false)
	if err != nil {
		return nil, nil, err
	}
	minPrior, err := mcpLimitArg("min_prior", in.MinPrior, mcpDefaultMinPrior, 0, mcpMaxMinPrior)
	if err != nil {
		return nil, nil, err
	}
	limit, err := mcpLimitArg("limit", in.Limit, mcpDefaultLimit, 1, mcpMaxGrowthLimit)
	if err != nil {
		return nil, nil, err
	}
	if err := mcpAcquire(ctx); err != nil {
		return nil, nil, mcpBusy(ctx, "institution_growth", err)
	}
	defer mcpRelease()

	args := []string{"affiliation-growth", "--json", "--db", dbPath()}
	if journal != "" {
		args = append(args, "--journal", journal)
	}
	args = append(args, "--limit", strconv.Itoa(limit))
	raw, _, err := runCLI(ctx, args)
	if err != nil {
		return nil, nil, mcpCLIError(ctx, err)
	}
	rows, err := mcpRows("institution_growth", raw)
	if err != nil {
		return nil, nil, err
	}
	// As handleAffiliations: every row carries low_base, and the low-base rows
	// move to the end; no row is dropped.
	normal := make([]mcpRow, 0, len(rows))
	low := make([]mcpRow, 0)
	for _, r := range rows {
		lowBase := mcpRowInt(r, "prior_count") < minPrior
		r = append(r, mcpField{key: "low_base", val: json.RawMessage(strconv.FormatBool(lowBase))})
		if lowBase {
			low = append(low, r)
		} else {
			normal = append(normal, r)
		}
	}
	env := mcpEnvelope{MinPrior: &minPrior, Requested: limit}
	return mcpRespond("institution_growth", env, append(normal, low...), mcpTailGrowth, "")
}

// ------ topic_drift ------

func mcpTopicDrift(ctx context.Context, _ *mcp.CallToolRequest, in mcpDriftInput) (*mcp.CallToolResult, any, error) {
	w1, err := mcpWindowArg("window1", in.Window1)
	if err != nil {
		return nil, nil, err
	}
	w2, err := mcpWindowArg("window2", in.Window2)
	if err != nil {
		return nil, nil, err
	}
	topN, err := mcpLimitArg("top_n", in.TopN, mcpDefaultTopN, 1, mcpMaxTopN)
	if err != nil {
		return nil, nil, err
	}
	journal, err := mcpTextArg("journal", in.Journal, maxJournalChars, false)
	if err != nil {
		return nil, nil, err
	}
	if err := mcpAcquire(ctx); err != nil {
		return nil, nil, mcpBusy(ctx, "topic_drift", err)
	}
	defer mcpRelease()

	args := []string{"drift", "--json", "--db", dbPath(),
		"--window1", w1, "--window2", w2, "--top-n", strconv.Itoa(topN)}
	if journal != "" {
		args = append(args, "--journal", journal)
	}
	raw, _, err := runCLI(ctx, args)
	if err != nil {
		return nil, nil, mcpCLIError(ctx, err)
	}
	rows, err := mcpRows("topic_drift", raw)
	if err != nil {
		return nil, nil, err
	}
	env := mcpEnvelope{Window1: w1, Window2: w2, Requested: topN}
	return mcpRespond("topic_drift", env, rows, mcpTailDrift, "")
}

// ------ collaboration_pairs ------

func mcpCollaborationPairs(ctx context.Context, _ *mcp.CallToolRequest, in mcpPairsInput) (*mcp.CallToolResult, any, error) {
	org, err := mcpTextArg("org", in.Org, maxNameChars, true)
	if err != nil {
		return nil, nil, err
	}
	limit, err := mcpLimitArg("limit", in.Limit, mcpDefaultLimit, 1, mcpMaxLimit)
	if err != nil {
		return nil, nil, err
	}
	if err := mcpAcquire(ctx); err != nil {
		return nil, nil, mcpBusy(ctx, "collaboration_pairs", err)
	}
	defer mcpRelease()

	args := []string{"mesh", "--json", "--db", dbPath(), "--org", org, "--limit", strconv.Itoa(limit)}
	raw, _, err := runCLI(ctx, args)
	if err != nil {
		return nil, nil, mcpCLIError(ctx, err)
	}
	rows, err := mcpRows("collaboration_pairs", raw)
	if err != nil {
		return nil, nil, err
	}
	env := mcpEnvelope{Requested: limit}
	return mcpRespond("collaboration_pairs", env, rows, mcpTailPairs, "")
}
