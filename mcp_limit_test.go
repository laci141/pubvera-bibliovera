package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A result over the byte budget loses rows from the END until it fits; it
// says so in the notice and in truncated, keeps status ok, and stays valid
// JSON.
func TestMCPCutToTheByteBudget(t *testing.T) {
	if mcpResultBudget != 80000 {
		t.Fatalf("mcpResultBudget = %d, want 80000", mcpResultBudget)
	}
	const rows, titleBytes = 100, 1000
	items := make([]string, rows)
	for i := range items {
		items[i] = fmt.Sprintf(`{"title":"%03d%s","doi":"10.5555/item.%d","journal":"J","year":2020,"cited_by_count":%d,"topic":"T","pub_date":"","citations_per_year":1,"velocity":null}`,
			i, strings.Repeat("x", titleBytes), i, i)
	}
	useMCPStub(t, "["+strings.Join(items, ",")+"]\n", 0, "")
	cs := connectMCP(t, serveTest(t))
	res, text := callOK(t, cs, "search_papers", map[string]any{"topic": "malaria", "limit": 100})

	if len(text) > mcpResultBudget {
		t.Fatalf("result is %d bytes, over the %d budget", len(text), mcpResultBudget)
	}
	if !json.Valid([]byte(text)) {
		t.Fatalf("result is not valid JSON")
	}
	if !*res.Truncated || res.Returned >= rows || res.Returned != len(res.Rows) || res.Returned == 0 {
		t.Fatalf("truncated %v returned %d rows %d, want a cut list", *res.Truncated, res.Returned, len(res.Rows))
	}
	if res.Status != "ok" || res.Requested != 100 {
		t.Errorf("status %q requested %d, want ok 100", res.Status, res.Requested)
	}
	want := fmt.Sprintf("⚠️ RESULTS CUT — showing the first %d of %d rows because the result was too large; the list is incomplete. Tell the user. %s", res.Returned, rows, wantNoticeMirror)
	if res.Notice != want {
		t.Errorf("notice\n got %q\nwant %q", res.Notice, want)
	}
	// Cut from the end: the rows kept are the first ones, in order.
	for i, r := range res.Rows {
		var row struct {
			DOI string `json:"doi"`
		}
		_ = json.Unmarshal(r, &row)
		if row.DOI != fmt.Sprintf("10.5555/item.%d", i) {
			t.Fatalf("row %d is %s; rows must be cut from the end", i, row.DOI)
		}
	}
	// As many rows as fit: one more row would not have.
	if room := mcpResultBudget - len(text); room > titleBytes+200 {
		t.Errorf("%d bytes left under the budget, room for another row: cut too much", room)
	}
}

// One MCP run at a time. With one MCP call held inside the fake CLI, a second
// MCP call is refused as busy after a short wait, without starting a process,
// and the web /mesh is still served.
func TestMCPSemaphoreOneRun(t *testing.T) {
	if mcpSlots != 1 {
		t.Fatalf("mcpSlots = %d, want 1", mcpSlots)
	}
	if mcpSlotWait != 6*time.Second {
		t.Fatalf("mcpSlotWait = %v, want 6s", mcpSlotWait)
	}
	stub := useMCPStub(t, "[]\n", 0, "")
	t.Setenv("BIBLIOVERA_MCP_STUB_BLOCK_ON", "block-me")
	oldWait := mcpSlotWait
	mcpSlotWait = 100 * time.Millisecond
	t.Cleanup(func() { mcpSlotWait = oldWait })

	ts := serveTest(t)
	cs := connectMCP(t, ts)

	type result struct {
		text  string
		isErr bool
		err   error
	}
	first := make(chan result, 1)
	go func() {
		text, isErr, _, err := callToolErr(cs, "search_papers", map[string]any{"topic": "block-me"})
		first <- result{text, isErr, err}
	}()
	release := func() { _ = os.WriteFile(filepath.Join(stub.blockDir, "release"), nil, 0o600) }
	defer release()

	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(stub.blockDir, "entered")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first MCP call never reached the CLI")
		}
		time.Sleep(10 * time.Millisecond)
	}

	captureLog(t)
	for _, tc := range toolCalls {
		start := time.Now()
		if text := callErr(t, cs, tc.name, tc.args); text != "server busy, retry shortly" {
			t.Errorf("second MCP call %s: error %q, want \"server busy, retry shortly\"", tc.name, text)
		}
		if d := time.Since(start); d < 90*time.Millisecond {
			t.Errorf("%s: busy after %v, want a wait of about mcpSlotWait", tc.name, d)
		}
	}
	if n := stub.count(t); n != 1 {
		t.Errorf("CLI runs with the MCP slot held: %d, want 1 (the blocked one)", n)
	}

	resp, err := http.Get(ts.URL + "/mesh?org=Oxford")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("web /mesh with the MCP slot held: status %d, want 200", resp.StatusCode)
	}

	release()
	r := <-first
	if r.err != nil || r.isErr {
		t.Fatalf("first MCP call: err=%v isError=%v text=%q", r.err, r.isErr, r.text)
	}
	// block-me and the web call ran; the busy MCP calls did not.
	if n := stub.count(t); n != 2 {
		t.Errorf("CLI runs %d, want 2", n)
	}
	if len(mcpSem) != 0 {
		t.Errorf("the MCP slot is still held after the call finished")
	}
}

// The MCP slot is taken before runCLI's shared slot, and a full shared
// semaphore is reported with the same busy message.
func TestMCPSharedCLISlotsFull(t *testing.T) {
	stub := useMCPStub(t, "[]\n", 0, "")
	useSemaphore(t, 1, 50*time.Millisecond)
	if err := cliSem.acquire(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cliSem.release)
	cs := connectMCP(t, serveTest(t))
	captureLog(t)
	for _, tc := range toolCalls {
		if text := callErr(t, cs, tc.name, tc.args); text != "server busy, retry shortly" {
			t.Errorf("%s: error %q, want \"server busy, retry shortly\"", tc.name, text)
		}
	}
	if len(mcpSem) != 0 {
		t.Errorf("the MCP slot is still held after a busy call")
	}
	if n := stub.count(t); n != 0 {
		t.Errorf("CLI runs %d, want 0", n)
	}
}
