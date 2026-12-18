// Copyright (C) 2023-2026 Òscar Casajuana Alonso

package browser

import (
	"strings"
	"testing"
)

func TestAssembleCapturedCanvasesAllOrNothing(t *testing.T) {
	ordered := []int{2, 0, 1}

	// Complete capture succeeds in the ordered sequence.
	full := map[int][]byte{
		0: []byte("page2"),
		1: []byte("page3"),
		2: []byte("page1"),
	}
	pages, err := assembleCapturedCanvases(ordered, full, "blayvia.com")
	if err != nil {
		t.Fatalf("unexpected error on full capture: %v", err)
	}
	if len(pages) != 3 || string(pages[0]) != "page1" || string(pages[1]) != "page2" || string(pages[2]) != "page3" {
		t.Fatalf("unexpected page order: %q, %q, %q", pages[0], pages[1], pages[2])
	}

	// Missing even a single canvas must return an error naming the 1-based page.
	partial := map[int][]byte{
		2: []byte("page1"),
		1: []byte("page3"),
	}
	if got, err := assembleCapturedCanvases(ordered, partial, "blayvia.com"); err == nil {
		t.Fatalf("expected error on missing canvas, got %d pages", len(got))
	} else if !strings.Contains(err.Error(), "2 of 3") || !strings.Contains(err.Error(), "[2]") {
		t.Fatalf("unexpected error message: %v", err)
	}

	// Empty byte slice for a canvas also counts as missing.
	emptyPage := map[int][]byte{
		2: []byte("page1"),
		0: []byte{},
		1: []byte("page3"),
	}
	if _, err := assembleCapturedCanvases(ordered, emptyPage, "blayvia.com"); err == nil {
		t.Fatal("expected error when a captured canvas has 0 bytes")
	}
}

func TestMissingCanvasIndices(t *testing.T) {
	ordered := []int{0, 1, 2, 3}
	captured := map[int][]byte{
		0: []byte("a"),
		2: []byte("c"),
	}
	missing := missingCanvasIndices(ordered, captured)
	if len(missing) != 2 || missing[0] != 1 || missing[1] != 3 {
		t.Fatalf("missingCanvasIndices = %v, want [1 3]", missing)
	}
}
