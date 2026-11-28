// EPIC-018 M4: YouTube Watch Later auto-sync.
//
// syncWatchLaterAsync pages through the authenticated user's Watch Later
// playlist (ID="WL") via the YouTube Data API v3, enqueues any unseen
// videos for scoring, and emits structured observability events.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	"google.golang.org/api/youtube/v3"
)

// ytPlaylistItem represents a single item from a YouTube playlist page.
type ytPlaylistItem struct {
	VideoID string
	Title   string
}

// execYouTubePlaylistItemsReal fetches one page of items from a YouTube playlist
// using the Data API v3 (playlistItems.list).
func execYouTubePlaylistItemsReal(ctx context.Context, ts oauth2.TokenSource, playlistID, pageToken string) (items []ytPlaylistItem, nextPageToken string, err error) {
	svc, err := youtube.NewService(ctx, option.WithTokenSource(ts))
	if err != nil {
		return nil, "", fmt.Errorf("youtube service init: %w", err)
	}

	call := svc.PlaylistItems.List([]string{"snippet"}).
		PlaylistId(playlistID).
		MaxResults(50)
	if pageToken != "" {
		call = call.PageToken(pageToken)
	}

	resp, err := call.Do()
	if err != nil {
		return nil, "", err
	}

	for _, it := range resp.Items {
		items = append(items, ytPlaylistItem{
			VideoID: it.Snippet.ResourceId.VideoId,
			Title:   it.Snippet.Title,
		})
	}
	return items, resp.NextPageToken, nil
}

// YouTubeWatchLaterSource wraps syncWatchLaterAsync behind the ContentSource interface.
type YouTubeWatchLaterSource struct {
	clientID     string
	clientSecret string
	events       *EventLogger
	autoEnqueue  bool   // EPIC-098 F3: gate for queue.Enqueue() calls
	slot         string // EPIC-181 F4: OAuth slot resolved from config at startup
}

func (s *YouTubeWatchLaterSource) Name() string       { return "yt_watch_later" }
func (s *YouTubeWatchLaterSource) AuthDeps() []string { return []string{"google_youtube"} }

// Start polls the Watch Later playlist every hour until ctx is cancelled.
func (s *YouTubeWatchLaterSource) Start(ctx context.Context, q *Queue, emit func(*ShareRequest) error) error {
	const interval = 1 * time.Hour
	slot := s.slot
	if slot == "" {
		slot = "default"
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
		// EPIC-098 F3: pass autoEnqueue flag to control queue writes
		syncWatchLaterAsync("default", slot, q, s.events, s.clientID, s.clientSecret, s.autoEnqueue, nil)
	}
}

// syncWatchLaterAsync fetches the Watch Later playlist and enqueues unseen
// videos for scoring. Runs in a goroutine; errors are logged, not returned.
// EPIC-018 M4 + M8.
// EPIC-098 F3: autoEnqueue gates queue.Enqueue() calls; when false, videos are
// tracked in dedup but not enqueued for scoring (observe-only mode).
// EPIC-181 F4: slot routes credential lookup to the configured OAuth slot.
func syncWatchLaterAsync(profile string, slot string, q *Queue, events *EventLogger, clientID, clientSecret string, autoEnqueue bool, deps *ytListDeps) {
	deps = deps.resolve()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("syncWatchLaterAsync panic", "recover", r)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	start := time.Now()

	if events != nil {
		_ = events.Emit("source_start", map[string]interface{}{
			"source":  "yt_watch_later",
			"profile": profile,
			"slot":    slot,
		})
	}

	// FDD F3: delegated-slot fallback. Operator slot first, then newest
	// user-delegated (android-delivered) slot. Never poll with an empty token.
	slotRes := resolveYouTubeSlot(q, slot)
	slog.Info("syncWatchLaterAsync: slot resolution",
		"event_type", "youtube_slot_resolution",
		"source", "yt_watch_later",
		"configured_slot", slot,
		"resolved_slot", slotRes.Slot,
		"keyed_by", slotRes.KeyedBy,
		"resolved", slotRes.Resolved,
	)
	ts, err := youtubeTokenSourceForResolution(ctx, slotRes, q, clientID, clientSecret)
	if err != nil {
		if isSQLErrNoRows(err) {
			slog.Warn(
				"syncWatchLaterAsync: slot has no token",
				"event_type", "source_disabled",
				"source", "yt_watch_later",
				"slot", slot,
				"reason", "slot_no_token",
			)
			if events != nil {
				_ = events.Emit("source_disabled", map[string]interface{}{
					"source":   "yt_watch_later",
					"slot":     slot,
					"reason":   "slot_no_token",
					"keyed_by": slotRes.KeyedBy,
				})
			}
			return
		}
		slog.Warn(
			"syncWatchLaterAsync: auth error",
			"event_type", "watchlater_api_error",
			"source", "yt_watch_later",
			"profile", profile,
			"slot", slot,
			"error_class", "auth_error",
			"error", err,
		)
		if events != nil {
			_ = events.Emit("watchlater_api_error", map[string]interface{}{
				"source":      "yt_watch_later",
				"profile":     profile,
				"slot":        slot,
				"error_class": "auth_error",
				"error":       err.Error(),
			})
		}
		return
	}

	var enqueued, skipped int
	var lastErr error
	var lastErrClass string
	pageNum := 0
	nextPageToken := ""

	for {
		pageNum++
		items, next, err := deps.PlaylistItems(ctx, ts, "WL", nextPageToken)
		if err != nil {
			lastErr = err
			errClass, remediation := classifyYouTubeAPIError(err)
			lastErrClass = errClass
			if errClass == "quota_exhausted" {
				slog.Warn(
					"syncWatchLaterAsync: quota exhausted",
					"event_type", "watchlater_quota_exhausted",
					"source", "yt_watch_later",
					"profile", profile,
					"page", pageNum,
					"error_class", errClass,
					"error", err,
				)
				if events != nil {
					_ = events.Emit("watchlater_quota_exhausted", map[string]interface{}{
						"source":      "yt_watch_later",
						"profile":     profile,
						"page":        pageNum,
						"error_class": errClass,
					})
				}
			} else {
				slog.Warn(
					"syncWatchLaterAsync: API error",
					"event_type", "watchlater_api_error",
					"source", "yt_watch_later",
					"profile", profile,
					"error_class", errClass,
					"remediation", remediation,
					"error", err,
				)
				if events != nil {
					_ = events.Emit("watchlater_api_error", map[string]interface{}{
						"source":      "yt_watch_later",
						"profile":     profile,
						"error_class": errClass,
						"remediation": remediation,
						"error":       err.Error(),
					})
				}
			}
			break
		}

		if events != nil {
			_ = events.Emit("watchlater_page_fetched", map[string]interface{}{
				"source":     "yt_watch_later",
				"profile":    profile,
				"page":       pageNum,
				"item_count": len(items),
			})
		}

		if len(items) == 0 && pageNum == 1 {
			if events != nil {
				_ = events.Emit("watchlater_empty", map[string]interface{}{
					"source":  "yt_watch_later",
					"profile": profile,
				})
			}
			break
		}

		for _, item := range items {
			if item.VideoID == "" {
				continue
			}
			isNew, err := q.IsNewContent("yt_watch_later", item.VideoID)
			if err != nil {
				slog.Warn("syncWatchLaterAsync: DB check failed", "video_id", item.VideoID, "error", err)
				continue
			}
			if !isNew {
				skipped++
				if events != nil {
					_ = events.Emit("source_item_skipped", map[string]interface{}{
						"source":   "yt_watch_later",
						"profile":  profile,
						"video_id": item.VideoID,
						"reason":   "already_seen",
					})
				}
				continue
			}

			videoURL := "https://www.youtube.com/watch?v=" + item.VideoID

			// EPIC-098 F3: dedup write happens BEFORE the enqueue gate (RG-2 invariant)
			if autoEnqueue {
				req := &ShareRequest{
					URL:     videoURL,
					Type:    "url",
					Profile: profile,
					Title:   item.Title,
					Action:  "default",
				}
				rowID, err := q.Enqueue(req)
				if err != nil {
					slog.Warn("syncWatchLaterAsync: enqueue failed", "video_id", item.VideoID, "error", err)
					continue
				}
				_ = q.MarkContentSeen("yt_watch_later", item.VideoID, rowID)

				enqueued++
				if events != nil {
					_ = events.Emit("source_item_enqueued", map[string]interface{}{
						"source":       "yt_watch_later",
						"profile":      profile,
						"video_id":     item.VideoID,
						"queue_row_id": rowID,
					})
				}
			} else {
				// Observe-only mode: track dedup but don't enqueue (EPIC-098 F3)
				_ = q.MarkContentSeen("yt_watch_later", item.VideoID, 0)
				if events != nil {
					_ = events.Emit("yt_enqueue_skipped_by_config", map[string]interface{}{
						"source":   "yt_watch_later",
						"video_id": item.VideoID,
					})
				}
				slog.Debug("yt_enqueue_skipped_by_config", "source", "yt_watch_later", "video_id", item.VideoID)
			}
		}

		if next == "" {
			break
		}
		nextPageToken = next
	}

	durMS := time.Since(start).Milliseconds()
	slog.Info(
		"syncWatchLaterAsync: complete",
		"event_type", "source_complete",
		"source", "yt_watch_later",
		"profile", profile,
		"slot", slot,
		"enqueued", enqueued,
		"skipped", skipped,
		"duration_ms", durMS,
	)
	if events != nil {
		payload := map[string]interface{}{
			"source":      "yt_watch_later",
			"profile":     profile,
			"slot":        slot,
			"enqueued":    enqueued,
			"skipped":     skipped,
			"duration_ms": durMS,
		}
		if lastErr != nil {
			payload["error_class"] = lastErrClass
			payload["error"] = lastErr.Error()
		}
		_ = events.Emit("source_complete", payload)
	}
}

// isSQLErrNoRows returns true when err is database/sql.ErrNoRows.
func isSQLErrNoRows(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}

// isQuotaExhausted returns true when err looks like a YouTube API 403 quota error.
func isQuotaExhausted(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return containsAny(s, "quotaExceeded", "rateLimitExceeded", "403")
}

// containsAny returns true if s contains any of the given substrings.
func containsAny(s string, substrs ...string) bool {
	for _, sub := range substrs {
		if len(s) >= len(sub) {
			for i := 0; i <= len(s)-len(sub); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
		}
	}
	return false
}
