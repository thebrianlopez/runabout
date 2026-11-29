// YouTube delegated-slot resolution (FDD F3, YouTube AccountDelegation).
//
// The sync path must never poll with an empty token. Tokens live in
// youtube_oauth_slots: operator-configured slots are keyed (user_id=1, slot)
// with source='cli'; the Android app delivers delegated credentials via
// POST /auth/youtube into user_id-keyed slots with source='android'.
//
// Resolution order for a source/profile:
//  1. the configured slot for that source/profile (operator slot),
//  2. the newest user-delegated row (non-'cli' source, non-empty token).
//
// When nothing resolves, callers keep the existing youtube_auth_missing /
// slot_no_token semantics unchanged.
package main

import (
	"context"
	"database/sql"
	"log/slog"

	"golang.org/x/oauth2"
)

const (
	// SlotKeyedByOperator marks an operator-configured slot (user_id=1, config-driven).
	SlotKeyedByOperator = "operator"
	// SlotKeyedByUserDelegated marks a user_id-keyed fallback slot from POST /auth/youtube.
	SlotKeyedByUserDelegated = "user_delegated"
)

// YouTubeSlotResolution is the outcome of delegated-slot resolution.
type YouTubeSlotResolution struct {
	Slot     string // slot_name holding the refresh token
	KeyedBy  string // SlotKeyedByOperator or SlotKeyedByUserDelegated
	UserID   int64  // row owner; user_id=1 for operator slots
	Resolved bool   // false when neither operator nor delegated token exists
}

// resolveYouTubeSlot picks the token backing a source's configured slot.
// Order: (a) operator slot (user_id=1) when it holds a non-empty refresh
// token; (b) the newest user-delegated row (source != 'cli', non-empty
// refresh token), most recently updated first. Read-only over the existing
// youtube_oauth_slots table; no schema changes.
func resolveYouTubeSlot(q *Queue, slot string) YouTubeSlotResolution {
	if q == nil || q.db == nil {
		return YouTubeSlotResolution{}
	}
	if slot == "" {
		slot = "default"
	}
	// (a) Operator-configured slot.
	if token, _, err := q.GetYouTubeSlotToken(1, slot); err == nil && token != "" {
		slog.Debug("youtube slot resolved to operator credential",
			"event_type", "youtube_slot_unresolved_diag",
			"configured_slot", slot, "resolved_slot", slot,
			"keyed_by", SlotKeyedByOperator, "resolved", true)
		return YouTubeSlotResolution{Slot: slot, KeyedBy: SlotKeyedByOperator, UserID: 1, Resolved: true}
	}
	// (b) Newest user-delegated slot (android POST /auth/youtube).
	var res YouTubeSlotResolution
	err := q.db.QueryRow(
		`SELECT user_id, slot_name FROM youtube_oauth_slots
		 WHERE refresh_token != '' AND COALESCE(source,'cli') != 'cli'
		 ORDER BY updated_at DESC, id DESC LIMIT 1`,
	).Scan(&res.UserID, &res.Slot)
	if err != nil {
		// Nothing resolved. Emit a one-shot diagnostic distinguishing the two
		// operator-facing causes: no delegated row was ever stored, versus a
		// row exists but holds an empty token. Counts cover all non-cli rows
		// regardless of slot, so a slot-name mismatch still shows up here.
		var total, delegated int
		_ = q.db.QueryRow(`SELECT COUNT(*),
			SUM(CASE WHEN COALESCE(source,'cli') != 'cli' AND refresh_token != '' THEN 1 ELSE 0 END)
			FROM youtube_oauth_slots`).Scan(&total, &delegated)
		slog.Warn("youtube slot resolution found no usable token",
			"event_type", "youtube_slot_unresolved_diag",
			"configured_slot", slot, "error_class", "slot_no_token",
			"total_slot_rows", total, "usable_delegated_rows", delegated,
			"hint", "usable_delegated_rows=0 means POST /auth/youtube never stored a token (or store failed); rows>0 but still unresolved means empty/CLI-only tokens")
		return YouTubeSlotResolution{}
	}
	res.KeyedBy = SlotKeyedByUserDelegated
	res.Resolved = true
	return res
}

// youtubeTokenSourceForResolution builds a token source for a resolved slot.
// Returns sql.ErrNoRows when nothing resolved, so callers keep the existing
// slot_no_token / youtube_auth_missing handling.
func youtubeTokenSourceForResolution(ctx context.Context, res YouTubeSlotResolution, q *Queue, clientID, clientSecret string) (oauth2.TokenSource, error) {
	if !res.Resolved {
		return nil, sql.ErrNoRows
	}
	return youtubeTokenSourceForSlot(ctx, res.Slot, res.UserID, q, clientID, clientSecret)
}
