// Copyright (C) 2023-2026 Òscar Casajuana Alonso

package grabber

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/elboletaire/manga-downloader/browser"
)

// Aedex is a grabber for aedexnox.com (formerly Temple Scan ES).
//
// Why this grabber is 100% browser-driven:
//   - /api/backend/mangas/{slug} now serves a 2,000-chapter honeypot to block
//     Mihon/Keiyoushi extensions, while the real series page embeds an encrypted
//     payload decoded client-side in React.
//   - The free reader redirects to blayvia.com and draws descrambled pages onto
//     <canvas class="manga-page-canvas"> elements.
//   - With a persistent Chromium profile, logging into aedexnox.com once (with
//     Turnstile) unlocks full chapter listings and free-reader downloads across
//     subsequent runs, completely immune to cipher/trailer changes.
type Aedex struct {
	*Grabber
	series    *aedexSeriesData
	chapters  Filterables
	lastFetch time.Time
}

// aedexChapterCooldown is a short breathing pause between consecutive chapter
// opens so aedexnox.com's WebSocket countdown / rate-limiter doesn't stall.
const aedexChapterCooldown = 2500 * time.Millisecond

func init() {
	browser.RequireVisible("aedexnox.com")
	browser.RequireVisible("blayvia.com")
}

// NewAedex returns a new Aedex grabber.
func NewAedex(g *Grabber) *Aedex {
	return &Aedex{Grabber: g}
}

// AedexChapter represents a single chapter on aedexnox.com.
type AedexChapter struct {
	Chapter
	URL string
}

var (
	aedexSeriesRe  = regexp.MustCompile(`(?i)^(https?://[^/]+/comic/([^/?#]+))`)
	aedexChapNumRe = regexp.MustCompile(`^/comic/[^/]+/(\d+(?:\.\d+)?)(?:[/?#]|$)`)
	aedexAgeSuffix = regexp.MustCompile(`(?i)\s*(?:hace\s+.+|ayer|hoy|reci[eé]n.*)$`)
)

type aedexSeriesData struct {
	title    string
	scan     string
	chapters []aedexParsedChapter
}

type aedexParsedChapter struct {
	number float64
	numStr string
	title  string
	url    string
}

// Test reports whether URL points to a series or chapter on aedexnox.com.
func (a *Aedex) Test() (bool, error) {
	if !hostMatchesDomain(a.URL, "aedexnox.com") {
		return false, nil
	}
	return aedexSeriesRe.MatchString(a.URL), nil
}

func (a *Aedex) slug() string {
	m := aedexSeriesRe.FindStringSubmatch(a.URL)
	if len(m) < 3 {
		return ""
	}
	return m[2]
}

func (a *Aedex) resolveSeriesURL() {
	if m := aedexSeriesRe.FindStringSubmatch(a.URL); len(m) >= 2 {
		a.URL = m[1]
	}
}

// GetMaxConcurrency caps chapter downloads to 1 because pages are rendered
// sequentially in the shared Chromium tab.
func (a *Aedex) GetMaxConcurrency() MaxConcurrency {
	mc := a.Grabber.GetMaxConcurrency()
	mc.Chapters = 1
	return mc
}

// aedexSeriesLoginCheckJS returns true only when the browser is on the login
// page itself; on the series page logged-out visitors still see chapters 1..8
// plus a banner link to /auth/login, so we only pause if the user actually
// navigates to /auth/login (or clicks "Inicia sesión para seguir leyendo").
const aedexSeriesLoginCheckJS = `(() => {
	const p = (window.location.pathname || '').toLowerCase();
	return p.startsWith('/auth/login') || p.startsWith('/login');
})()`

// aedexChapterLoginCheckJS detects when a chapter actually redirects to
// /auth/login or displays a real password login form (avoiding false positives
// from navbar "Iniciar sesión" links during the free-reader countdown).
const aedexChapterLoginCheckJS = `(() => {
	const host = (window.location.hostname || '').toLowerCase();
	if (!host.includes('aedexnox.com')) return false;
	const p = (window.location.pathname || '').toLowerCase();
	if (p.startsWith('/auth/login') || p.startsWith('/login')) return true;
	const pwd = document.querySelector('input[type="password"]');
	if (pwd && pwd.offsetParent !== null) return true;
	return false;
})()`

// aedexActionJS clicks a free-reader button if aedexnox.com shows a mode picker,
// or a retry/reload button if the countdown/reader shows an error state.
const aedexActionJS = `(() => {
	const host = (window.location.hostname || '').toLowerCase();
	if (!host.includes('aedexnox.com')) return;
	const now = Date.now();
	const btns = Array.from(document.querySelectorAll('button, a'));
	if (!window.__mdAedexFreeClicked) {
		for (const b of btns) {
			if (b.disabled || b.offsetParent === null) continue;
			const txt = (b.innerText || b.textContent || '').trim();
			if (/^(leer\s+gratis|modo\s+gratis|continuar\s+gratis|ver\s+gratis)$/i.test(txt)) {
				window.__mdAedexFreeClicked = true;
				b.click();
				return;
			}
		}
	}
	if (!window.__mdAedexRetryAt || now - window.__mdAedexRetryAt >= 5000) {
		for (const b of btns) {
			if (b.disabled || b.offsetParent === null) continue;
			const txt = (b.innerText || b.textContent || '').trim();
			if (/^(reintentar|intentar\s+de\s+nuevo|recargar)$/i.test(txt)) {
				window.__mdAedexRetryAt = now;
				b.click();
				return;
			}
		}
	}
})()`

func (a *Aedex) fetchSeries() (*aedexSeriesData, error) {
	if a.series != nil {
		return a.series, nil
	}
	a.resolveSeriesURL()
	slug := a.slug()
	if slug == "" {
		return nil, fmt.Errorf("could not extract slug from %s", a.URL)
	}

	chapSel := fmt.Sprintf("a[href^='/comic/%s/']", slug)
	// Wait for client-side chapter list hydration and repeatedly click
	// "Ver anteriores... (N restantes)" (each click reveals 8 more chapters)
	// until every chapter is mounted in the DOM.
	expandJS := fmt.Sprintf(`(() => {
		const btns = Array.from(document.querySelectorAll('button'));
		for (const b of btns) {
			if (b.disabled) continue;
			const t = (b.innerText || '').trim();
			if (/^(?:ver\s+(?:anteriores|siguientes|m[aá]s\s+cap[ií]tulos)|cargar\s+m[aá]s\s+cap[ií]tulos|mostrar\s+todos|ver\s+todos)/i.test(t) || /\(\d+\s+restantes\)/i.test(t)) {
				b.click();
				window.__mdChapStable = 0;
				return false;
			}
		}
		const n = document.querySelectorAll(%q).length;
		if (n === 0) return false;
		if (window.__mdChapPrev === n) {
			window.__mdChapStable = (window.__mdChapStable || 0) + 1;
		} else {
			window.__mdChapPrev = n;
			window.__mdChapStable = 0;
		}
		return window.__mdChapStable >= 4;
	})()`, chapSel)

	html, err := browser.GetInteractiveHTML(a.URL, browser.InteractiveHTMLOptions{
		WaitSelector: chapSel,
		LoginCheckJS: aedexSeriesLoginCheckJS,
		ExpandJS:     expandJS,
	}, 0)
	if err != nil {
		return nil, fmt.Errorf("loading aedex series %s: %w", slug, err)
	}

	data, err := parseAedexSeriesHTML(html, a.BaseUrl(), slug)
	if err != nil {
		return nil, err
	}
	a.series = data
	return a.series, nil
}

func parseAedexSeriesHTML(html, baseURL, slug string) (*aedexSeriesData, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(doc.Find("h1").First().Text())
	if title == "" {
		title = strings.TrimSpace(strings.TrimSuffix(doc.Find("title").First().Text(), "| Aedex"))
	}
	if title == "" || title == "404" {
		return nil, fmt.Errorf("aedex series %s not found (404)", slug)
	}

	scan := strings.TrimSpace(doc.Find("a[href^='/groups/']").First().Text())
	prefix := "/comic/" + slug + "/"
	seen := map[string]bool{}
	var chapters []aedexParsedChapter

	doc.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
		href, ok := s.Attr("href")
		if !ok {
			return
		}
		u, err := url.Parse(href)
		if err != nil {
			return
		}
		if !strings.HasPrefix(u.Path, prefix) {
			return
		}
		m := aedexChapNumRe.FindStringSubmatch(u.Path)
		if len(m) < 2 {
			return
		}
		numStr := m[1]
		if seen[numStr] {
			return
		}
		num, err := strconv.ParseFloat(numStr, 64)
		if err != nil {
			return
		}
		seen[numStr] = true

		// Extract clean chapter title (stripping "Hace X meses" timestamp text).
		rawText := strings.Join(strings.Fields(s.Text()), " ")
		rawText = strings.TrimSpace(aedexAgeSuffix.ReplaceAllString(rawText, ""))
		chapTitle := strings.TrimSpace(ChapterTitlePrefix.ReplaceAllString(sanitizeTitle(rawText), ""))

		chapters = append(chapters, aedexParsedChapter{
			number: num,
			numStr: numStr,
			title:  chapTitle,
			url:    fmt.Sprintf("%s/comic/%s/%s?modo=gratis", baseURL, slug, numStr),
		})
	})

	if len(chapters) == 0 {
		return nil, errors.New("aedex lists no chapters on the series page")
	}

	sort.SliceStable(chapters, func(i, j int) bool {
		return chapters[i].number < chapters[j].number
	})

	return &aedexSeriesData{
		title:    title,
		scan:     scan,
		chapters: chapters,
	}, nil
}

// FetchTitle returns the series title from aedexnox.com.
func (a *Aedex) FetchTitle() (string, error) {
	s, err := a.fetchSeries()
	if err != nil {
		return "", err
	}
	return s.title, nil
}

// FetchChapters returns the chapters visible on the series page.
func (a *Aedex) FetchChapters() (Filterables, []error) {
	s, err := a.fetchSeries()
	if err != nil {
		return nil, []error{err}
	}

	chapters := make(Filterables, 0, len(s.chapters))
	for _, c := range s.chapters {
		ch := &AedexChapter{
			Chapter: Chapter{
				Number:   c.number,
				Title:    c.title,
				Language: "es",
				Label:    Label{Style: LabelNumbered},
				ID:       c.numStr,
			},
			URL: c.url,
		}
		if s.scan != "" {
			ch.SetGroups(s.scan)
		}
		chapters = append(chapters, ch)
	}
	a.chapters = chapters
	return chapters, nil
}

// LinkedID selects the matching chapter when a chapter URL was pasted directly.
func (a *Aedex) LinkedID() string {
	link := a.pasted()
	u, err := url.Parse(link)
	if err != nil {
		return ""
	}
	m := aedexChapNumRe.FindStringSubmatch(u.Path)
	if len(m) < 2 {
		return ""
	}
	wantNum := m[1]
	return listedID(a.chapters, func(f Filterable) bool {
		c, ok := f.(*AedexChapter)
		return ok && c.ID == wantNum
	})
}

// FetchChapter opens the chapter in the persistent Chromium browser, lets the
// site's own reader descramble every page onto <canvas>, and captures them as
// JPEG bytes ready for packing.
func (a *Aedex) FetchChapter(f Filterable) (*Chapter, error) {
	if !a.lastFetch.IsZero() {
		if wait := aedexChapterCooldown - time.Since(a.lastFetch); wait > 0 {
			time.Sleep(wait)
		}
	}
	defer func() { a.lastFetch = time.Now() }()

	ac := f.(*AedexChapter)
	rawPages, err := browser.CaptureCanvases(ac.URL, browser.CanvasCaptureOptions{
		CanvasSelector:      "canvas.manga-page-canvas, canvas[data-page]",
		FallbackImgSelector: "img.manga-page-image, .reader-pages img, main img[src*='/lector/']",
		LoginCheckJS:        aedexChapterLoginCheckJS,
		AfterLoginURL:       ac.URL,
		ActionJS:            aedexActionJS,
		ExpectedCountJS:     `(window.readerContext && Array.isArray(window.readerContext.pages)) ? window.readerContext.pages.length : 0`,
		Retries:             2,
		ReloadAfter:         20 * time.Second,
		MaxReloads:          3,
		JPEGQuality:         0.92,
	}, 0)
	if err != nil {
		return nil, fmt.Errorf("capturing aedex chapter %s: %w", ac.ID, err)
	}

	pages := make([]Page, 0, len(rawPages))
	for i, data := range rawPages {
		pages = append(pages, Page{
			Number: int64(i + 1),
			Data:   data,
		})
	}
	ch := ac.Chapter
	ch.PagesCount = int64(len(pages))
	ch.Pages = pages
	return &ch, nil
}
