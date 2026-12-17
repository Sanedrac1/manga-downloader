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
	// ScrollPause is the delay between viewport scroll steps. Defaults to 450ms.
	ScrollPause time.Duration
	// StallTimeout is how long to wait at the bottom without new rendered
	// canvases before finishing. Defaults to 15s.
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
	countJS := fmt.Sprintf(`document.querySelectorAll(%q).length`, opts.CanvasSelector)
	fallbackCountJS := ""
	if opts.FallbackImgSelector != "" {
		fallbackCountJS = fmt.Sprintf(`document.querySelectorAll(%q).length`, opts.FallbackImgSelector)
	}
	usingFallback := false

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

	drawnIdxsJS := fmt.Sprintf(`(() => {
		const els = Array.from(document.querySelectorAll(%q));
		const nativeGetCtx = (window.__mdCanvas && window.__mdCanvas.getContext) || HTMLCanvasElement.prototype.getContext;
		const nativeGetImg = (window.__mdCanvas && window.__mdCanvas.getImageData) || CanvasRenderingContext2D.prototype.getImageData;
		const isDrawn = (c) => {
			if (!c || c.width < 40 || c.height < 40) return false;
			try {
				const ctx2d = nativeGetCtx.call(c, '2d', { willReadFrequently: true });
				if (!ctx2d) return false;
				const pts = [
					[Math.floor(c.width * 0.25), Math.floor(c.height * 0.25)],
					[Math.floor(c.width * 0.5),  Math.floor(c.height * 0.5)],
					[Math.floor(c.width * 0.75), Math.floor(c.height * 0.75)],
					[Math.floor(c.width * 0.5),  Math.floor(c.height * 0.15)],
					[Math.floor(c.width * 0.5),  Math.floor(c.height * 0.85)],
				];
				for (const [x, y] of pts) {
					const px = nativeGetImg.call(ctx2d, x, y, 1, 1).data;
					if (px[3] > 0) return true;
				}
			} catch (e) { return false; }
			return false;
		};
		const ready = [];
		els.forEach((c, i) => { if (isDrawn(c)) ready.push(i); });
		return JSON.stringify(ready);
	})()`, opts.CanvasSelector)

	captured := make(map[int][]byte, len(ordered))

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
		return nil
	}

	harvestReady := func() error {
		raw, err := chromedp.Run(ctx, chromedp.Evaluate[string](drawnIdxsJS))
		if err != nil {
			return err
		}
		var ready []int
		if err := json.Unmarshal([]byte(raw), &ready); err != nil {
			return err
		}
		for _, rIdx := range ready {
			if _, ok := captured[rIdx]; ok {
				continue
			}
			if err := extractOne(rIdx); err != nil {
				return err
			}
		}
		return nil
	}

	perPageWait := opts.StallTimeout
	if perPageWait < 15*time.Second {
		perPageWait = 15 * time.Second
	}

	for _, idx := range ordered {
		if _, ok := captured[idx]; ok {
			continue
		}
		h.rearm(afterRenderTimeout)
		scrollTargetJS := fmt.Sprintf(`(() => {
			const c = document.querySelectorAll(%q)[%d];
			if (c) c.scrollIntoView({ block: 'center', behavior: 'instant' });
		})()`, opts.CanvasSelector, idx)
		if err := chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](scrollTargetJS)); err != nil {
			return nil, err
		}

		deadline := time.Now().Add(perPageWait)
		for time.Now().Before(deadline) {
			if err := harvestReady(); err != nil {
				return nil, err
			}
			if _, ok := captured[idx]; ok {
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}

	pages := make([][]byte, 0, len(ordered))
	for _, idx := range ordered {
		if b, ok := captured[idx]; ok {
			pages = append(pages, b)
		}
	}
	if len(pages) == 0 {
		return nil, errors.New("all canvases were empty")
	}
	if len(pages) < len(ordered) {
		notice.Warn("Captured %d of %d canvases from %s", len(pages), len(ordered), hostOf(pageURL))
	}

	_ = chromedp.Do(ctx, chromedp.Func(harvestSession))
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
		if err != nil || dataURL == "" {
			continue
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
