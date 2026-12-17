package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gkoos/confluence2md-indexer/pkg/indexerapi"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// serverName is the display name an MCP client shows for this server.
const serverName = "Confluence MCP"

// version is the build identity reported to MCP clients and written to the
// startup log. Release builds stamp it through ldflags; an unstamped build
// reports "dev".
var version = "dev"

// schemaVersion mirrors the indexer's output contract, so a payload from this
// server and one from the indexer describe themselves identically.
const schemaVersion = indexerapi.OutputSchemaVersion

// tools lists every tool by its generic name. Each is registered twice: as
// confluence.<suffix>, which existing clients use, and as the bare <suffix>, which
// reads naturally once an index holds sources other than Confluence.
var tools = []struct {
	suffix   string
	register func(*server.MCPServer, string)
}{
	{"search", searchTool},
	{"list_spaces", listSpacesTool},
	{"list_sources", listSourcesTool},
	{"stats", statsTool},
	{"facets", facetsTool},
	{"get_document", getDocumentTool},
	{"get_section", getSectionTool},
}

// toolNames returns the names one tool answers to; the payload's tool field echoes the
// name the client called.
func toolNames(suffix string) []string {
	return []string{"confluence." + suffix, suffix}
}

func main() {
	s := server.NewMCPServer(
		serverName,
		version,
		server.WithToolCapabilities(false),
		server.WithRecovery(),
	)

	for _, tool := range tools {
		for _, name := range toolNames(tool.suffix) {
			tool.register(s, name)
		}
	}

	startupDB, err := dbPathFor(nil)
	if err != nil {
		// The file is read again on every call, so fixing it needs no restart.
		log.Printf("warning: %v", err)
		startupDB = defaultDBFile
	}
	log.Printf("starting %s %s: dbPath=%s", serverName, version, startupDB)
	if err := server.ServeStdio(s); err != nil {
		log.Printf("server error: %v", err)
		os.Exit(1)
	}
}

// searchTool registers the search tool under one name.
func searchTool(s *server.MCPServer, name string) {
	tool := mcp.NewTool(name,
		append([]mcp.ToolOption{
			mcp.WithDescription("Search indexed Confluence content from a local SQLite DB. Results are excerpts (chunks), " +
				"not whole pages: an excerpt can lack its surrounding context, the page's decision status, " +
				"or qualifications stated elsewhere. Before relying on one, read its whole section with get_section " +
				"(documentId, sectionIndex) or the whole page with get_document. Each result's metadata carries the page's dates and version"),
		}, searchArgumentOptions()...)...)

	s.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := request.GetArguments()

		queryText, err := request.RequireString("query")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		req, effectiveDBPath, err := buildQueryRequest(queryText, args, time.Now().UTC())
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		resp, err := indexerapi.Query(ctx, effectiveDBPath, req)
		if err != nil {
			return mcp.NewToolResultError(queryError(effectiveDBPath, err)), nil
		}

		// An empty result set is an empty array rather than null, so a client can
		// iterate the field without a nil check.
		results := resp.Results
		if results == nil {
			results = []indexerapi.QueryResult{}
		}

		payload := map[string]any{
			"schemaVersion": schemaVersion,
			"tool":          name,
			"dbPath":        effectiveDBPath,
			"request":       req,
			"count":         len(results),
			"total":         resp.Total,
			"results":       results,
		}
		if len(resp.Facets) > 0 {
			payload["facets"] = resp.Facets
		}
		b, _ := json.MarshalIndent(payload, "", "  ")
		return mcp.NewToolResultText(string(b)), nil
	})
}

// busyGuidance tells a client that a locked index is a passing condition.
const busyGuidance = "The index is locked by another process, usually an indexing run that is rewriting it. " +
	"This is temporary: retry the call in a few seconds."

// withBusyGuidance appends the retry advice when err is the indexer's busy error.
func withBusyGuidance(message string, err error) string {
	if errors.Is(err, indexerapi.ErrBusy) {
		return message + "\n\n" + busyGuidance
	}

	return message
}

// queryError explains the failures a caller can act on. The indexer reports what
// is wrong; this adds what a client of this server can do about it.
func queryError(dbPath string, err error) string {
	message := fmt.Sprintf("query failed for %s: %v", dbPath, err)

	if errors.Is(err, indexerapi.ErrBusy) {
		return withBusyGuidance(message, err)
	}

	switch {
	case strings.Contains(message, "embedding mismatch:"):
		return message + "\n\nThis index was built with a different embedding configuration than the query " +
			"resolved. Set the CONFLUENCE2MD_EMBEDDING_* variables to match the provider used at index time, " +
			"or retry with mode=lexical, which needs no embeddings."
	case strings.Contains(message, "holds no embeddings"):
		return message + "\n\nThis index carries no vectors. Rebuild it with an embedding provider, or use mode=lexical."
	case strings.Contains(message, "holds no index yet"):
		return message + "\n\nBuild the index first: confluence2md-indexer index <folder>."
	case strings.Contains(message, "requires embeddings, but they are disabled"):
		return message + "\n\nEmbeddings are switched off for this server. Unset CONFLUENCE2MD_EMBEDDING_SKIP " +
			"(or select a provider) and retry, or use mode=lexical."
	}

	return message
}

func getString(args map[string]any, key, fallback string) string {
	v, ok := args[key]
	if !ok || v == nil {
		return fallback
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return fallback
	}
	return s
}

func getFloat(args map[string]any, key string, fallback float64) float64 {
	v, ok := args[key]
	if !ok || v == nil {
		return fallback
	}
	n, ok := v.(float64)
	if ok {
		return n
	}
	if s, ok := v.(string); ok {
		if parsed, err := strconv.ParseFloat(s, 64); err == nil {
			return parsed
		}
	}
	return fallback
}

func getInt(args map[string]any, key string, fallback int) int {
	v, ok := args[key]
	if !ok || v == nil {
		return fallback
	}
	n, ok := v.(float64)
	if ok {
		return int(n)
	}
	if i, ok := v.(int); ok {
		return i
	}
	if s, ok := v.(string); ok {
		if parsed, err := strconv.Atoi(s); err == nil {
			return parsed
		}
	}
	return fallback
}

// queryRequestFromArgs maps MCP arguments onto the indexer request. Now is a
// parameter so a relative updatedSince is reproducible in tests.
//
// Arguments win over the environment: the indexer fills only the embedding
// fields this function leaves empty, so an override here cannot be undone by a
// CONFLUENCE2MD_EMBEDDING_* variable.
func queryRequestFromArgs(text string, args map[string]any, now time.Time, defaults indexerapi.QueryRequest) (indexerapi.QueryRequest, error) {
	req := indexerapi.QueryRequest{
		Text:       text,
		Mode:       getString(args, "mode", defaults.Mode),
		Fusion:     getString(args, "fusion", defaults.Fusion),
		Alpha:      getFloat(args, "alpha", defaults.Alpha),
		RRFK:       getInt(args, "rrfK", defaults.RRFK),
		TopK:       getInt(args, "topK", defaults.TopK),
		Offset:     getInt(args, "offset", 0),
		Limit:      getInt(args, "limit", 0),
		CandidateK: getInt(args, "candidateK", defaults.CandidateK),
		Expand:     getInt(args, "expand", defaults.Expand),
		Group:      getString(args, "group", ""),
		MaxPerPage: getInt(args, "maxPerPage", 0),
		Facets:     getStrings(args, "facets"),

		SourceWeights: defaults.SourceWeights,
		Priors:        defaults.Priors,
	}
	req.Priors.Now = now

	if req.Group != "" && req.Group != "document" {
		return indexerapi.QueryRequest{}, fmt.Errorf("group must be \"document\" when it is set")
	}
	if req.MaxPerPage < 0 {
		return indexerapi.QueryRequest{}, fmt.Errorf("maxPerPage must be >= 0")
	}

	req.Filters.SpaceKey = getString(args, "spaceKey", "")
	req.Filters.Spaces = getStrings(args, "spaces")
	req.Filters.Sources = getStrings(args, "sources")
	req.Filters.PageID = getString(args, "pageId", "")
	req.Filters.ParentID = getString(args, "parentId", "")
	req.Filters.FromDate = getString(args, "fromDate", "")
	req.Filters.ToDate = getString(args, "toDate", "")
	req.Filters.Host = getString(args, "host", "")
	req.Filters.Author = getString(args, "author", "")
	req.Filters.CreatedBy = getString(args, "createdBy", "")
	req.Filters.ModifiedBy = getString(args, "modifiedBy", "")
	req.Filters.SeedOnly = getBool(args, "seedOnly", false)
	req.Filters.HasAttachments = getBool(args, "hasAttachments", false)

	depthMin, hasDepthMin := optionalInt(args, "depthMin")
	depthMax, hasDepthMax := optionalInt(args, "depthMax")
	if depthMin < 0 || depthMax < 0 {
		return indexerapi.QueryRequest{}, fmt.Errorf("depthMin and depthMax must be >= 0")
	}
	if hasDepthMin && hasDepthMax && depthMin > depthMax {
		return indexerapi.QueryRequest{}, fmt.Errorf("depthMin must not be greater than depthMax")
	}
	if hasDepthMin {
		req.Filters.DepthMin = &depthMin
	}
	if hasDepthMax {
		req.Filters.DepthMax = &depthMax
	}

	updatedSince, err := updatedSinceBound(getString(args, "updatedSince", ""), now)
	if err != nil {
		return indexerapi.QueryRequest{}, err
	}
	req.Filters.UpdatedSince = updatedSince

	// Embedding overrides. A literal API key is deliberately not an argument: it
	// would travel through the client conversation and the server log, so callers
	// name the variable that holds it instead.
	req.Embedding.Provider = getString(args, "embeddingProvider", "")
	req.Embedding.Model = getString(args, "embeddingModel", "")
	req.Embedding.BaseURL = getString(args, "embeddingBaseURL", "")
	req.Embedding.APIKeyEnv = getString(args, "embeddingApiKeyEnv", "")
	req.Embedding.AuthHeader = getString(args, "embeddingAuthHeader", "")
	req.Embedding.AuthScheme = getString(args, "embeddingAuthScheme", "")
	req.Embedding.DocPrefix = getString(args, "embeddingDocumentPrefix", "")
	req.Embedding.QueryPrefix = getString(args, "embeddingQueryPrefix", "")
	req.Embedding.Context = getStrings(args, "embeddingContext")
	req.Embedding.Skip = getBool(args, "embeddingSkip", false)

	dimension, hasDimension := optionalInt(args, "embeddingDim")
	if hasDimension {
		if dimension < 0 {
			return indexerapi.QueryRequest{}, fmt.Errorf("embeddingDim must be >= 0")
		}
		req.Embedding.Dimension = dimension
	}

	return req, nil
}

// updatedSinceBound turns the caller's value into the absolute lower bound the
// index compares against, mirroring the indexer's --updated-since: a relative age
// such as 30d, 2w or 12h is subtracted from now, while an absolute timestamp is
// normalised to RFC3339.
func updatedSinceBound(value string, now time.Time) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", nil
	}

	if age, ok := relativeAge(trimmed); ok {
		if age <= 0 {
			return "", nil
		}
		return now.Add(-age).Format(time.RFC3339), nil
	}

	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.UTC().Format(time.RFC3339), nil
		}
	}

	return "", fmt.Errorf("updatedSince must be an age such as 30d, 2w or 12h, or a date such as 2026-01-01")
}

// relativeAge reports the duration of an age expression. Days and weeks are
// accepted next to Go durations, which is the syntax the indexer accepts.
func relativeAge(value string) (time.Duration, bool) {
	if amount, unit, ok := splitAmountUnit(value); ok {
		switch unit {
		case "d", "day", "days":
			return time.Duration(amount) * 24 * time.Hour, true
		case "w", "week", "weeks":
			return time.Duration(amount) * 7 * 24 * time.Hour, true
		}
	}

	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, false
	}

	return duration, true
}

// splitAmountUnit splits a leading integer from a unit suffix ("30d" -> 30, "d").
func splitAmountUnit(value string) (int, string, bool) {
	digits := 0
	for digits < len(value) && value[digits] >= '0' && value[digits] <= '9' {
		digits++
	}
	if digits == 0 || digits == len(value) {
		return 0, "", false
	}

	amount, err := strconv.Atoi(value[:digits])
	if err != nil {
		return 0, "", false
	}

	return amount, strings.TrimSpace(strings.ToLower(value[digits:])), true
}

// getBool reads a boolean argument, accepting the strings a client may send.
func getBool(args map[string]any, key string, fallback bool) bool {
	v, ok := args[key]
	if !ok || v == nil {
		return fallback
	}
	if b, ok := v.(bool); ok {
		return b
	}
	if s, ok := v.(string); ok {
		if parsed, err := strconv.ParseBool(strings.TrimSpace(s)); err == nil {
			return parsed
		}
	}
	return fallback
}

// getStrings reads a list argument, accepting both a JSON array and the
// comma-separated form a client may send for convenience.
func getStrings(args map[string]any, key string) []string {
	v, ok := args[key]
	if !ok || v == nil {
		return nil
	}

	var values []string
	switch typed := v.(type) {
	case []string:
		values = typed
	case []any:
		for _, item := range typed {
			if s, ok := item.(string); ok {
				values = append(values, s)
			}
		}
	case string:
		values = strings.Split(typed, ",")
	}

	var cleaned []string
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}

	return cleaned
}

// optionalInt reports an integer argument and whether the caller supplied it, so a
// meaningful zero (depth 0 is a seed page) is not mistaken for "unset".
func optionalInt(args map[string]any, key string) (int, bool) {
	if _, ok := args[key]; !ok {
		return 0, false
	}
	return getInt(args, key, 0), true
}
