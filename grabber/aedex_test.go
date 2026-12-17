// Copyright (C) 2023-2026 Òscar Casajuana Alonso

package grabber

import "testing"

func TestAedexURLRecognition(t *testing.T) {
	cases := []struct {
		url  string
		want bool
		slug string
	}{
		{"https://aedexnox.com/comic/conexion-inalambrica", true, "conexion-inalambrica"},
		{"https://www.aedexnox.com/comic/conexion-inalambrica/1", true, "conexion-inalambrica"},
		{"https://aedexnox.com/comic/pequena-acosadora/64?modo=gratis", true, "pequena-acosadora"},
		{"https://aedexnox.com/", false, ""},
		{"https://aedexnox.com/auth/login", false, ""},
		{"https://mangadex.org/title/abc", false, ""},
	}

	for _, tc := range cases {
		g := &Grabber{URL: tc.url, Settings: &Settings{}}
		a := NewAedex(g)
		got, err := a.Test()
		if err != nil {
			t.Fatalf("Test(%q) error = %v", tc.url, err)
		}
		if got != tc.want {
			t.Errorf("Test(%q) = %v, want %v", tc.url, got, tc.want)
		}
		if got && a.slug() != tc.slug {
			t.Errorf("slug(%q) = %q, want %q", tc.url, a.slug(), tc.slug)
		}
	}
}

func TestAedexLinkedID(t *testing.T) {
	g := &Grabber{
		URL:      "https://aedexnox.com/comic/conexion-inalambrica/12?modo=gratis",
		link:     "https://aedexnox.com/comic/conexion-inalambrica/12?modo=gratis",
		Settings: &Settings{},
	}
	a := NewAedex(g)
	a.resolveSeriesURL()
	if a.URL != "https://aedexnox.com/comic/conexion-inalambrica" {
		t.Fatalf("resolveSeriesURL() = %q", a.URL)
	}
	a.chapters = Filterables{
		&AedexChapter{Chapter: Chapter{Number: 1, ID: "1"}, URL: "https://aedexnox.com/comic/conexion-inalambrica/1?modo=gratis"},
		&AedexChapter{Chapter: Chapter{Number: 12, ID: "12"}, URL: "https://aedexnox.com/comic/conexion-inalambrica/12?modo=gratis"},
	}
	if got := a.LinkedID(); got != "12" {
		t.Errorf("LinkedID() = %q, want %q", got, "12")
	}
}
