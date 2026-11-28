package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// FDD F3 tests: delegated-slot routing for YouTube OAuth.

func TestResolveYouTubeSlot_OperatorSlotWins(t *testing.T) {
	q := newTestQueue(t)
	if err := q.SetYouTubeSlotTokenWithSource(1, "wl_default", "tok-operator", 0, "cli"); err != nil {
		t.Fatalf("seed operator slot: %v", err)
	}
	res := resolveYouTubeSlot(q, "wl_default")
	if !res.Resolved {
		t.Fatal("expected resolution")
	}
	if res.Slot != "wl_default" || res.KeyedBy != SlotKeyedByOperator || res.UserID != 1 {
		t.Fatalf("got %+v", res)
	}
}

func TestResolveYouTubeSlot_DelegatedFallback(t *testing.T) {
	q := newTestQueue(t)
	// No operator token. Delegate via POST /auth/youtube equivalent.
	if err := q.SetYouTubeSlotTokenWithSource(2, "personal", "tok-delegated", 0, "android"); err != nil {
		t.Fatalf("seed delegated slot: %v", err)
	}
	res := resolveYouTubeSlot(q, "default")
	if !res.Resolved {
		t.Fatal("expected delegated fallback resolution")
	}
	if res.Slot != "personal" || res.KeyedBy != SlotKeyedByUserDelegated || res.UserID != 2 {
		t.Fatalf("got %+v", res)
	}
}

func TestResolveYouTubeSlot_DelegatedPrefersNewestUpdate(t *testing.T) {
	q := newTestQueue(t)
	if err := q.SetYouTubeSlotTokenWithSource(2, "older", "tok-old", 0, "android"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := q.SetYouTubeSlotTokenWithSource(3, "newer-personal", "tok-new", 0, "android"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	res := resolveYouTubeSlot(q, "default")
	if res.Slot != "newer-personal" {
		t.Fatalf("expected newest updated slot, got %+v", res)
	}
}

func TestResolveYouTubeSlot_NoResolution(t *testing.T) {
	q := newTestQueue(t)
	res := resolveYouTubeSlot(q, "default")
	if res.Resolved {
		t.Fatalf("expected unresolved, got %+v", res)
	}
	// Token source must surface sql.ErrNoRows so callers keep slot_no_token semantics.
	if _, err := youtubeTokenSourceForResolution(t.Context(), res, q, "id", "secret"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows, got %v", err)
	}
}

func TestResolveYouTubeSlot_EmptyOperatorTokenFallsBack(t *testing.T) {
	q := newTestQueue(t)
	// Operator row exists but holds an empty token - must not be used.
	if err := q.SetYouTubeSlotTokenWithSource(1, "default", "", 0, "cli"); err != nil {
		t.Fatalf("seed empty operator slot: %v", err)
	}
	if err := q.SetYouTubeSlotTokenWithSource(2, "personal", "tok-delegated", 0, "android"); err != nil {
		t.Fatalf("seed delegated slot: %v", err)
	}
	res := resolveYouTubeSlot(q, "default")
	if !res.Resolved || res.KeyedBy != SlotKeyedByUserDelegated {
		t.Fatalf("expected delegated fallback, got %+v", res)
	}
}

func TestHandleSources_YouTubeKeyedBy(t *testing.T) {
	// Server harness with a registry and queue; verify keyedBy enrichment.
	q := newTestQueue(t)
	tmux := &TmuxRunner{}
	router := NewRouterFromConfig(tmux, builtinConfig(), false)
	srv := NewServer("test-token", router, q, NewRingLog(10), false, nil)
	// Delegate: smartphone slot keyed to a user.
	if err := q.SetYouTubeSlotTokenWithSource(2, "personal", "tok-delegated", 0, "android"); err != nil {
		t.Fatalf("seed delegated slot: %v", err)
	}
	srv.registry = NewSourceRegistry()
	for _, name := range []string{"yt_watch_later", "yt_liked", "yt_monitored"} {
		srv.registry.Register(&stubSource{name: name})
	}
	req := httptest.NewRequest(http.MethodGet, "/sources", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	srv.handleSources(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var got []SourceHealth
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	found := 0
	for _, h := range got {
		switch h.Name {
		case "yt_watch_later", "yt_liked", "yt_monitored":
			found++
			if h.ResolvedSlot != "personal" || h.KeyedBy != SlotKeyedByUserDelegated {
				t.Fatalf("%s: got slot=%q keyedBy=%q, want personal/user_delegated", h.Name, h.ResolvedSlot, h.KeyedBy)
			}
		}
	}
	if found == 0 {
		t.Fatal("no YouTube sources in /sources output")
	}
}
