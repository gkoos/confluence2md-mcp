package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// indexerModuleVersion pins the indexer release that builds the fixture index. It
// matches the version this module requires, so the test follows the same paths a
// release build takes.
const indexerModuleVersion = "v1.5.0"

var (
	installIndexerOnce sync.Once
	indexerBinaryPath  string
	installIndexerErr  error
)

// indexerBinary installs the indexer CLI once per test run. The CLI builds the
// index in its own module context, and the fixture uses the default offline
// provider, so no API key or network service is involved. CONFLUENCE2MD_INDEXER_BIN
// names a prebuilt CLI instead, for testing against an unreleased indexer.
func indexerBinary(t *testing.T) string {
	t.Helper()

	if bin := os.Getenv("CONFLUENCE2MD_INDEXER_BIN"); bin != "" {
		return bin
	}

	installIndexerOnce.Do(func() {
		binDir, err := os.MkdirTemp("", "confluence2md-indexer-bin")
		if err != nil {
			installIndexerErr = err
			return
		}

		exeName := "confluence2md-indexer"
		if runtime.GOOS == "windows" {
			exeName += ".exe"
		}

		cmd := exec.Command("go", "install",
			"github.com/gkoos/confluence2md-indexer/cmd/confluence2md-indexer@"+indexerModuleVersion)
		cmd.Env = append(os.Environ(), "GOBIN="+binDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			installIndexerErr = fmt.Errorf("go install indexer: %w\n%s", err, out)
			return
		}

		indexerBinaryPath = filepath.Join(binDir, exeName)
	})

	if installIndexerErr != nil {
		t.Skipf("cannot install the indexer CLI that builds the fixture index: %v", installIndexerErr)
	}

	return indexerBinaryPath
}

// writeCorpus writes the smallest realistic crawler output: one metadata.json plus
// one markdown file per page. The two pages live in different spaces so a space
// list has to collapse duplicates, and the ops page mentions the same word as the
// engineering page so a space filter has something to exclude.
func writeCorpus(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	pages := map[string]map[string]string{
		"2001": {
			"local_path":            "apple.md",
			"title":                 "Apple Runbook",
			"space_key":             "ENG",
			"last_modified_at":      "2026-02-10T10:00:00Z",
			"source_url":            "https://example.test/pages/2001",
			"canonical_url":         "https://example.test/pages/2001-canonical",
			"created_by_name":       "Ada Lovelace",
			"last_modified_by_name": "Ada Lovelace",
		},
		"2002": {
			"local_path":            "oncall.md",
			"title":                 "On-call Handbook",
			"space_key":             "OPS",
			"last_modified_at":      "2025-01-05T08:00:00Z",
			"source_url":            "https://example.test/pages/2002",
			"created_by_name":       "Grace Hopper",
			"last_modified_by_name": "Ada Lovelace",
		},
		// A page with two sections, so grouping and the per-page cap have chunks to
		// collapse. It carries no "apple", which keeps the space-filter test above
		// unaffected.
		"2003": {
			"local_path":            "deploy.md",
			"title":                 "Deployment Runbook",
			"space_key":             "ENG",
			"last_modified_at":      "2026-03-01T09:00:00Z",
			"source_url":            "https://example.test/pages/2003",
			"created_by_name":       "Ada Lovelace",
			"last_modified_by_name": "Grace Hopper",
		},
	}

	metadata, err := json.MarshalIndent(map[string]any{
		"last_completed_crawl_completed_at": "2026-02-01T00:00:00Z",
		"pages":                             pages,
	}, "", "  ")
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "metadata.json"), metadata, 0o644); err != nil {
		t.Fatalf("write metadata.json: %v", err)
	}

	files := map[string]string{
		"apple.md":  "# Apple Runbook\n\nThe apple rotation happens on Mondays.\n",
		"oncall.md": "# On-call Handbook\n\nEscalate the apple incident to the ops channel.\n",
		"deploy.md": "# Deployment\n\nIntro text.\n\n## Rollback\n\nSteps to undo the change.\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	return dir
}

// buildIndex runs the installed indexer against the corpus. bow-local is the
// default provider and needs no credentials, so the fixture works offline.
func buildIndex(t *testing.T, corpus string) string {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "index.db")
	cmd := exec.Command(indexerBinary(t), "index", corpus, "--db", dbPath, "--rebuild")
	cmd.Env = append(os.Environ(), "CONFLUENCE2MD_EMBEDDING_PROVIDER=bow-local")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fixture index: %v\n%s", err, out)
	}

	return dbPath
}

// mcpSession is one running server process driven over the stdio protocol.
type mcpSession struct {
	t      *testing.T
	stdin  io.Writer
	reader *bufio.Reader
}

// startSession launches the server against a fixed index and completes the MCP
// handshake, so every test call starts from an initialised session.
func startSession(t *testing.T, dbPath string, extraEnv ...string) *mcpSession {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)

	cmd := exec.CommandContext(ctx, buildServerBinary(t))
	cmd.Env = append(append(os.Environ(), "CONFLUENCE_INDEX_DB="+dbPath), extraEnv...)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_, _ = io.ReadAll(stderr)
	})

	session := &mcpSession{t: t, stdin: stdin, reader: bufio.NewReader(stdout)}

	sendMCP(t, stdin, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "offline-test", "version": "1.0.0"},
		},
	})
	assertResponseID(t, readMCP(t, session.reader, 15*time.Second), 1)

	sendMCP(t, stdin, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
		"params":  map[string]any{},
	})

	return session
}

// call performs one tools/call and returns the raw response.
func (s *mcpSession) call(id int, tool string, args map[string]any) []byte {
	s.t.Helper()

	sendMCP(s.t, s.stdin, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params":  map[string]any{"name": tool, "arguments": args},
	})

	return readMCP(s.t, s.reader, 30*time.Second)
}

// toolResult returns the text of the first content block plus whether the server
// reported a tool error.
func toolResult(t *testing.T, msg []byte) (string, bool) {
	t.Helper()

	var response struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(msg, &response); err != nil {
		t.Fatalf("invalid tool response: %v\n%s", err, msg)
	}
	if len(response.Result.Content) == 0 {
		t.Fatalf("tool response carries no content: %s", msg)
	}

	return response.Result.Content[0].Text, response.Result.IsError
}

// toolPayload decodes the JSON payload of a successful tool result.
func toolPayload(t *testing.T, msg []byte) map[string]any {
	t.Helper()

	text, isError := toolResult(t, msg)
	if isError {
		t.Fatalf("expected a successful tool call, got error: %s", text)
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		t.Fatalf("tool result is not JSON: %v\n%s", err, text)
	}

	return payload
}

// resultTitles collects the titles of a search payload, in rank order. An empty
// result set is treated as an empty list.
func resultTitles(t *testing.T, payload map[string]any) []string {
	t.Helper()

	raw, present := payload["results"]
	if !present {
		t.Fatalf("payload carries no results field: %v", payload)
	}
	if raw == nil {
		return nil
	}

	results, ok := raw.([]any)
	if !ok {
		t.Fatalf("results must be an array: %v", raw)
	}

	var titles []string
	for _, raw := range results {
		result, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		titles = append(titles, fmt.Sprint(result["title"]))
	}

	return titles
}

// TestOfflineLegacyIndexIsRefusedByEveryTool checks that an index with an older
// schema version gets rebuild guidance from list_spaces as well as from search.
func TestOfflineLegacyIndexIsRefusedByEveryTool(t *testing.T) {
	dbPath := buildIndex(t, writeCorpus(t))

	legacy, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatalf("open fixture index: %v", err)
	}
	if _, err := legacy.Exec("PRAGMA user_version = 1;"); err != nil {
		t.Fatalf("downgrade fixture index: %v", err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("close fixture index: %v", err)
	}

	session := startSession(t, dbPath)
	for i, tool := range []string{"confluence.list_spaces", "confluence.stats"} {
		text, isError := toolResult(t, session.call(10+i, tool, map[string]any{}))
		if !isError || !strings.Contains(text, "--rebuild") {
			t.Fatalf("%s on a legacy index = %q (error=%v), want rebuild guidance", tool, text, isError)
		}
	}
}

// TestOfflineGenericToolNamesAnswerLikeTheConfluenceNames checks that each tool is also
// registered under its bare name and echoes the name the client called.
func TestOfflineGenericToolNamesAnswerLikeTheConfluenceNames(t *testing.T) {
	session := startSession(t, buildIndex(t, writeCorpus(t)))

	sendMCP(t, session.stdin, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": map[string]any{}})
	toolsMsg := readMCP(t, session.reader, 15*time.Second)
	for _, suffix := range []string{"search", "list_spaces", "list_sources", "stats", "facets"} {
		assertHasTool(t, toolsMsg, suffix)
		assertHasTool(t, toolsMsg, "confluence."+suffix)
	}

	for i, suffix := range []string{"search", "list_spaces", "list_sources", "stats", "facets"} {
		args := map[string]any{}
		if suffix == "search" || suffix == "facets" {
			args = map[string]any{"query": "apple", "mode": "lexical"}
		}

		generic := toolPayload(t, session.call(10+2*i, suffix, args))
		legacy := toolPayload(t, session.call(11+2*i, "confluence."+suffix, args))

		if generic["tool"] != suffix || legacy["tool"] != "confluence."+suffix {
			t.Fatalf("%s: tool fields = %v / %v, want each to echo the called name", suffix, generic["tool"], legacy["tool"])
		}
		delete(generic, "tool")
		delete(legacy, "tool")
		if !reflect.DeepEqual(generic, legacy) {
			t.Fatalf("%s: the generic and confluence.* payloads differ:\n%v\n%v", suffix, generic, legacy)
		}
	}
}

// TestOfflineIndexServesSearchAndSpaces covers an index built by the pinned
// indexer release: the tool list, the space list and a search narrowed by space.
func TestOfflineIndexServesSearchAndSpaces(t *testing.T) {
	dbPath := buildIndex(t, writeCorpus(t))
	session := startSession(t, dbPath)

	sendMCP(t, session.stdin, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
		"params":  map[string]any{},
	})
	toolsMsg := readMCP(t, session.reader, 15*time.Second)
	assertResponseID(t, toolsMsg, 2)
	assertHasTool(t, toolsMsg, "confluence.search")
	assertHasTool(t, toolsMsg, "confluence.list_spaces")
	assertHasTool(t, toolsMsg, "confluence.stats")
	assertHasTool(t, toolsMsg, "confluence.facets")

	spacesPayload := toolPayload(t, session.call(3, "confluence.list_spaces", map[string]any{}))
	if got := spacesPayload["schemaVersion"]; got != schemaVersion {
		t.Fatalf("schemaVersion = %v, want %q", got, schemaVersion)
	}
	if got := spacesPayload["count"]; got != float64(2) {
		t.Fatalf("count = %v, want 2", got)
	}
	spaces, ok := spacesPayload["spaces"].([]any)
	if !ok {
		t.Fatalf("spaces must be an array: %v", spacesPayload["spaces"])
	}
	if len(spaces) != 2 || spaces[0] != "ENG" || spaces[1] != "OPS" {
		t.Fatalf("spaces = %v, want [ENG OPS]", spaces)
	}

	scoped := toolPayload(t, session.call(4, "confluence.search", map[string]any{
		"query": "apple", "mode": "hybrid", "spaces": []string{"ENG"}, "topK": 5,
	}))
	if titles := resultTitles(t, scoped); len(titles) != 1 || titles[0] != "Apple Runbook" {
		t.Fatalf("ENG search returned %v, want [Apple Runbook]", titles)
	}

	// The same query in the other space returns that space's page: the ops page
	// mentions the word too, so the filter (not the text) decides the result.
	scopedOps := toolPayload(t, session.call(5, "confluence.search", map[string]any{
		"query": "apple", "mode": "hybrid", "spaces": []string{"OPS"},
	}))
	if titles := resultTitles(t, scopedOps); len(titles) != 1 || titles[0] != "On-call Handbook" {
		t.Fatalf("OPS search returned %v, want [On-call Handbook]", titles)
	}

	unknown := toolPayload(t, session.call(6, "confluence.search", map[string]any{
		"query": "apple", "mode": "hybrid", "spaces": []string{"NONE"},
	}))
	if unknown["results"] == nil {
		t.Fatal("an empty result set must be an empty array, not null")
	}
	if titles := resultTitles(t, unknown); len(titles) != 0 {
		t.Fatalf("unknown space returned %v, want no results", titles)
	}
}

// TestOfflineIndexSurfacesProviderMismatch covers what a user hits when the server
// resolves a different embedding configuration than the index was built with, and
// that lexical mode still works in that process.
func TestOfflineIndexSurfacesProviderMismatch(t *testing.T) {
	dbPath := buildIndex(t, writeCorpus(t))
	session := startSession(t, dbPath, "CONFLUENCE2MD_EMBEDDING_DIM=512")

	text, isError := toolResult(t, session.call(2, "confluence.search", map[string]any{
		"query": "apple", "mode": "hybrid",
	}))
	if !isError {
		t.Fatalf("expected a tool error for a mismatched provider, got: %s", text)
	}
	for _, want := range []string{"embedding mismatch", "bow-local", "mode=lexical", "CONFLUENCE2MD_EMBEDDING_*"} {
		if !strings.Contains(text, want) {
			t.Fatalf("mismatch error %q does not mention %q", text, want)
		}
	}

	lexical, lexicalError := toolResult(t, session.call(3, "confluence.search", map[string]any{
		"query": "apple", "mode": "lexical",
	}))
	if lexicalError {
		t.Fatalf("lexical search must not need matching embeddings: %s", lexical)
	}
}

// TestOfflineIndexShapesResults covers the v0.9.0 result-shaping arguments: grouping a
// page with its chunk count, the per-page cap, facets and canonical URLs.
func TestOfflineIndexShapesResults(t *testing.T) {
	dbPath := buildIndex(t, writeCorpus(t))
	session := startSession(t, dbPath)

	grouped := toolPayload(t, session.call(2, "confluence.search", map[string]any{
		"query": "deployment", "mode": "hybrid", "group": "document",
	}))
	if got := grouped["total"]; got != float64(1) {
		t.Fatalf("grouped total = %v, want 1 document", got)
	}
	results, ok := grouped["results"].([]any)
	if !ok || len(results) != 1 {
		t.Fatalf("grouped results = %v, want one page", grouped["results"])
	}
	page, ok := results[0].(map[string]any)
	if !ok {
		t.Fatalf("unexpected grouped result: %v", results[0])
	}
	if page["title"] != "Deployment Runbook" || page["chunkCount"] != float64(2) {
		t.Fatalf("grouped result = %v, want the page with chunkCount 2", page)
	}

	chunked := toolPayload(t, session.call(3, "confluence.search", map[string]any{
		"query": "deployment", "mode": "hybrid", "topK": 10,
	}))
	if got := chunked["count"]; got != float64(2) {
		t.Fatalf("chunked count = %v, want 2 chunks", got)
	}

	capped := toolPayload(t, session.call(4, "confluence.search", map[string]any{
		"query": "deployment", "mode": "hybrid", "maxPerPage": 1,
	}))
	if got := capped["count"]; got != float64(1) {
		t.Fatalf("capped count = %v, want 1 chunk", got)
	}

	apple := toolPayload(t, session.call(5, "confluence.search", map[string]any{
		"query": "apple", "mode": "hybrid", "topK": 5,
	}))
	appleResults, ok := apple["results"].([]any)
	if !ok || len(appleResults) == 0 {
		t.Fatalf("apple search returned no results: %v", apple)
	}
	first, ok := appleResults[0].(map[string]any)
	if !ok {
		t.Fatalf("unexpected apple result: %v", appleResults[0])
	}
	if first["canonicalUrl"] != "https://example.test/pages/2001-canonical" {
		t.Fatalf("canonicalUrl = %v, want the link the crawler recorded", first["canonicalUrl"])
	}
	if first["documentId"] != "default/2001" || first["sourceId"] != "default" || first["sourceType"] != "confluence" {
		t.Fatalf("source fields = %v / %v / %v, want default/2001, default, confluence",
			first["documentId"], first["sourceId"], first["sourceType"])
	}

	// Facets count the matching documents, not the returned rows: topK is 1 here.
	faceted := toolPayload(t, session.call(6, "confluence.search", map[string]any{
		"query": "apple", "mode": "hybrid", "facets": []string{"space", "author"}, "topK": 1,
	}))
	facets, ok := faceted["facets"].(map[string]any)
	if !ok {
		t.Fatalf("facets missing from the payload: %v", faceted)
	}
	spaces, ok := facets["space"].(map[string]any)
	if !ok || spaces["ENG"] != float64(1) || spaces["OPS"] != float64(1) {
		t.Fatalf("space facets = %v, want one page per space", facets["space"])
	}
	authors, ok := facets["author"].(map[string]any)
	if !ok || authors["Ada Lovelace"] != float64(2) || authors["Grace Hopper"] != float64(1) {
		t.Fatalf("author facets = %v, want Ada 2 and Grace 1", facets["author"])
	}
}

// TestOfflineConfigFileSuppliesTheIndexAndDefaults runs the server with a config file and
// no CONFLUENCE_INDEX_DB, then edits the file to show that no restart is needed.
func TestOfflineConfigFileSuppliesTheIndexAndDefaults(t *testing.T) {
	dbPath := buildIndex(t, writeCorpus(t))
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	writeConfigFile := func(topK int) {
		body := fmt.Sprintf("db:\n  path: %q\nquery:\n  top_k: %d\n", filepath.ToSlash(dbPath), topK)
		if err := os.WriteFile(configPath, []byte(body), 0o644); err != nil {
			t.Fatalf("write config: %v", err)
		}
	}
	writeConfigFile(1)

	session := startSession(t, "", "CONFLUENCE_INDEX_DB=", "CONFLUENCE_INDEX_CONFIG="+configPath)

	first := toolPayload(t, session.call(2, "confluence.search", map[string]any{"query": "apple", "mode": "lexical"}))
	if first["count"] != float64(1) {
		t.Fatalf("count = %v, want the configured top_k of 1", first["count"])
	}
	if got, _ := first["dbPath"].(string); got != filepath.ToSlash(dbPath) {
		t.Fatalf("dbPath = %q, want the one from the file", got)
	}

	writeConfigFile(2)
	second := toolPayload(t, session.call(3, "confluence.search", map[string]any{"query": "apple", "mode": "lexical"}))
	if second["count"] != float64(2) {
		t.Fatalf("count = %v, want 2 after the file changed without a restart", second["count"])
	}

	overridden := toolPayload(t, session.call(4, "confluence.search", map[string]any{"query": "apple", "mode": "lexical", "topK": 1}))
	if overridden["count"] != float64(1) {
		t.Fatalf("count = %v, want the topK argument to beat the file", overridden["count"])
	}
}

// TestOfflineFilesOnlyIndexHasNoSpaces checks that documents without a space or author
// neither break list_spaces nor the result fields.
func TestOfflineFilesOnlyIndexHasNoSpaces(t *testing.T) {
	notes := t.TempDir()
	if err := os.WriteFile(filepath.Join(notes, "notes.md"), []byte("# Notes\n\nA local apple note.\n"), 0o644); err != nil {
		t.Fatalf("write notes: %v", err)
	}

	dbPath := filepath.Join(t.TempDir(), "files.db")
	cmd := exec.Command(indexerBinary(t), "index", "--source", "notes="+notes, "--db", dbPath, "--rebuild")
	cmd.Env = append(os.Environ(), "CONFLUENCE2MD_EMBEDDING_PROVIDER=bow-local")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build files index: %v\n%s", err, out)
	}

	session := startSession(t, dbPath)

	spaces := toolPayload(t, session.call(2, "confluence.list_spaces", map[string]any{}))
	if spaces["count"] != float64(0) {
		t.Fatalf("count = %v, want 0", spaces["count"])
	}
	if list, ok := spaces["spaces"].([]any); !ok || len(list) != 0 {
		t.Fatalf("spaces = %v, want an empty array rather than null", spaces["spaces"])
	}

	search := toolPayload(t, session.call(3, "confluence.search", map[string]any{
		"query": "apple", "mode": "lexical", "facets": []string{"space", "author", "source"},
	}))
	results, _ := search["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results = %v, want the notes file", results)
	}
	first, _ := results[0].(map[string]any)
	if first["spaceKey"] != "" || first["sourceType"] != "files" {
		t.Fatalf("result = %v, want an empty spaceKey and sourceType files", first)
	}
}

// TestOfflineMultiSourceIndexListsFiltersAndFacetsSources builds one index from a
// Confluence corpus and a folder of plain files, then drives the source features.
func TestOfflineMultiSourceIndexListsFiltersAndFacetsSources(t *testing.T) {
	notes := t.TempDir()
	if err := os.WriteFile(filepath.Join(notes, "notes.md"), []byte("# Notes\n\nA local apple note.\n"), 0o644); err != nil {
		t.Fatalf("write notes: %v", err)
	}

	dbPath := filepath.Join(t.TempDir(), "multi.db")
	cmd := exec.Command(indexerBinary(t), "index",
		"--source", "wiki="+writeCorpus(t), "--source", "notes="+notes, "--db", dbPath, "--rebuild")
	cmd.Env = append(os.Environ(), "CONFLUENCE2MD_EMBEDDING_PROVIDER=bow-local")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build multi-source index: %v\n%s", err, out)
	}

	session := startSession(t, dbPath)

	listed := toolPayload(t, session.call(2, "confluence.list_sources", map[string]any{}))
	if listed["count"] != float64(2) {
		t.Fatalf("source count = %v, want 2: %v", listed["count"], listed)
	}
	sources, _ := listed["sources"].([]any)
	byID := map[string]map[string]any{}
	for _, raw := range sources {
		entry, _ := raw.(map[string]any)
		byID[fmt.Sprint(entry["id"])] = entry
	}
	if byID["wiki"]["type"] != "confluence" || byID["wiki"]["documents"] != float64(3) {
		t.Fatalf("wiki source = %v, want confluence with 3 documents", byID["wiki"])
	}
	if byID["notes"]["type"] != "files" || byID["notes"]["documents"] != float64(1) || byID["notes"]["chunks"] == nil {
		t.Fatalf("notes source = %v, want files with 1 document", byID["notes"])
	}

	filtered := toolPayload(t, session.call(3, "confluence.search", map[string]any{
		"query": "apple", "mode": "lexical", "sources": []string{"notes"},
	}))
	results, _ := filtered["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("filtered results = %v, want only the notes document", results)
	}
	first, _ := results[0].(map[string]any)
	if first["sourceId"] != "notes" || first["sourceType"] != "files" || first["documentId"] != "notes/notes.md" {
		t.Fatalf("filtered result = %v, want the notes file with a source-prefixed id", first)
	}

	faceted := toolPayload(t, session.call(4, "confluence.facets", map[string]any{"query": "apple", "mode": "lexical"}))
	buckets, _ := faceted["facets"].(map[string]any)
	bySource, ok := buckets["source"].(map[string]any)
	if !ok || bySource["wiki"] != float64(2) || bySource["notes"] != float64(1) {
		t.Fatalf("source facets = %v, want wiki 2 and notes 1", buckets["source"])
	}
}

// TestOfflineIndexReportsStatsAndFacets covers the two read-only tools: an index summary
// that explains an empty result set, and facet counts without result rows.
func TestOfflineIndexReportsStatsAndFacets(t *testing.T) {
	dbPath := buildIndex(t, writeCorpus(t))
	session := startSession(t, dbPath)

	stats := toolPayload(t, session.call(2, "confluence.stats", map[string]any{}))
	if stats["tool"] != "confluence.stats" {
		t.Fatalf("tool = %v, want confluence.stats", stats["tool"])
	}
	inner, ok := stats["stats"].(map[string]any)
	if !ok {
		t.Fatalf("stats payload missing: %v", stats)
	}
	if inner["documents"] != float64(3) || inner["chunks"] != float64(4) {
		t.Fatalf("documents/chunks = %v/%v, want 3/4", inner["documents"], inner["chunks"])
	}
	if name, _ := inner["vectorName"].(string); !strings.HasPrefix(name, "bow-local:") {
		t.Fatalf("vectorName = %v, want the stored bow-local identity", inner["vectorName"])
	}
	coverage, ok := inner["metadata"].(map[string]any)
	if !ok || coverage["documents"] != float64(3) || coverage["withAuthors"] != float64(3) {
		t.Fatalf("metadata coverage = %v, want three pages with authors", inner["metadata"])
	}
	corpus, ok := inner["corpus"].(map[string]any)
	if !ok || corpus["crawlCompletedAt"] != "2026-02-01T00:00:00Z" || corpus["indexedAt"] == "" {
		t.Fatalf("corpus = %v, want the crawl and the index timestamp", inner["corpus"])
	}

	facets := toolPayload(t, session.call(3, "confluence.facets", map[string]any{"query": "apple"}))
	if facets["tool"] != "confluence.facets" {
		t.Fatalf("tool = %v, want confluence.facets", facets["tool"])
	}
	if facets["total"] != float64(2) {
		t.Fatalf("total = %v, want 2 matching documents", facets["total"])
	}
	if _, hasResults := facets["results"]; hasResults {
		t.Fatalf("facets must not return result rows: %v", facets)
	}
	buckets, ok := facets["facets"].(map[string]any)
	if !ok {
		t.Fatalf("facets missing: %v", facets)
	}
	spaces, ok := buckets["space"].(map[string]any)
	if !ok || spaces["ENG"] != float64(1) || spaces["OPS"] != float64(1) {
		t.Fatalf("space facets = %v, want one page per space", buckets["space"])
	}
	authors, ok := buckets["author"].(map[string]any)
	if !ok || authors["Ada Lovelace"] != float64(2) || authors["Grace Hopper"] != float64(1) {
		t.Fatalf("author facets = %v, want Ada 2 and Grace 1", buckets["author"])
	}

	// A page with two matching chunks must still count once: the tool groups by document,
	// so the total agrees with the buckets instead of reporting chunks.
	multi := toolPayload(t, session.call(4, "confluence.facets", map[string]any{"query": "deployment"}))
	if multi["total"] != float64(1) {
		t.Fatalf("multi-chunk total = %v, want 1 document", multi["total"])
	}
	multiBuckets, ok := multi["facets"].(map[string]any)
	if !ok {
		t.Fatalf("multi-chunk facets missing: %v", multi)
	}
	multiSpaces, ok := multiBuckets["space"].(map[string]any)
	if !ok || multiSpaces["ENG"] != float64(1) {
		t.Fatalf("multi-chunk space facets = %v, want one page", multiBuckets["space"])
	}
}
