// Copyright (C) 2023-2026 Òscar Casajuana Alonso

package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/elboletaire/manga-downloader/notice"
)

// FetchJSON opens originURL in the shared browser (if the tab is not already on
// that origin) and executes a same-origin fetch(apiURL) with the given headers.
// This inherits the browser's real TLS fingerprint, User-Agent, and cookies.
func FetchJSON(originURL, apiURL string, headers map[string]string, timeout time.Duration) (string, error) {
	abort := lock()
	defer mu.Unlock()

	if timeout <= 0 {
		timeout = headlessProbeTimeout
	}
	var body string
	err := runPage(abort, originURL, timeout, true, func(ctx context.Context, h hooks) error {
		var err error
		body, err = fetchJSONAttempt(ctx, h, originURL, apiURL, headers)
		return err
	})
	return body, err
}

func fetchJSONAttempt(ctx context.Context, h hooks, originURL, apiURL string, headers map[string]string) (string, error) {
	wantOrigin := originOf(originURL)
	curOrigin, _ := chromedp.Run(ctx, chromedp.Evaluate[string](`window.location.origin || ""`))
	if curOrigin != wantOrigin {
		if err := chromedp.Do(ctx, chromedp.Navigate(originURL)); err != nil {
			return "", err
		}
		if err := waitPastChallenge(ctx, originURL); err != nil {
			return "", err
		}
	}
	h.rendered()
	h.rearm(afterRenderTimeout)

	hdrJSON, err := json.Marshal(headers)
	if err != nil {
		return "", err
	}
	js := fmt.Sprintf(`(async () => {
		const res = await fetch(%q, {
			method: "GET",
			credentials: "include",
			headers: %s
		});
		const text = await res.text();
		return JSON.stringify({ status: res.status, body: text });
	})()`, apiURL, string(hdrJSON))

	raw, err := chromedp.Run(ctx, chromedp.Evaluate[string](js, chromedp.EvalAwaitPromise))
	if err != nil {
		return "", err
	}
	var resp struct {
		Status int    `json:"status"`
		Body   string `json:"body"`
	}
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		return "", fmt.Errorf("decoding browser fetch response: %w", err)
	}
	if resp.Status == 429 || resp.Status >= 500 {
		return "", &StatusError{URL: apiURL, Code: resp.Status}
	}
	if resp.Status < 200 || resp.Status >= 300 {
		snippet := strings.TrimSpace(resp.Body)
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return "", fmt.Errorf("HTTP %d from %s: %s", resp.Status, apiURL, snippet)
	}
	_ = chromedp.Do(ctx, chromedp.Func(harvestSession))
	return resp.Body, nil
}

// waitPastChallenge polls until the current tab is past any Cloudflare
// interstitial and has a rendered body.
func waitPastChallenge(ctx context.Context, pageURL string) error {
	const checkJS = `(() => {
		if (!document.body) return false;
		if (/just a moment|attention required|verify you are human/i.test(document.title)) return false;
		if (document.querySelector('#challenge-stage, #challenge-form')) return false;
		return document.readyState === 'interactive' || document.readyState === 'complete';
	})()`
	for {
		ready, err := chromedp.Run(ctx, chromedp.Evaluate[bool](checkJS))
		if err == nil && ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return &challengeError{url: pageURL, selector: "body"}
		case <-time.After(400 * time.Millisecond):
		}
	}
}

func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// CanvasCaptureOptions configures CaptureCanvases for sites that draw
// descrambled chapter pages onto <canvas> elements in the browser.
type CanvasCaptureOptions struct {
	// CanvasSelector matches the reader's <canvas> elements.
	CanvasSelector string
	// FallbackImgSelector, if non-empty, matches plain <img> pages when no
	// canvases appear after the reader loads.
	FallbackImgSelector string
	// LoginCheckJS, if non-empty, evaluates to true when the page requires the
	// user to log in manually in the visible browser window.
	LoginCheckJS string
	// AfterLoginURL is navigated to once LoginCheckJS transitions back to false.
	AfterLoginURL string
	// ActionJS, if non-empty, runs on each poll tick while waiting for the
	// reader to appear (e.g. clicking a "free reader" button).
	ActionJS string
	// ExpectedCountJS, if non-empty, evaluates to the expected total number of
	// pages reported by the reader (e.g. window.readerContext.pages.length).
	// When it returns > 0 and fewer canvases exist in the DOM, capture fails
	// instead of silently producing a truncated chapter.
	ExpectedCountJS string
	// Retries is how many extra rescue passes to run on missing canvases before
	// failing the chapter. Defaults to 2.
	Retries int
	// ReloadAfter, if > 0, automatically reloads pageURL when Phase 1 stays
	// stuck without canvases (e.g. a stalled countdown/WebSocket) while not
	// waiting on login or a Cloudflare challenge.
	ReloadAfter time.Duration
	// MaxReloads caps automatic Phase 1 reloads when ReloadAfter > 0. Defaults to 3.
	MaxReloads int
	// ScrollPause is the delay between viewport scroll steps. Defaults to 450ms.
	ScrollPause time.Duration
	// StallTimeout is how long to wait per page before moving on / retrying.
	// Defaults to 15s.
	StallTimeout time.Duration
	// JPEGQuality controls canvas.toDataURL("image/jpeg", q). Defaults to 0.92.
	JPEGQuality float64
}

// CaptureCanvases navigates to pageURL in the shared persistent browser, waits
// for the reader's canvases (handling login prompts, Cloudflare challenges, and
// countdown redirects), scrolls until all canvases are rendered, and returns
// each page as JPEG bytes.
func CaptureCanvases(pageURL string, opts CanvasCaptureOptions, timeout time.Duration) ([][]byte, error) {
	abort := lock()
	defer mu.Unlock()

	if opts.CanvasSelector == "" {
		return nil, errors.New("CanvasSelector is required")
	}
	if opts.ScrollPause <= 0 {
		opts.ScrollPause = 450 * time.Millisecond
	}
	if opts.StallTimeout <= 0 {
		opts.StallTimeout = 15 * time.Second
	}
	if opts.Retries <= 0 {
		opts.Retries = 2
	}
	if opts.ReloadAfter > 0 && opts.MaxReloads <= 0 {
		opts.MaxReloads = 3
	}
	if opts.JPEGQuality <= 0 || opts.JPEGQuality > 1 {
		opts.JPEGQuality = 0.92
	}
	if timeout <= 0 {
		timeout = visibleTimeout
	}

	var pages [][]byte
	err := runPage(abort, pageURL, timeout, true, func(ctx context.Context, h hooks) error {
		var err error
		pages, err = captureCanvasesAttempt(ctx, h, pageURL, opts)
		return err
	})
	return pages, err
}

// saveNativeCanvasJS captures Chromium's native Blink toDataURL/getImageData
// before a site's reader script can monkey-patch HTMLCanvasElement.prototype
// (e.g. blayvia.com's getPoisonedCanvas override).
const saveNativeCanvasJS = `(() => {
	try {
		const origToDataURL = HTMLCanvasElement.prototype.toDataURL;
		const origGetImageData = CanvasRenderingContext2D.prototype.getImageData;
		const origGetContext = HTMLCanvasElement.prototype.getContext;
		Object.defineProperty(window, '__mdCanvas', {
			value: Object.freeze({ toDataURL: origToDataURL, getImageData: origGetImageData, getContext: origGetContext }),
			enumerable: false,
			configurable: false,
			writable: false
		});
	} catch (e) {}
})();`

func captureCanvasesAttempt(ctx context.Context, h hooks, pageURL string, opts CanvasCaptureOptions) ([][]byte, error) {
	scriptID, err := chromedp.Run(ctx, addScript(saveNativeCanvasJS))
	if err == nil {
		defer chromedp.Do(ctx, send(page.RemoveScriptToEvaluateOnNewDocument, page.RemoveScriptToEvaluateOnNewDocumentParams{Identifier: scriptID}))
	}

	if err := chromedp.Do(ctx, chromedp.Navigate(pageURL)); err != nil {
		return nil, err
	}

	// Phase 1: wait for the reader canvases (allowing login + countdown redirect).
	loginNotified := false
	waitingLogin := false
	navigatedAt := time.Now()
	reloads := 0
	countJS := fmt.Sprintf(`document.querySelectorAll(%q).length`, opts.CanvasSelector)
	fallbackCountJS := ""
	if opts.FallbackImgSelector != "" {
		fallbackCountJS = fmt.Sprintf(`document.querySelectorAll(%q).length`, opts.FallbackImgSelector)
	}
	usingFallback := false
	const cfActiveJS = `(() => /just a moment|attention required|verify you are human/i.test(document.title) || !!document.querySelector('#challenge-stage, #challenge-form'))()`

	for {
		if opts.LoginCheckJS != "" {
			needsLogin, err := chromedp.Run(ctx, chromedp.Evaluate[bool](opts.LoginCheckJS))
			if err == nil && needsLogin {
				if unattended.Load() || noWindow.Load() {
					return nil, ErrNeedsPerson
				}
				if !loginNotified {
					loginNotified = true
					notice.Warn("Inicia sesión en el navegador abierto (%s); la descarga continuará sola al terminar.", hostOf(pageURL))
					h.attention()
					h.rearm(visibleTimeout)
				}
				waitingLogin = true
				select {
				case <-ctx.Done():
					return nil, &challengeError{url: pageURL, selector: opts.CanvasSelector}
				case <-time.After(1 * time.Second):
				}
				continue
			}
			if waitingLogin && err == nil && !needsLogin {
				waitingLogin = false
				h.rearm(visibleTimeout)
				targetURL := opts.AfterLoginURL
				if targetURL == "" {
					targetURL = pageURL
				}
				notice.Info("Sesión detectada; abriendo el capítulo...")
				if navErr := chromedp.Do(ctx, chromedp.Navigate(targetURL)); navErr != nil {
					return nil, navErr
				}
				navigatedAt = time.Now()
				reloads = 0
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(1 * time.Second):
				}
				continue
			}
		}

		n, err := chromedp.Run(ctx, chromedp.Evaluate[int](countJS))
		if err == nil && n > 0 {
			break
		}
		if fallbackCountJS != "" {
			fn, ferr := chromedp.Run(ctx, chromedp.Evaluate[int](fallbackCountJS))
			if ferr == nil && fn > 0 {
				usingFallback = true
				break
			}
		}
		if opts.ActionJS != "" {
			_, _ = chromedp.Run(ctx, chromedp.Evaluate[chromedp.Void](opts.ActionJS))
		}

		if opts.ReloadAfter > 0 && reloads < opts.MaxReloads && time.Since(navigatedAt) >= opts.ReloadAfter {
			onCF, _ := chromedp.Run(ctx, chromedp.Evaluate[bool](cfActiveJS))
			if !onCF {
				reloads++
				notice.Warn("Reader/countdown stalled on %s; reloading (%d/%d)...", hostOf(pageURL), reloads, opts.MaxReloads)
				if navErr := chromedp.Do(ctx, chromedp.Navigate(pageURL)); navErr != nil {
					return nil, navErr
				}
				navigatedAt = time.Now()
				h.rearm(visibleTimeout)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(1 * time.Second):
				}
				continue
			}
		}

		select {
		case <-ctx.Done():
			return nil, &challengeError{url: pageURL, selector: opts.CanvasSelector}
		case <-time.After(600 * time.Millisecond):
		}
	}

	h.rendered()
	h.rearm(max(afterRenderTimeout, 4*time.Minute))

	if usingFallback {
		return captureImagesViaCanvas(ctx, h, opts)
	}

	// Phase 2: discover all reader canvases in page order, then scroll each one
	// into the viewport and extract it immediately. Readers like blayvia.com
	// recycle/clear off-screen canvases to save memory, so capturing on-the-fly
	// guarantees every page is grabbed while still painted.
	orderJS := fmt.Sprintf(`(() => {
		const els = Array.from(document.querySelectorAll(%q));
		const items = els.map((c, idx) => {
			const dp = c.getAttribute('data-page');
			const num = dp !== null && dp !== '' && !isNaN(Number(dp)) ? Number(dp) : idx;
			return { idx, num };
		});
		items.sort((a, b) => a.num - b.num || a.idx - b.idx);
		return JSON.stringify(items.map(x => x.idx));
	})()`, opts.CanvasSelector)

	orderRaw, err := chromedp.Run(ctx, chromedp.Evaluate[string](orderJS))
	if err != nil {
		return nil, fmt.Errorf("listing canvases: %w", err)
	}
	var ordered []int
	if err := json.Unmarshal([]byte(orderRaw), &ordered); err != nil {
		return nil, err
	}
	if len(ordered) == 0 {
		return nil, errors.New("no canvases found in reader")
	}
	if opts.ExpectedCountJS != "" {
		if expected, err := chromedp.Run(ctx, chromedp.Evaluate[int](opts.ExpectedCountJS)); err == nil && expected > 0 && len(ordered) < expected {
			return nil, fmt.Errorf("reader mounted only %d of %d expected pages on %s", len(ordered), expected, hostOf(pageURL))
		}
	}

	// drawnStateJS inspects every matching canvas across a 3x3 sample grid and
	// splits ready canvases into:
	//   - varied: non-transparent AND at least two distinct RGB values (real artwork)
	//   - uniform: non-transparent solid fill (loading backdrop, or a genuine solid panel)
	drawnStateJS := fmt.Sprintf(`(() => {
		const els = Array.from(document.querySelectorAll(%q));
		const nativeGetCtx = (window.__mdCanvas && window.__mdCanvas.getContext) || HTMLCanvasElement.prototype.getContext;
		const nativeGetImg = (window.__mdCanvas && window.__mdCanvas.getImageData) || CanvasRenderingContext2D.prototype.getImageData;
		const xs = [0.2, 0.5, 0.8];
		const ys = [0.15, 0.5, 0.85];
		const varied = [];
		const uniform = [];
		els.forEach((c, i) => {
			if (!c || c.width < 40 || c.height < 40) return;
			try {
				const ctx2d = nativeGetCtx.call(c, '2d', { willReadFrequently: true });
				if (!ctx2d) return;
				let hasAlpha = false;
				let firstR = -1, firstG = -1, firstB = -1;
				let hasVariance = false;
				for (const xf of xs) {
					for (const yf of ys) {
						const px = nativeGetImg.call(ctx2d, Math.floor(c.width * xf), Math.floor(c.height * yf), 1, 1).data;
						if (px[3] > 0) {
							if (!hasAlpha) {
								hasAlpha = true;
								firstR = px[0]; firstG = px[1]; firstB = px[2];
							} else if (px[0] !== firstR || px[1] !== firstG || px[2] !== firstB) {
								hasVariance = true;
							}
						}
					}
				}
				if (hasVariance) varied.push(i);
				else if (hasAlpha) uniform.push(i);
			} catch (e) {}
		});
		return JSON.stringify({ varied, uniform });
	})()`, opts.CanvasSelector)

	captured := make(map[int][]byte, len(ordered))
	uniformSince := make(map[int]time.Time)
	const uniformGrace = 2500 * time.Millisecond

	extractOne := func(idx int) error {
		extractJS := fmt.Sprintf(`(() => {
			const c = document.querySelectorAll(%q)[%d];
			if (!c || c.width < 40 || c.height < 40) return "";
			const fn = (window.__mdCanvas && window.__mdCanvas.toDataURL) || HTMLCanvasElement.prototype.toDataURL;
			return fn.call(c, "image/jpeg", %g);
		})()`, opts.CanvasSelector, idx, opts.JPEGQuality)
		dataURL, err := chromedp.Run(ctx, chromedp.Evaluate[string](extractJS))
		if err != nil {
			return fmt.Errorf("extracting canvas %d: %w", idx, err)
		}
		if dataURL == "" {
			return nil
		}
		b, err := decodeDataURL(dataURL)
		if err != nil {
			return fmt.Errorf("decoding canvas %d: %w", idx, err)
		}
		captured[idx] = b
		delete(uniformSince, idx)
		return nil
	}

	harvestReady := func(targetIdx int) error {
		raw, err := chromedp.Run(ctx, chromedp.Evaluate[string](drawnStateJS))
		if err != nil {
			return err
		}
		var st struct {
			Varied  []int `json:"varied"`
			Uniform []int `json:"uniform"`
		}
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			return err
		}
		for _, rIdx := range st.Varied {
			if _, ok := captured[rIdx]; ok {
				continue
			}
			if err := extractOne(rIdx); err != nil {
				return err
			}
		}
		// Only accept a uniform-color canvas for the active target after it stays
		// solid for uniformGrace (protects against grabbing a pre-draw loading fill,
		// while still allowing genuinely solid black/white transition pages).
		now := time.Now()
		for _, uIdx := range st.Uniform {
			if _, ok := captured[uIdx]; ok || uIdx != targetIdx {
				continue
			}
			firstSeen, tracked := uniformSince[uIdx]
			if !tracked {
				uniformSince[uIdx] = now
				continue
			}
			if now.Sub(firstSeen) >= uniformGrace {
				if err := extractOne(uIdx); err != nil {
					return err
				}
			}
		}
		return nil
	}

	perPageWait := opts.StallTimeout
	if perPageWait < 15*time.Second {
		perPageWait = 15 * time.Second
	}

	captureTarget := func(idx int, nudge bool) error {
		h.rearm(afterRenderTimeout)
		if nudge {
			// Scroll slightly away first to force IntersectionObserver to re-fire.
			_ = chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](`window.scrollBy({ top: -400, behavior: 'instant' })`))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
		}
		scrollTargetJS := fmt.Sprintf(`(() => {
			const c = document.querySelectorAll(%q)[%d];
			if (c) c.scrollIntoView({ block: 'center', behavior: 'instant' });
		})()`, opts.CanvasSelector, idx)
		if err := chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](scrollTargetJS)); err != nil {
			return err
		}

		delete(uniformSince, idx)
		deadline := time.Now().Add(perPageWait)
		for time.Now().Before(deadline) {
			if err := harvestReady(idx); err != nil {
				return err
			}
			if _, ok := captured[idx]; ok {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
		return nil
	}

	for _, idx := range ordered {
		if _, ok := captured[idx]; ok {
			continue
		}
		if err := captureTarget(idx, false); err != nil {
			return nil, err
		}
	}

	// Focused retry passes for any canvases that missed the first sweep.
	for attempt := 1; attempt <= opts.Retries; attempt++ {
		missing := missingCanvasIndices(ordered, captured)
		if len(missing) == 0 {
			break
		}
		notice.Warn("Retrying %d missing page(s) on %s (attempt %d/%d)...", len(missing), hostOf(pageURL), attempt, opts.Retries)
		for _, idx := range missing {
			if _, ok := captured[idx]; ok {
				continue
			}
			if err := captureTarget(idx, true); err != nil {
				return nil, err
			}
		}
	}

	pages, err := assembleCapturedCanvases(ordered, captured, hostOf(pageURL))
	if err != nil {
		return nil, err
	}

	_ = chromedp.Do(ctx, chromedp.Func(harvestSession))
	return pages, nil
}

// missingCanvasIndices returns the DOM indices from ordered not yet in captured.
func missingCanvasIndices(ordered []int, captured map[int][]byte) []int {
	var missing []int
	for _, idx := range ordered {
		if _, ok := captured[idx]; !ok {
			missing = append(missing, idx)
		}
	}
	return missing
}

// assembleCapturedCanvases enforces the all-or-nothing rule: every expected
// canvas must have been captured, otherwise an error naming the missing 1-based
// page positions is returned so no truncated CBZ is ever written.
func assembleCapturedCanvases(ordered []int, captured map[int][]byte, host string) ([][]byte, error) {
	if len(ordered) == 0 {
		return nil, errors.New("no canvases found in reader")
	}
	pages := make([][]byte, 0, len(ordered))
	var missingPages []int
	for pos, idx := range ordered {
		b, ok := captured[idx]
		if !ok || len(b) == 0 {
			missingPages = append(missingPages, pos+1)
			continue
		}
		pages = append(pages, b)
	}
	if len(missingPages) > 0 {
		return nil, fmt.Errorf("only %d of %d pages rendered in reader on %s (missing pages: %v)", len(pages), len(ordered), host, missingPages)
	}
	return pages, nil
}

func captureImagesViaCanvas(ctx context.Context, h hooks, opts CanvasCaptureOptions) ([][]byte, error) {
	// Scroll through fallback <img> elements so lazy images finish loading.
	scrollOneJS := `(() => {
		const doc = document.scrollingElement || document.documentElement;
		const atBottom = doc.scrollTop + doc.clientHeight >= doc.scrollHeight - 4;
		if (!atBottom) doc.scrollBy({ top: Math.max(Math.floor(doc.clientHeight * 0.8), 600), behavior: 'instant' });
		return atBottom;
	})()`
	for range 200 {
		atBottom, err := chromedp.Run(ctx, chromedp.Evaluate[bool](scrollOneJS))
		if err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(opts.ScrollPause):
		}
		if atBottom {
			break
		}
	}

	countJS := fmt.Sprintf(`document.querySelectorAll(%q).length`, opts.FallbackImgSelector)
	n, err := chromedp.Run(ctx, chromedp.Evaluate[int](countJS))
	if err != nil || n == 0 {
		return nil, errors.New("no reader images found")
	}

	pages := make([][]byte, 0, n)
	for idx := range n {
		h.rearm(afterRenderTimeout)
		extractJS := fmt.Sprintf(`(() => {
			const img = document.querySelectorAll(%q)[%d];
			if (!img || !img.complete || img.naturalWidth < 40 || img.naturalHeight < 40) return "";
			const c = document.createElement('canvas');
			c.width = img.naturalWidth;
			c.height = img.naturalHeight;
			c.getContext('2d').drawImage(img, 0, 0);
			return c.toDataURL("image/jpeg", %g);
		})()`, opts.FallbackImgSelector, idx, opts.JPEGQuality)
		dataURL, err := chromedp.Run(ctx, chromedp.Evaluate[string](extractJS))
		if err != nil {
			return nil, fmt.Errorf("capturing fallback image %d: %w", idx+1, err)
		}
		if dataURL == "" {
			return nil, fmt.Errorf("fallback reader image %d of %d did not finish loading", idx+1, n)
		}
		b, err := decodeDataURL(dataURL)
		if err != nil {
			return nil, err
		}
		pages = append(pages, b)
	}
	if len(pages) == 0 {
		return nil, errors.New("failed to capture fallback reader images")
	}
	_ = chromedp.Do(ctx, chromedp.Func(harvestSession))
	return pages, nil
}

// InteractiveHTMLOptions configures GetInteractiveHTML for pages that may
// display a sign-in gate before revealing full content (e.g. chapter lists).
type InteractiveHTMLOptions struct {
	// WaitSelector waits until this CSS selector exists in the DOM.
	WaitSelector string
	// LoginCheckJS, if non-empty, returns true while a sign-in gate is active.
	// When true in an interactive run, the user is alerted to log in; once it
	// returns false, the browser navigates back to pageURL if needed.
	LoginCheckJS string
	// LoginNotice is shown when waiting on the user to log in.
	LoginNotice string
	// ExpandJS, if non-empty, runs repeatedly after the page is ready until it
	// returns true (e.g. clicking "load more chapters" or scrolling a list).
	ExpandJS string
}

// GetInteractiveHTML navigates to pageURL in the shared persistent browser,
// handles an optional manual login gate once (remembered in the persistent
// profile), runs optional ExpandJS to load all items, and returns the HTML.
func GetInteractiveHTML(pageURL string, opts InteractiveHTMLOptions, timeout time.Duration) (string, error) {
	abort := lock()
	defer mu.Unlock()

	if timeout <= 0 {
		timeout = visibleTimeout
	}
	var html string
	err := runPage(abort, pageURL, timeout, true, func(ctx context.Context, h hooks) error {
		var err error
		html, err = interactiveHTMLAttempt(ctx, h, pageURL, opts)
		return err
	})
	return html, err
}

func interactiveHTMLAttempt(ctx context.Context, h hooks, pageURL string, opts InteractiveHTMLOptions) (string, error) {
	if err := chromedp.Do(ctx, chromedp.Navigate(pageURL)); err != nil {
		return "", err
	}
	if err := waitPastChallenge(ctx, pageURL); err != nil {
		return "", err
	}

	loginNotified := false
	waitingLogin := false
	waitSel := opts.WaitSelector
	if waitSel == "" {
		waitSel = "body"
	}
	readyJS := fmt.Sprintf(`!!document.querySelector(%q)`, waitSel)

	for {
		if opts.LoginCheckJS != "" {
			needsLogin, err := chromedp.Run(ctx, chromedp.Evaluate[bool](opts.LoginCheckJS))
			if err == nil && needsLogin {
				if unattended.Load() || noWindow.Load() {
					// If unattended and the base page already rendered partial content,
					// let the caller see what is available rather than hanging.
					if ok, _ := chromedp.Run(ctx, chromedp.Evaluate[bool](readyJS)); ok {
						break
					}
					return "", ErrNeedsPerson
				}
				if !loginNotified {
					loginNotified = true
					msg := opts.LoginNotice
					if msg == "" {
						msg = fmt.Sprintf("Inicia sesión en %s en el navegador abierto; continuará solo al completar el acceso.", hostOf(pageURL))
					}
					notice.Warn("%s", msg)
					h.attention()
					h.rearm(visibleTimeout)
				}
				waitingLogin = true
				select {
				case <-ctx.Done():
					return "", &challengeError{url: pageURL, selector: waitSel}
				case <-time.After(1 * time.Second):
				}
				continue
			}
			if waitingLogin && err == nil && !needsLogin {
				waitingLogin = false
				h.rearm(visibleTimeout)
				curURL, _ := chromedp.Run(ctx, chromedp.Evaluate[string](`window.location.href || ""`))
				if !strings.HasPrefix(curURL, pageURL) {
					if err := chromedp.Do(ctx, chromedp.Navigate(pageURL)); err != nil {
						return "", err
					}
					if err := waitPastChallenge(ctx, pageURL); err != nil {
						return "", err
					}
				}
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-time.After(800 * time.Millisecond):
				}
				continue
			}
		}

		if ok, err := chromedp.Run(ctx, chromedp.Evaluate[bool](readyJS)); err == nil && ok {
			break
		}
		select {
		case <-ctx.Done():
			return "", &challengeError{url: pageURL, selector: waitSel}
		case <-time.After(400 * time.Millisecond):
		}
	}

	h.rendered()
	h.rearm(afterRenderTimeout)

	if opts.ExpandJS != "" {
		for range 250 {
			done, err := chromedp.Run(ctx, chromedp.Evaluate[bool](opts.ExpandJS))
			if err != nil || done {
				break
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
	}

	var html string
	if err := chromedp.Do(ctx,
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			var err error
			html, err = settledHTML(ctx, t, waitSel)
			return err
		}),
		chromedp.Func(harvestSession),
	); err != nil {
		return "", err
	}
	return html, nil
}

func decodeDataURL(dataURL string) ([]byte, error) {
	_, b64, ok := strings.Cut(dataURL, ",")
	if !ok || b64 == "" {
		return nil, errors.New("invalid data URL")
	}
	return base64.StdEncoding.DecodeString(b64)
}
