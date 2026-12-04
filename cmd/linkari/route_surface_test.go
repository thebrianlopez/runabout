package main

// Route-surface tests for the full declared API surface (every mux.HandleFunc
// pair in Server.registerRoutes + Server.Mux, cmd/linkari/server.go).
//
// POMO youtube-delegation-route-unregistered: POST /auth/youtube was fully
// implemented but never wired into registerRoutes, so it 404'd on every
// release while all handler-level contract tests passed. These tests exercise
// the real mux so that deleting or forgetting a mux.HandleFunc line fails CI
// with a named failure identifying the missing method+path.
//
// Every row asserts an exact status that differs from Go's ServeMux default
// "404 page not found" response, so a missing registration cannot pass.

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

// wantUnauth is the status almost every route returns without credentials:
// handlers authenticate before anything else, so an unauthenticated request
// to a *registered* route yields 401, while an unregistered one yields the
// mux's default 404.
const wantUnauth = http.StatusUnauthorized

// wantHandledOnly means the row only asserts "a registered handler answered",
// i.e. not Go's ServeMux default 404. Used for the /sync triggers, whose
// response is racy by design: they return 202, or 409 when a previous sync
// goroutine (mine or another test's) is still holding the syncing flag.
const wantHandledOnly = 0

// probeRoute issues one request through the server's real mux.
func probeRoute(t *testing.T, mux http.Handler, method, path, body string) int {
	t.Helper()
	var reader *bytes.Reader
	if body == "" {
		reader = bytes.NewReader(nil)
	} else {
		reader = bytes.NewReader([]byte(body))
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w.Code
}

// googleIDTokenBody is the minimal decodable body for POST /auth/google and
// /auth/invite; the token is invalid, so the handler rejects it with 401
// after the route (and body decode) succeeds.
const googleIDTokenBody = `{"id_token":"not-a-real-token"}`

// TestRouteSurfaceFullyRegistered enumerates the complete declared route
// surface and asserts each route is actually registered: the response must
// be the handler's declared unauthenticated status, never the mux's default
// 404 (which is what an unwired route returns).
func TestRouteSurfaceFullyRegistered(t *testing.T) {
	srv, _ := testServer(t)
	mux := srv.Mux()

	cases := []struct {
		method string
		path   string
		body   string
		want   int
	}{
		// Mux-only routes (server.go Mux(), outside registerRoutes).
		{"GET", "/livez", "", http.StatusOK}, // auth-free liveness probe
		{"GET", "/healthz", "", wantUnauth},
		{"GET", "/logs", "", wantUnauth},
		{"GET", "/logs/stream", "", wantUnauth},

		// Auth endpoints (EPIC-001; 401 without a token proves a handler
		// matched, not Go's default 404).
		{"POST", "/auth/google", googleIDTokenBody, wantUnauth},
		{"POST", "/auth/invite", `{"id_token":"not-a-real-token","invite_code":"x"}`, wantUnauth},
		{"POST", "/auth/bluesky", `{}`, wantUnauth},
		// EPIC-184 / POMO youtube-delegation-route-unregistered.
		{"POST", "/auth/youtube", `{"server_auth_code":"x"}`, wantUnauth},

		// Share + core pipeline.
		{"POST", "/share", `{}`, wantUnauth},
		{"GET", "/actions", "", wantUnauth},
		{"GET", "/intents", "", wantUnauth},
		{"POST", "/search", `{}`, wantUnauth},
		{"GET", "/archive", "", wantUnauth},
		{"GET", "/digest", "", wantUnauth},
		{"GET", "/queue", "", wantUnauth},
		{"POST", "/telemetry", `{}`, wantUnauth},

		// Device registry (session-scoped).
		{"POST", "/devices/register", `{}`, wantUnauth},
		{"GET", "/devices", "", wantUnauth},
		{"POST", "/devices/dev-1/disable", `{}`, wantUnauth},

		// Queue surgery.
		{"POST", "/queue/q-1/score", `{}`, wantUnauth},
		{"POST", "/queue/q-1/outcome", `{}`, wantUnauth},
		{"POST", "/queue/q-1/feedback", `{}`, wantUnauth},
		{"POST", "/queue/slug/s-1/outcome", `{}`, wantUnauth},
		{"POST", "/queue/slug/s-1/feedback", `{}`, wantUnauth},

		// Stats + tags + sources + analytics.
		// NOTE: the two /analytics endpoints are auth-free by design today (they
		// do not call authenticateRequest); 200 asserts each handler ran.
		{"GET", "/profiles/stats", "", wantUnauth},
		{"GET", "/stats/intents", "", wantUnauth},
		{"GET", "/stats/tags", "", wantUnauth},
		{"GET", "/sources", "", wantUnauth},
		{"GET", "/tags", "", wantUnauth},
		{"GET", "/analytics/share-tags", "", http.StatusOK},
		{"GET", "/analytics/share-tags/report", "", http.StatusOK},

		// Sync triggers are handled-only: 202 normally, 409 if a previous sync
		// goroutine still holds the package-global syncing flag. No token in the
		// test DB, so the spawned goroutine exits without network calls.
		{"POST", "/sync/youtube-watchlater", `{}`, wantHandledOnly},
		{"POST", "/sync/youtube-likedvideos", `{}`, wantHandledOnly},

		// Admin + push + register + notify.
		{"POST", "/admin/invite", `{}`, wantUnauth},
		{"POST", "/push/test", `{}`, wantUnauth},
		{"POST", "/register", `{}`, wantUnauth},
		{"POST", "/notify", `{}`, wantUnauth},
	}

	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			got := probeRoute(t, mux, tc.method, tc.path, tc.body)
			if got == http.StatusNotFound {
				t.Errorf("route %s %s is NOT registered: mux returned the default 404; add the mux.HandleFunc wiring in server.go", tc.method, tc.path)
				return
			}
			if tc.want != wantHandledOnly && got != tc.want {
				t.Errorf("route %s %s: got status %d, want %d (unauthenticated request to a registered route)", tc.method, tc.path, got, tc.want)
			}
		})
	}
}

// TestYouTubeAuthAuthEndpointsRouteRegistered is the POMO-specific assertion:
// POST /auth/youtube (plus the other /auth/* routes) must answer 401 without
// an Authorization header through the real mux - 401 proves the handler
// matched; the pre-fix bug returned Go's default 404 because the route was
// implemented but never registered (EPIC-184, a436e7f).
func TestYouTubeAuthAuthEndpointsRouteRegistered(t *testing.T) {
	srv, _ := testServer(t)
	mux := srv.Mux()

	for _, path := range []string{"/auth/google", "/auth/invite", "/auth/bluesky", "/auth/youtube"} {
		b := googleIDTokenBody
		if path == "/auth/youtube" {
			b = `{"server_auth_code":"x"}`
		}
		if path == "/auth/invite" {
			b = `{"id_token":"not-a-real-token","invite_code":"x"}`
		}
		got := probeRoute(t, mux, http.MethodPost, path, b)
		if got == http.StatusNotFound {
			t.Errorf("POST %s returns 404: route not registered in server.go (POMO youtube-delegation-route-unregistered)", path)
			continue
		}
		if got != http.StatusUnauthorized {
			t.Errorf("POST %s: got %d, want 401 without Authorization header", path, got)
		}
	}
}
