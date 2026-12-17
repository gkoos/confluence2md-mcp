package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/gkoos/confluence2md-indexer/pkg/indexerapi"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	defaultMaxChars = 20000
	maxMaxChars     = 100000
)

func pagingOptions() []mcp.ToolOption {
	return []mcp.ToolOption{
		mcp.WithString("dbPath",
			mcp.Description("Optional path to SQLite DB. Defaults to CONFLUENCE_INDEX_DB or confluence2md-index.db"),
		),
		mcp.WithNumber("maxChars",
			mcp.Description(fmt.Sprintf("Most characters (Unicode code points) of text to return. Default %d, max %d. "+
				"0 returns no text, only the metadata (and get_document's section list)", defaultMaxChars, maxMaxChars)),
		),
		mcp.WithNumber("offset",
			mcp.Description("Character offset to start from. Pass the previous call's nextOffset to read on"),
		),
	}
}

// getDocumentTool registers get_document, which returns a document's full text as it was
// before chunking, so a client can read past the chunk a search returned.
func getDocumentTool(s *server.MCPServer, name string) {
	tool := mcp.NewTool(name,
		append([]mcp.ToolOption{
			mcp.WithDescription("Read a whole indexed document by the documentId of a search result: its full text, " +
				"its metadata (created and modified dates, version, parent page) and its list of sections. " +
				"Use it to establish what a search excerpt leaves out: the surrounding context, the status and date of a decision, " +
				"and qualifications, exceptions or amendments stated elsewhere on the page. " +
				"maxChars 0 returns only the metadata and section list. Long documents are returned in pages; follow nextOffset"),
			mcp.WithString("documentId", mcp.Required(), mcp.Description("The documentId of a search result")),
		}, pagingOptions()...)...)

	s.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := request.GetArguments()
		documentID, err := request.RequireString("documentId")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		maxChars, offset, err := pagingArguments(args)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		effectiveDBPath, err := dbPathFor(args)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		doc, err := indexerapi.GetDocument(ctx, effectiveDBPath, documentID)
		if err != nil {
			return mcp.NewToolResultError(documentError(effectiveDBPath, documentID, err)), nil
		}

		payload := map[string]any{
			"schemaVersion": schemaVersion,
			"tool":          name,
			"dbPath":        effectiveDBPath,
			"document":      doc.DocumentInfo,
			"sections":      doc.Sections,
		}
		if err := addPage(payload, doc.Content, offset, maxChars); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		b, _ := json.MarshalIndent(payload, "", "  ")
		return mcp.NewToolResultText(string(b)), nil
	})
}

// getSectionTool registers get_section, which returns the whole section a search result's
// chunk belongs to.
func getSectionTool(s *server.MCPServer, name string) {
	tool := mcp.NewTool(name,
		append([]mcp.ToolOption{
			mcp.WithDescription("Read one whole section of an indexed document by the documentId and sectionIndex " +
				"of a search result, or an index from get_document's sections. " +
				"Use it to read the full context of a search excerpt, including conditions and caveats stated in the same section. " +
				"Long sections are returned in pages; follow nextOffset"),
			mcp.WithString("documentId", mcp.Required(), mcp.Description("The documentId of a search result")),
			mcp.WithNumber("sectionIndex", mcp.Required(), mcp.Description("The sectionIndex of a search result")),
		}, pagingOptions()...)...)

	s.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := request.GetArguments()
		documentID, err := request.RequireString("documentId")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if v, ok := args["sectionIndex"]; !ok || v == nil {
			return mcp.NewToolResultError(`required argument "sectionIndex" not found`), nil
		}
		sectionIndex, err := intArgument(args, "sectionIndex", 0, 0, math.MaxInt)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		maxChars, offset, err := pagingArguments(args)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		effectiveDBPath, err := dbPathFor(args)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		section, err := indexerapi.GetSection(ctx, effectiveDBPath, documentID, sectionIndex)
		if err != nil {
			return mcp.NewToolResultError(documentError(effectiveDBPath, documentID, err)), nil
		}

		payload := map[string]any{
			"schemaVersion": schemaVersion,
			"tool":          name,
			"dbPath":        effectiveDBPath,
			"document":      section.Document,
			"sectionIndex":  section.Index,
		}
		if section.Breadcrumb != "" {
			payload["breadcrumb"] = section.Breadcrumb
		}
		if err := addPage(payload, section.Text, offset, maxChars); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		b, _ := json.MarshalIndent(payload, "", "  ")
		return mcp.NewToolResultText(string(b)), nil
	})
}

func pagingArguments(args map[string]any) (maxChars int, offset int, err error) {
	maxChars, err = intArgument(args, "maxChars", defaultMaxChars, 0, maxMaxChars)
	if err != nil {
		return 0, 0, err
	}
	offset, err = intArgument(args, "offset", 0, 0, math.MaxInt)
	return maxChars, offset, err
}

// addPage adds one page of text to payload. Offsets count code points, so a page never
// splits a character. nextOffset is set only while text remains.
func addPage(payload map[string]any, text string, offset, maxChars int) error {
	runes := []rune(text)
	total := len(runes)
	if offset > total {
		return fmt.Errorf("offset %d is past the end of the text (%d characters)", offset, total)
	}
	end := min(offset+maxChars, total)

	payload["content"] = string(runes[offset:end])
	payload["offset"] = offset
	payload["totalChars"] = total
	if end < total {
		payload["nextOffset"] = end
	}
	return nil
}

// intArgument reads an integer argument strictly: a value that is not a whole number in
// [lowest, highest] is an error rather than a silent fallback.
func intArgument(args map[string]any, key string, fallback, lowest, highest int) (int, error) {
	v, ok := args[key]
	if !ok || v == nil {
		return fallback, nil
	}

	var n int
	switch typed := v.(type) {
	case float64:
		if typed != math.Trunc(typed) || typed < math.MinInt || typed >= math.MaxInt {
			return 0, fmt.Errorf("%s must be a whole number, got %v", key, typed)
		}
		n = int(typed)
	case int:
		n = typed
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(typed))
		if err != nil {
			return 0, fmt.Errorf("%s must be a whole number, got %q", key, typed)
		}
		n = parsed
	default:
		return 0, fmt.Errorf("%s must be a whole number, got %v", key, v)
	}

	if n < lowest || n > highest {
		if highest == math.MaxInt {
			return 0, fmt.Errorf("%s must be >= %d, got %d", key, lowest, n)
		}
		return 0, fmt.Errorf("%s must be between %d and %d, got %d", key, lowest, highest, n)
	}
	return n, nil
}

func documentError(dbPath, documentID string, err error) string {
	message := fmt.Sprintf("reading %s failed for %s: %v", documentID, dbPath, err)
	switch {
	case errors.Is(err, indexerapi.ErrDocumentNotFound):
		return message + "\n\nUse the documentId of a search result from this index."
	case errors.Is(err, indexerapi.ErrSectionNotFound):
		return message + "\n\nCall get_document to list the document's sections. Section indexes change when the document is re-indexed."
	}
	return withBusyGuidance(message, err)
}
