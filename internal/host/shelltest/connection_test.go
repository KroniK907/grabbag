package shelltest_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// A check after reconnect misses a one-frame flash. Watch the overlay
// through a real EventSource retry, then keep refusing retries until it shows.
func TestConnectionOverlay(t *testing.T) {
	r := newRoom(t)
	const watch = `
		window.opens = 0;
		document.addEventListener("htmx:sseOpen", () => window.opens++);
		document.addEventListener("DOMContentLoaded", () => {
			const overlay = document.getElementById("connection-overlay");
			window.flashes = 0;
			new MutationObserver(() => {
				if (!overlay.hidden) window.flashes++;
			}).observe(overlay, {attributeFilter: ["hidden"]});
		});`
	phone := r.openTab("phone", r.server.URL+"/", watch)
	for _, path := range []string{"/", "/settings"} {
		if path == "/settings" {
			if err := chromedp.Run(phone.ctx, chromedp.Navigate(r.server.URL+path)); err != nil {
				t.Fatal(err)
			}
		}
		phone.waitFor("window.opens === 1")
		phone.run("window.firstPage = true")
		// Leave time between the browser's retry and the first response byte.
		slow := func(w http.ResponseWriter, req *http.Request) bool {
			if req.URL.Path == "/lobby/events" {
				time.Sleep(300 * time.Millisecond)
			}
			return false
		}
		r.intercept.Store(&slow)
		r.server.CloseClientConnections()
		phone.waitFor(`!window.firstPage || window.opens === 2 || window.grabbagShell?.record.mounts.length >= 2`)
		var quiet bool
		phone.eval(`!!window.firstPage && window.flashes === 0`, &quiet)
		if !quiet {
			t.Errorf("%s flashed the overlay or reloaded on a short drop", path)
			continue
		}

		down := func(w http.ResponseWriter, req *http.Request) bool {
			if req.URL.Path != "/lobby/events" {
				return false
			}
			http.Error(w, "down", http.StatusServiceUnavailable)
			return true
		}
		r.intercept.Store(&down)
		start := time.Now()
		r.server.CloseClientConnections()
		phone.waitFor(`!document.getElementById("connection-overlay").hidden`)
		if elapsed := time.Since(start); elapsed < 2900*time.Millisecond {
			t.Errorf("%s showed the overlay after only %v", path, elapsed)
		}
		if path == "/" {
			r.intercept.Store(nil)
			phone.waitFor(`grabbagShell.current().live && grabbagShell.record.mounts.length >= 3`)
			phone.assertSteady()
		} else {
			// Operator pages still reload after a sustained loss.
			ctx, cancel := context.WithTimeout(phone.ctx, 15*time.Second)
			_, err := chromedp.RunResponse(ctx, chromedp.ActionFunc(func(context.Context) error {
				r.intercept.Store(nil)
				return nil
			}))
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			phone.waitFor("window.opens === 1")
		}
		phone.waitFor(`document.getElementById("connection-overlay").hidden`)
	}
}
