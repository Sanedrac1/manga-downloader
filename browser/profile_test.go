// Copyright (C) 2023-2026 Òscar Casajuana Alonso

package browser

import (
	"path/filepath"
	"testing"
)

func TestBrowserProfileDir(t *testing.T) {
	t.Setenv("MANGA_DOWNLOADER_BROWSER_PROFILE", "")
	if got := browserProfileDir(); got != "" {
		t.Fatalf("under go test without env override, browserProfileDir() = %q, want empty", got)
	}

	custom := filepath.Join(t.TempDir(), "profile")
	t.Setenv("MANGA_DOWNLOADER_BROWSER_PROFILE", custom)
	if got := browserProfileDir(); got != custom {
		t.Fatalf("with custom env, browserProfileDir() = %q, want %q", got, custom)
	}

	for _, off := range []string{"none", "NONE", "0"} {
		t.Setenv("MANGA_DOWNLOADER_BROWSER_PROFILE", off)
		if got := browserProfileDir(); got != "" {
			t.Fatalf("with %q, browserProfileDir() = %q, want empty", off, got)
		}
	}
}
