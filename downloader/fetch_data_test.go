// Copyright (C) 2023-2026 Òscar Casajuana Alonso

package downloader

import (
	"context"
	"testing"

	"github.com/elboletaire/manga-downloader/grabber"
)

type preloadedSite struct {
	*grabber.Grabber
}

func (s *preloadedSite) Test() (bool, error)                       { return true, nil }
func (s *preloadedSite) FetchTitle() (string, error)               { return "Test", nil }
func (s *preloadedSite) FetchChapters() (grabber.Filterables, []error) { return nil, nil }
func (s *preloadedSite) FetchChapter(grabber.Filterable) (*grabber.Chapter, error) {
	return nil, nil
}

func TestFetchChapterPreloadedPageData(t *testing.T) {
	// Minimal valid JPEG header + EOI so checkPage accepts it without HTTP.
	fakeJPEG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0xFF, 0xD9}

	site := &preloadedSite{
		Grabber: &grabber.Grabber{
			URL: "https://example.com/comic/test",
			Settings: &grabber.Settings{
				MaxConcurrency: grabber.MaxConcurrency{Chapters: 1, Pages: 2},
			},
		},
	}
	ch := &grabber.Chapter{
		Number: 1,
		Pages: []grabber.Page{
			{Number: 1, Data: fakeJPEG},
			{Number: 2, Data: fakeJPEG},
		},
	}

	files, err := FetchChapter(context.Background(), site, ch, func(int, int, error) {})
	if err != nil {
		t.Fatalf("FetchChapter() error = %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("len(files) = %d, want 2", len(files))
	}
	if files[0].Page != 1 || files[1].Page != 2 {
		t.Fatalf("pages out of order: %d, %d", files[0].Page, files[1].Page)
	}
}
