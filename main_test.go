package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gkoos/confluence2md-indexer/pkg/indexerapi"
)

// The indexer messages below are quoted verbatim from confluence2md-indexer
// v0.9.0, so a change in wording surfaces here rather than in a tool result.
func TestQueryErrorAddsActionableGuidance(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		contains []string
	}{
		{
			name: "embedding mismatch",
			err: errors.New(
				`query: embedding mismatch: index vectors are "bow-local:fnv1a@256" but the configured provider is ` +
					`"bow-local:fnv1a@512"; re-index with --rebuild, select the stored provider, or query with --mode lexical`,
			),
			contains: []string{"embedding mismatch", "CONFLUENCE2MD_EMBEDDING_*", "mode=lexical"},
		},
		{
			name: "index without vectors",
			err: errors.New(
				`query: the index holds no embeddings to search with "bow-local:fnv1a@256"; ` +
					`re-index with --embedding bow-local, or query with --mode lexical`,
			),
			contains: []string{"holds no embeddings", "Rebuild it with an embedding provider"},
		},
		{
			name:     "file without an index",
			err:      errors.New(`this file holds no index yet; build one with: confluence2md-indexer index <folder>`),
			contains: []string{"confluence2md-indexer index <folder>"},
		},
		{
			name: "embeddings disabled",
			err: errors.New(
				`query mode "hybrid" requires embeddings, but they are disabled ` +
					`(drop --skip-embeddings or select a provider with --embedding)`,
			),
			contains: []string{"CONFLUENCE2MD_EMBEDDING_SKIP", "mode=lexical"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := queryError("/tmp/index.db", tc.err)

			if !strings.Contains(got, "/tmp/index.db") {
				t.Fatalf("query error does not name the database: %q", got)
			}
			if !strings.Contains(got, tc.err.Error()) {
				t.Fatalf("query error does not keep the indexer message: %q", got)
			}
			for _, want := range tc.contains {
				if !strings.Contains(got, want) {
					t.Fatalf("query error %q does not contain %q", got, want)
				}
			}
		})
	}
}

// A locked index is temporary, so every tool that reads one names it as retryable.
func TestBusyIndexIsReportedAsRetryable(t *testing.T) {
	busy := fmt.Errorf("acquire index lock: %w", indexerapi.ErrBusy)

	for name, message := range map[string]string{
		"search":       queryError("/tmp/index.db", busy),
		"stats":        statsError("/tmp/index.db", busy),
		"list_spaces":  withBusyGuidance("read spaces from /tmp/index.db: "+busy.Error(), busy),
		"list_sources": withBusyGuidance("list_sources failed for /tmp/index.db: "+busy.Error(), busy),
	} {
		if !strings.Contains(message, busy.Error()) || !strings.Contains(message, "retry the call") {
			t.Fatalf("%s: message %q must keep the indexer text and say to retry", name, message)
		}
	}

	if got := withBusyGuidance("other failure", errors.New("other failure")); got != "other failure" {
		t.Fatalf("a different failure must pass through unchanged, got %q", got)
	}
}

func TestQueryErrorPassesUnknownFailuresThrough(t *testing.T) {
	got := queryError("/tmp/index.db", errors.New("some unexpected failure"))
	want := "query failed for /tmp/index.db: some unexpected failure"

	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestSchemaVersionMatchesIndexerContract(t *testing.T) {
	if schemaVersion == "" {
		t.Fatal("schemaVersion must mirror the indexer output contract")
	}
}

func TestStatsErrorKeepsTheIndexerMessage(t *testing.T) {
	got := statsError("/tmp/index.db", errors.New("this file holds no index yet"))
	want := "stats failed for /tmp/index.db: this file holds no index yet"

	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestQueryRequestFromArgsDefaults(t *testing.T) {
	req, err := queryRequestFromArgs("page", map[string]any{}, time.Now().UTC(), builtinDefaults(t))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if req.Mode != "hybrid" || req.Fusion != "weighted" || req.Alpha != 0.70 {
		t.Fatalf("unexpected retrieval defaults: mode=%q fusion=%q alpha=%v", req.Mode, req.Fusion, req.Alpha)
	}
	if req.RRFK != 60 || req.TopK != 10 || req.CandidateK != 50 || req.Offset != 0 || req.Limit != 0 || req.Expand != 0 {
		t.Fatalf("unexpected numeric defaults: %+v", req)
	}
	if req.Filters.DepthMin != nil || req.Filters.DepthMax != nil {
		t.Fatal("depth bounds must stay unset when the caller does not supply them")
	}
	if req.Filters.SeedOnly || req.Filters.HasAttachments || req.Filters.UpdatedSince != "" {
		t.Fatalf("unexpected filter defaults: %+v", req.Filters)
	}
	if req.Group != "" || req.MaxPerPage != 0 || len(req.Facets) != 0 {
		t.Fatalf("result shaping must stay off by default: group=%q maxPerPage=%d facets=%v", req.Group, req.MaxPerPage, req.Facets)
	}
	if len(req.Embedding.Context) != 0 {
		t.Fatalf("no context header unless the caller names one: %v", req.Embedding.Context)
	}
	if req.Embedding.Provider != "" || req.Embedding.Model != "" || req.Embedding.Dimension != 0 || req.Embedding.Skip {
		t.Fatalf("embedding overrides must stay empty so the environment applies: %+v", req.Embedding)
	}
}

func TestQueryRequestFromArgsMapsResultShaping(t *testing.T) {
	args := map[string]any{
		"group":      "document",
		"maxPerPage": float64(1),
		"facets":     []any{"space", "author"},
	}

	req, err := queryRequestFromArgs("page", args, time.Now().UTC(), builtinDefaults(t))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if req.Group != "document" {
		t.Fatalf("group = %q, want document", req.Group)
	}
	if req.MaxPerPage != 1 {
		t.Fatalf("maxPerPage = %d, want 1", req.MaxPerPage)
	}
	if len(req.Facets) != 2 || req.Facets[0] != "space" || req.Facets[1] != "author" {
		t.Fatalf("facets = %v, want [space author]", req.Facets)
	}
}

func TestQueryRequestFromArgsAcceptsCommaSeparatedFacets(t *testing.T) {
	req, err := queryRequestFromArgs("page", map[string]any{"facets": "space, author"}, time.Now().UTC(), builtinDefaults(t))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(req.Facets) != 2 || req.Facets[0] != "space" || req.Facets[1] != "author" {
		t.Fatalf("facets = %v, want [space author]", req.Facets)
	}
}

func TestQueryRequestFromArgsMapsMetadataFilters(t *testing.T) {
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	args := map[string]any{
		"spaceKey":       "ENG",
		"spaces":         []any{"ENG", "OPS"},
		"pageId":         "1001",
		"parentId":       "1000",
		"fromDate":       "2026-01-01",
		"toDate":         "2026-02-01",
		"host":           "wiki.example.com",
		"author":         "Ada Lovelace",
		"createdBy":      "Ada Lovelace",
		"modifiedBy":     "Grace Hopper",
		"depthMin":       float64(0),
		"depthMax":       float64(3),
		"seedOnly":       true,
		"hasAttachments": true,
		"updatedSince":   "30d",
	}

	req, err := queryRequestFromArgs("page", args, now, builtinDefaults(t))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if req.Filters.SpaceKey != "ENG" || req.Filters.PageID != "1001" || req.Filters.ParentID != "1000" || req.Filters.Host != "wiki.example.com" {
		t.Fatalf("unexpected identity filters: %+v", req.Filters)
	}
	if len(req.Filters.Spaces) != 2 || req.Filters.Spaces[0] != "ENG" || req.Filters.Spaces[1] != "OPS" {
		t.Fatalf("unexpected spaces: %v", req.Filters.Spaces)
	}
	if req.Filters.Author != "Ada Lovelace" || req.Filters.CreatedBy != "Ada Lovelace" || req.Filters.ModifiedBy != "Grace Hopper" {
		t.Fatalf("unexpected author filters: %+v", req.Filters)
	}
	if req.Filters.DepthMin == nil || *req.Filters.DepthMin != 0 {
		t.Fatal("depthMin 0 is a seed page and must be preserved")
	}
	if req.Filters.DepthMax == nil || *req.Filters.DepthMax != 3 {
		t.Fatal("depthMax 3 must be preserved")
	}
	if !req.Filters.SeedOnly || !req.Filters.HasAttachments {
		t.Fatalf("unexpected boolean filters: %+v", req.Filters)
	}
	if want := "2026-08-21T12:00:00Z"; req.Filters.UpdatedSince != want {
		t.Fatalf("updatedSince = %q, want %q", req.Filters.UpdatedSince, want)
	}
}

func TestQueryRequestFromArgsMapsSources(t *testing.T) {
	for name, value := range map[string]any{
		"array":     []any{"wiki", "notes"},
		"separated": "wiki, notes ,",
	} {
		req, err := queryRequestFromArgs("page", map[string]any{"sources": value}, time.Now().UTC(), builtinDefaults(t))
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", name, err)
		}
		if len(req.Filters.Sources) != 2 || req.Filters.Sources[0] != "wiki" || req.Filters.Sources[1] != "notes" {
			t.Fatalf("%s: sources = %v, want [wiki notes]", name, req.Filters.Sources)
		}
	}
}

func TestQueryRequestFromArgsAcceptsCommaSeparatedSpaces(t *testing.T) {
	req, err := queryRequestFromArgs("page", map[string]any{"spaces": "ENG, OPS ,"}, time.Now().UTC(), builtinDefaults(t))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(req.Filters.Spaces) != 2 || req.Filters.Spaces[0] != "ENG" || req.Filters.Spaces[1] != "OPS" {
		t.Fatalf("unexpected spaces: %v", req.Filters.Spaces)
	}
}

func TestQueryRequestFromArgsMapsEmbeddingOverrides(t *testing.T) {
	args := map[string]any{
		"embeddingProvider":       "openai",
		"embeddingModel":          "text-embedding-3-small",
		"embeddingDim":            float64(1024),
		"embeddingBaseURL":        "https://api.example.com/v1",
		"embeddingApiKeyEnv":      "MY_KEY",
		"embeddingAuthHeader":     "X-Api-Key",
		"embeddingAuthScheme":     "Bearer",
		"embeddingSkip":           false,
		"embeddingDocumentPrefix": "passage: ",
		"embeddingQueryPrefix":    "query: ",
	}

	req, err := queryRequestFromArgs("page", args, time.Now().UTC(), builtinDefaults(t))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if req.Embedding.Provider != "openai" || req.Embedding.Model != "text-embedding-3-small" || req.Embedding.Dimension != 1024 {
		t.Fatalf("unexpected provider override: %+v", req.Embedding)
	}
	if req.Embedding.BaseURL != "https://api.example.com/v1" || req.Embedding.APIKeyEnv != "MY_KEY" {
		t.Fatalf("unexpected endpoint override: %+v", req.Embedding)
	}
	if req.Embedding.AuthHeader != "X-Api-Key" || req.Embedding.AuthScheme != "Bearer" {
		t.Fatalf("unexpected auth override: %+v", req.Embedding)
	}
	if req.Embedding.DocPrefix != "passage: " || req.Embedding.QueryPrefix != "query: " {
		t.Fatalf("prefixes must keep their exact whitespace: %+v", req.Embedding)
	}
}

func TestQueryRequestFromArgsMapsEmbeddingContext(t *testing.T) {
	// An index built with a document context header can only be queried when the same
	// selection is named here, exactly like the prefixes.
	req, err := queryRequestFromArgs("page", map[string]any{
		"embeddingContext": []any{"title", "space"},
	}, time.Now().UTC(), builtinDefaults(t))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(req.Embedding.Context) != 2 || req.Embedding.Context[0] != "title" || req.Embedding.Context[1] != "space" {
		t.Fatalf("embedding context = %v, want [title space]", req.Embedding.Context)
	}
}

func TestQueryRequestFromArgsRejectsInvalidArguments(t *testing.T) {
	tests := []struct {
		name     string
		args     map[string]any
		contains string
	}{
		{name: "negative depthMin", args: map[string]any{"depthMin": float64(-1)}, contains: ">= 0"},
		{name: "depth range inverted", args: map[string]any{"depthMin": float64(3), "depthMax": float64(1)}, contains: "depthMin"},
		{name: "negative dimension", args: map[string]any{"embeddingDim": float64(-1)}, contains: "embeddingDim"},
		{name: "unparsable age", args: map[string]any{"updatedSince": "yesterday"}, contains: "30d"},
		{name: "negative page cap", args: map[string]any{"maxPerPage": float64(-1)}, contains: "maxPerPage"},
		{name: "unknown group", args: map[string]any{"group": "chunk"}, contains: "document"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := queryRequestFromArgs("page", tc.args, time.Now().UTC(), builtinDefaults(t)); err == nil {
				t.Fatal("expected an error")
			} else if !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("error %q does not mention %q", err, tc.contains)
			}
		})
	}
}

func TestUpdatedSinceBound(t *testing.T) {
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		value string
		want  string
	}{
		{value: "", want: ""},
		{value: "30d", want: "2026-08-21T12:00:00Z"},
		{value: "2w", want: "2026-09-06T12:00:00Z"},
		{value: "12h", want: "2026-09-20T00:00:00Z"},
		{value: "0d", want: ""},
		{value: "2026-01-01", want: "2026-01-01T00:00:00Z"},
		{value: "2026-01-01T05:30:00Z", want: "2026-01-01T05:30:00Z"},
	}

	for _, tc := range tests {
		t.Run(tc.value, func(t *testing.T) {
			got, err := updatedSinceBound(tc.value, now)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// builtinDefaults is what the settings yield when no configuration file is set.
func builtinDefaults(t *testing.T) indexerapi.QueryRequest {
	t.Helper()

	defaults, err := (&indexerapi.Settings{}).QueryDefaults()
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	return defaults
}
