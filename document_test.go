package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/gkoos/confluence2md-indexer/pkg/indexerapi"
)

func TestAddPageCountsCodePoints(t *testing.T) {
	text := "añb€c" // 5 code points, 8 bytes

	for _, tc := range []struct {
		name             string
		offset, maxChars int
		content          string
		next             any
	}{
		{"whole text", 0, 100, "añb€c", nil},
		{"first page", 0, 2, "añ", 2},
		{"middle page", 2, 2, "b€", 4},
		{"last page", 4, 2, "c", nil},
		{"offset at the end", 5, 2, "", nil},
		{"no text", 0, 0, "", 0},
		{"no text at the end", 5, 0, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := map[string]any{}
			if err := addPage(payload, text, tc.offset, tc.maxChars); err != nil {
				t.Fatalf("addPage: %v", err)
			}
			if payload["content"] != tc.content || payload["totalChars"] != 5 || payload["offset"] != tc.offset {
				t.Fatalf("payload = %v", payload)
			}
			if next, ok := payload["nextOffset"]; tc.next == nil && ok || tc.next != nil && next != tc.next {
				t.Fatalf("nextOffset = %v (present %v), want %v", next, ok, tc.next)
			}
		})
	}

	if err := addPage(map[string]any{}, text, 6, 2); err == nil || !strings.Contains(err.Error(), "past the end") {
		t.Fatalf("error = %v, want an offset past the end refused", err)
	}
}

func TestIntArgumentIsStrict(t *testing.T) {
	for _, tc := range []struct {
		value any
		want  int
		err   string
	}{
		{nil, 7, ""},
		{float64(3), 3, ""},
		{3, 3, ""},
		{" 4 ", 4, ""},
		{1.5, 0, "whole number"},
		{"x", 0, "whole number"},
		{true, 0, "whole number"},
		{float64(-1), 0, "between 0 and 10"},
		{float64(11), 0, "between 0 and 10"},
	} {
		args := map[string]any{}
		if tc.value != nil {
			args["n"] = tc.value
		}
		got, err := intArgument(args, "n", 7, 0, 10)
		if tc.err == "" && (err != nil || got != tc.want) || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Fatalf("intArgument(%v) = %d, %v; want %d, %q", tc.value, got, err, tc.want, tc.err)
		}
	}
}

func TestPagingArgumentsDefaultsAndBounds(t *testing.T) {
	maxChars, offset, err := pagingArguments(map[string]any{})
	if err != nil || maxChars != defaultMaxChars || offset != 0 {
		t.Fatalf("defaults = %d, %d, %v", maxChars, offset, err)
	}
	if maxChars, _, err := pagingArguments(map[string]any{"maxChars": float64(0)}); err != nil || maxChars != 0 {
		t.Fatalf("maxChars 0 = %d, %v, want accepted", maxChars, err)
	}
	for _, args := range []map[string]any{
		{"maxChars": float64(-1)},
		{"maxChars": float64(maxMaxChars + 1)},
		{"offset": float64(-1)},
	} {
		if _, _, err := pagingArguments(args); err == nil {
			t.Fatalf("pagingArguments(%v) accepted", args)
		}
	}
}

func TestDocumentErrorGuidance(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("x: %w", indexerapi.ErrDocumentNotFound), "documentId of a search result"},
		{fmt.Errorf("x: %w", indexerapi.ErrSectionNotFound), "Call get_document"},
		{fmt.Errorf("x: %w", indexerapi.ErrBusy), busyGuidance},
	} {
		if got := documentError("db", "docs/1", tc.err); !strings.Contains(got, tc.want) || !strings.Contains(got, "docs/1") {
			t.Fatalf("documentError(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
	if got := documentError("db", "docs/1", errors.New("boom")); strings.Contains(got, "\n") {
		t.Fatalf("documentError(other) = %q, want no guidance", got)
	}
}
