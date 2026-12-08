package server

import (
	"net/http"
	"strings"

	"github.com/tidecomb/tidecomb-server/internal/artlookup"
)

// Security headers (TC-0182 finding 10). Two layers, deliberately apart:
//
//   - securityHeaders puts the three response-agnostic headers on every
//     response, API and media bytes included: none of them changes how a
//     correctly typed response is used, and every route here sets its
//     Content-Type explicitly (nosniff only bites a script or stylesheet
//     load whose type is wrong).
//   - The page Content-Security-Policy goes on the dashboard's HTML only
//     (staticHandler, when it answers with index.html). A CSP governs what a
//     document may load; on a video or image response it means nothing at
//     best, and a media player that honours it is not something to find out
//     about from a user. Never move it into securityHeaders.

// dashboardCSP is what the embedded SPA needs, from reading web/ and the
// built index.html (2026-11-11):
//
//   - script-src, style-src 'self': index.html loads one module script and
//     one stylesheet from /assets, with nothing inline; React's style={{}}
//     goes through the CSSOM, which style-src does not govern. hls.js is a
//     lazily imported chunk from /assets too.
//   - media-src 'self' blob: the transcode fallback plays through Media
//     Source Extensions, which hand the <video> a blob: URL.
//   - worker-src 'self' blob: hls.js runs its demuxer in a worker built from
//     a blob: URL (it falls back to the main thread if refused, so this only
//     keeps that fast path).
//   - connect-src 'self': every fetch is same-origin. The map draws
//     basemap.json onto a canvas; there is no tile server, and this keeps
//     it that way.
//   - img-src 'self' plus artlookup.ImageHosts: thumbnails and photos are
//     same-origin, but artwork lookup's candidate covers are loaded from the
//     catalogs themselves (TC-0228). Without these hosts they draw as broken
//     images while applying one still works, since the server downloads it.
//   - object-src 'none', base-uri 'self', form-action 'self': nothing uses
//     them, and they are the classic injection footholds.
//   - frame-ancestors 'none'; X-Frame-Options: DENY is sent as well, for
//     browsers that predate frame-ancestors.
//
// The OpenStreetMap link on a photo's details is a plain target=_blank
// navigation, which CSP does not govern.
var dashboardCSP = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self'; " +
	"img-src 'self' https://" + strings.Join(artlookup.ImageHosts, " https://") + "; " +
	"media-src 'self' blob:; " +
	"worker-src 'self' blob:; " +
	"connect-src 'self'; " +
	"font-src 'self'; " +
	"object-src 'none'; " +
	"base-uri 'self'; " +
	"form-action 'self'; " +
	"frame-ancestors 'none'"

// cspHeader enforces the policy. It was Report-Only first (TC-0183) while
// the dashboard was exercised in Chrome with the console open, which came
// back clean. Safari ignores a Report-Only policy that names no report
// endpoint (it says so in its console), so Safari was checked against the
// enforced policy instead. To debug a suspected violation, swap this for
// "Content-Security-Policy-Report-Only" in a local build: Chrome then logs
// what would be refused without refusing it.
const cspHeader = "Content-Security-Policy"

// securityHeaders adds the headers that are safe on every response. They
// are set before the handler runs, so a handler can still override one.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		// same-origin: the dashboard's own requests keep their Referer, and
		// no URL of this server (a query string can carry a search term) is
		// sent to another site.
		h.Set("Referrer-Policy", "same-origin")
		// Nothing frames the dashboard: neither native client embeds it in a
		// web view, and SameSite=Strict already keeps the session out of a
		// cross-site frame.
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

// setPageCSP marks a response as the dashboard document.
func setPageCSP(w http.ResponseWriter) {
	w.Header().Set(cspHeader, dashboardCSP)
}
