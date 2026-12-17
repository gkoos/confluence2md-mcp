package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeDocumentCorpus writes one page with text before the first heading, a repeated
// heading and non-ASCII text, plus a child page, so section indexes, code-point paging
// and the parent filter all have something to show.
func writeDocumentCorpus(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	metadata, err := json.Marshal(map[string]any{
		"pages": map[string]any{
			"3001": map[string]any{
				"local_path": "retries.md", "title": "Retry Policy", "space_key": "ENG",
				"last_modified_at": "2026-04-01T00:00:00Z", "version": 7,
			},
			"3002": map[string]any{
				"local_path": "child.md", "title": "Retry Child", "space_key": "ENG",
				"last_modified_at": "2026-04-02T00:00:00Z", "confluence_parent_id": "3001",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	files := map[string]string{
		"metadata.json": string(metadata),
		"retries.md": "Intro before headings.\n\n# Queue\n\n## Notes\n\nThe consumer retries três times.\n\n" +
			"# Topic\n\n## Notes\n\nThe publisher never retries.\n",
		"child.md": "# Child\n\nA child page about retries.\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

func TestOfflineDocumentToolsReadWholeDocumentsAndSections(t *testing.T) {
	session := startSession(t, buildIndex(t, writeDocumentCorpus(t)))

	sendMCP(t, session.stdin, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": map[string]any{}})
	toolsMsg := readMCP(t, session.reader, 15*time.Second)
	for _, name := range []string{"get_document", "get_section", "confluence.get_document", "confluence.get_section"} {
		assertHasTool(t, toolsMsg, name)
	}

	search := toolPayload(t, session.call(3, "search", map[string]any{"query": "publisher", "mode": "lexical", "topK": 1}))
	results, _ := search["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results = %v, want one", search["results"])
	}
	hit, _ := results[0].(map[string]any)
	metadata, _ := hit["metadata"].(map[string]any)
	if hit["section"] != "Topic > Notes" || hit["sectionIndex"] != float64(4) || metadata["version"] != float64(7) {
		t.Fatalf("hit = %v, want the second Notes section with the page metadata", hit)
	}

	section := toolPayload(t, session.call(4, "get_section", map[string]any{
		"documentId": hit["documentId"], "sectionIndex": hit["sectionIndex"],
	}))
	if section["content"] != "## Notes\n\nThe publisher never retries." || section["breadcrumb"] != "Topic > Notes" {
		t.Fatalf("section = %v", section)
	}
	if _, ok := section["nextOffset"]; ok {
		t.Fatalf("a whole section carries nextOffset: %v", section)
	}

	doc := toolPayload(t, session.call(5, "get_document", map[string]any{"documentId": hit["documentId"]}))
	content, _ := doc["content"].(string)
	sections, _ := doc["sections"].([]any)
	if !strings.HasPrefix(content, "Intro before headings.") || !strings.Contains(content, "três") || len(sections) != 5 {
		t.Fatalf("document = %v", doc)
	}
	info, _ := doc["document"].(map[string]any)
	if info["title"] != "Retry Policy" {
		t.Fatalf("document info = %v", info)
	}

	// Paging joins back to the whole text, and counts code points rather than bytes.
	total := int(doc["totalChars"].(float64))
	var paged strings.Builder
	offset := 0
	for id := 10; ; id++ {
		page := toolPayload(t, session.call(id, "get_document", map[string]any{
			"documentId": hit["documentId"], "maxChars": 7, "offset": offset,
		}))
		paged.WriteString(page["content"].(string))
		next, ok := page["nextOffset"]
		if !ok {
			break
		}
		offset = int(next.(float64))
	}
	if paged.String() != content || len([]rune(content)) != total {
		t.Fatalf("paged = %q (total %d), want %q", paged.String(), total, content)
	}

	atEnd := toolPayload(t, session.call(100, "get_document", map[string]any{"documentId": hit["documentId"], "offset": total}))
	if atEnd["content"] != "" {
		t.Fatalf("offset at the end = %v, want empty content", atEnd)
	}

	outline := toolPayload(t, session.call(101, "get_document", map[string]any{"documentId": hit["documentId"], "maxChars": 0}))
	if outline["content"] != "" || outline["nextOffset"] != float64(0) || len(outline["sections"].([]any)) != 5 || outline["document"] == nil {
		t.Fatalf("maxChars 0 = %v, want metadata and sections without text", outline)
	}

	for i, tc := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"get_document", map[string]any{"documentId": hit["documentId"], "offset": total + 1}, "past the end"},
		{"get_document", map[string]any{"documentId": "nope/1"}, "documentId of a search result"},
		{"get_section", map[string]any{"documentId": hit["documentId"], "sectionIndex": 99}, "Call get_document"},
		{"get_section", map[string]any{"documentId": hit["documentId"], "sectionIndex": -1}, ">= 0"},
		{"get_section", map[string]any{"documentId": hit["documentId"]}, "sectionIndex"},
		{"get_section", map[string]any{"documentId": hit["documentId"], "sectionIndex": nil}, "sectionIndex"},
		{"get_document", map[string]any{"documentId": hit["documentId"], "maxChars": -1}, "maxChars"},
	} {
		text, isError := toolResult(t, session.call(200+i, tc.tool, tc.args))
		if !isError || !strings.Contains(text, tc.want) {
			t.Fatalf("%s %v = %q (error=%v), want an error mentioning %q", tc.tool, tc.args, text, isError, tc.want)
		}
	}

	children := toolPayload(t, session.call(300, "search", map[string]any{"query": "retries", "mode": "lexical", "parentId": "3001"}))
	if titles := resultTitles(t, children); len(titles) != 1 || titles[0] != "Retry Child" {
		t.Fatalf("parentId search returned %v, want [Retry Child]", titles)
	}
}
