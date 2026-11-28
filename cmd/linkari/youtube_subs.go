// EPIC-019 M6: YouTube subscription feed background worker.
//
// watchSubscriptionsAsync polls the authenticated user's YouTube subscriptions,
// fetches recent uploads from each channel's uploads playlist, and enqueues
// new videos for scoring. Emits structured observability events and optionally
// fires a daily push digest summarising worth-watching vs. skipped counts.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	"google.golang.org/api/youtube/v3"
)

// ytSubscription represents a single YouTube subscription channel.
type ytSubscription struct {
	ChannelID string
	Title     string
}

// ytListDeps carries the YouTube Data API list calls used by the polled
// source workers (subscriptions, Watch Later, liked videos), so tests inject
// stubs per call instead of swapping package globals. nil fields resolve to
// production implementations; a nil *ytListDeps is valid. EPIC-258 M2: was
// package vars execYouTubeSubscriptionsList, execYouTubeChannelsList,
// execYouTubePlaylistItemsList, execYouTubePlaylistItems.
type ytListDeps struct {
	// SubscriptionsList fetches all subscription channels.
	SubscriptionsList func(ctx context.Context, ts oauth2.TokenSource) ([]ytSubscription, error)
	// ChannelsList fetches the uploads playlist ID for each channel.
	ChannelsList func(ctx context.Context, ts oauth2.TokenSource, channelIDs []string) (map[string]string, error)
	// PlaylistItemsList fetches the most recent items from an uploads playlist.
	PlaylistItemsList func(ctx context.Context, ts oauth2.TokenSource, playlistID string) ([]ytPlaylistItem, error)
	// PlaylistItems fetches one page of a playlist (WL/LL pagination variant).
	PlaylistItems func(ctx context.Context, ts oauth2.TokenSource, playlistID, pageToken string) ([]ytPlaylistItem, string, error)
}

// resolve returns d with any nil field filled from production defaults.
// Accepts a nil receiver.
func (d *ytListDeps) resolve() *ytListDeps {
	out := ytListDeps{}
	if d != nil {
		out = *d
	}
	if out.SubscriptionsList == nil {
		out.SubscriptionsList = execYouTubeSubscriptionsListReal
	}
	if out.ChannelsList == nil {
		out.ChannelsList = execYouTubeChannelsListReal
	}
	if out.PlaylistItemsList == nil {
		out.PlaylistItemsList = execYouTubePlaylistItemsListReal
	}
	if out.PlaylistItems == nil {
		out.PlaylistItems = execYouTubePlaylistItemsReal
	}
	return &out
}

// execYouTubeSubscriptionsListReal fetches all subscription channels for the
// authenticated user via subscriptions.list(mine=true).
func execYouTubeSubscriptionsListReal(ctx context.Context, ts oauth2.TokenSource) ([]ytSubscription, error) {
	svc, err := youtube.NewService(ctx, option.WithTokenSource(ts))
	if err != nil {
		return nil, fmt.Errorf("youtube service: %w", err)
	}

	var subs []ytSubscription
	pageToken := ""
	for {
		call := svc.Subscriptions.List([]string{"snippet"}).
			Mine(true).
			MaxResults(50)
		if pageToken != "" {
			call = call.PageToken(pageToken)
		}
		resp, err := call.Do()
		if err != nil {
			return nil, err
		}
		for _, s := range resp.Items {
			subs = append(subs, ytSubscription{
				ChannelID: s.Snippet.ResourceId.ChannelId,
				Title:     s.Snippet.Title,
			})
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return subs, nil
}

// execYouTubeChannelsListReal fetches the uploads playlist ID for each channel.
// Returns a map of channelID → uploadsPlaylistID.
func execYouTubeChannelsListReal(ctx context.Context, ts oauth2.TokenSource, channelIDs []string) (map[string]string, error) {
	if len(channelIDs) == 0 {
		return nil, nil
	}
	svc, err := youtube.NewService(ctx, option.WithTokenSource(ts))
	if err != nil {
		return nil, fmt.Errorf("youtube service: %w", err)
	}

	result := make(map[string]string, len(channelIDs))
	// YouTube API allows up to 50 IDs per channels.list call.
	for i := 0; i < len(channelIDs); i += 50 {
		end := i + 50
		if end > len(channelIDs) {
			end = len(channelIDs)
		}
		batch := channelIDs[i:end]
		resp, err := svc.Channels.List([]string{"contentDetails"}).
			Id(batch...).
			MaxResults(50).
			Do()
		if err != nil {
			return nil, err
		}
		for _, ch := range resp.Items {
			result[ch.Id] = ch.ContentDetails.RelatedPlaylists.Uploads
		}
	}
	return result, nil
}

// execYouTubePlaylistItemsListReal fetches the most recent 10 items from an
// uploads playlist (no pagination — we only want recent videos).
func execYouTubePlaylistItemsListReal(ctx context.Context, ts oauth2.TokenSource, playlistID string) ([]ytPlaylistItem, error) {
	svc, err := youtube.NewService(ctx, option.WithTokenSource(ts))
	if err != nil {
		return nil, fmt.Errorf("youtube service: %w", err)
	}

	resp, err := svc.PlaylistItems.List([]string{"snippet"}).
		PlaylistId(playlistID).
		MaxResults(10).
		Do()
	if err != nil {
		return nil, err
	}

	var items []ytPlaylistItem
	for _, it := range resp.Items {
		items = append(items, ytPlaylistItem{
			VideoID: it.Snippet.ResourceId.VideoId,
			Title:   it.Snippet.Title,
		})
	}
	return items, nil
}

// YouTubeSubsSource wraps watchSubscriptionsAsync behind the ContentSource interface.
type YouTubeSubsSource struct {
	clientID     string
	clientSecret string
	events       *EventLogger
	autoEnqueue  bool // EPIC-098 F3: gate for queue.Enqueue() calls
}

func (s *YouTubeSubsSource) Name() string       { return "yt_monitored" }
func (s *YouTubeSubsSource) AuthDeps() []string { return []string{"google_youtube"} }

// Start polls subscription channels every hour with exponential backoff on error.
// Matches the timing of the former backgroundWorkerPool worker.
func (s *YouTubeSubsSource) Start(ctx context.Context, q *Queue, emit func(*ShareRequest) error) error {
	const interval = 1 * time.Hour
	const maxBackoff = 4 * time.Hour
	consecutive := 0
	for {
		delay := interval
		if consecutive > 0 {
			d := interval * (1 << min(consecutive, 4))
			if d > maxBackoff {
				d = maxBackoff
			}
			delay = d
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
		// EPIC-098 F3: pass autoEnqueue flag to control queue writes
		if err := watchSubscriptionsAsync("default", q, s.events, s.clientID, s.clientSecret, s.autoEnqueue, nil); err != nil {
			consecutive++
			slog.Warn(
				"yt_monitored source error",
				"consecutive_failures", consecutive,
				"error", err,
			)
		} else {
			consecutive = 0
		}
	}
}

// watchSubscriptionsAsync polls all subscription channels and enqueues new
// videos for scoring. Designed to run as a periodic background worker.
// EPIC-019 M6 + M10.
// EPIC-098 F3: autoEnqueue gates queue.Enqueue() calls; when false, videos are
// tracked in dedup but not enqueued for scoring (observe-only mode).
func watchSubscriptionsAsync(profile string, q *Queue, events *EventLogger, clientID, clientSecret string, autoEnqueue bool, deps *ytListDeps) (retErr error) {
	deps = deps.resolve()
	defer func() {
		if r := recover(); r != nil {
			slog.Error("watchSubscriptionsAsync panic", "recover", r)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	start := time.Now()

	if events != nil {
		_ = events.Emit("source_start", map[string]interface{}{
			"source":  "yt_monitored",
			"profile": profile,
		})
	}

	// FDD F3: delegated-slot fallback. The 'default' operator slot first, then
	// newest user-delegated (android-delivered) slot. Never poll with an empty
	// token; keep youtube_auth_missing / slot_no_token semantics when nothing
	// resolves.
	slotRes := resolveYouTubeSlot(q, "default")
	slog.Info("watchSubscriptionsAsync: slot resolution",
		"event_type", "youtube_slot_resolution",
		"source", "yt_monitored",
		"configured_slot", "default",
		"resolved_slot", slotRes.Slot,
		"keyed_by", slotRes.KeyedBy,
		"resolved", slotRes.Resolved,
	)
	ts, err := youtubeTokenSourceForResolution(ctx, slotRes, q, clientID, clientSecret)
	if err != nil {
		if isSQLErrNoRows(err) {
			slog.Warn(
				"watchSubscriptionsAsync: slot has no token",
				"event_type", "source_disabled",
				"source", "yt_monitored",
				"slot", "default",
				"reason", "slot_no_token",
				"error_class", "youtube_auth_missing",
			)
			if events != nil {
				_ = events.Emit("source_disabled", map[string]interface{}{
					"source":      "yt_monitored",
					"slot":        "default",
					"reason":      "slot_no_token",
					"keyed_by":    slotRes.KeyedBy,
					"error_class": "youtube_auth_missing",
				})
			}
			return err
		}
		slog.Warn(
			"watchSubscriptionsAsync: auth error",
			"event_type", "subscriptions_api_error",
			"profile", profile,
			"error_class", "auth_error",
			"error", err,
		)
		if events != nil {
			_ = events.Emit("subscriptions_api_error", map[string]interface{}{
				"source":      "yt_monitored",
				"profile":     profile,
				"error_class": "auth_error",
				"error":       err.Error(),
			})
		}
		return err
	}

	// Step 1: fetch all subscription channels.
	subs, err := deps.SubscriptionsList(ctx, ts)
	if err != nil {
		errClass, remediation := classifyYouTubeAPIError(err)
		evType := "subscriptions_api_error"
		if errClass == "quota_exhausted" {
			evType = "subscriptions_quota_exceeded"
		}
		slog.Warn(
			"watchSubscriptionsAsync: subscriptions.list failed",
			"event_type", evType,
			"profile", profile,
			"error_class", errClass,
			"remediation", remediation,
			"error", err,
		)
		if events != nil {
			_ = events.Emit(evType, map[string]interface{}{
				"source":      "yt_monitored",
				"profile":     profile,
				"error_class": errClass,
				"remediation": remediation,
				"error":       err.Error(),
			})
		}
		return err
	}

	if len(subs) == 0 {
		if events != nil {
			_ = events.Emit("subscription_digest_empty", map[string]interface{}{
				"source":  "yt_monitored",
				"profile": profile,
			})
		}
		return
	}

	// Step 2: fetch uploads playlist IDs for all channels.
	channelIDs := make([]string, len(subs))
	for i, s := range subs {
		channelIDs[i] = s.ChannelID
	}
	uploadsPlaylists, err := deps.ChannelsList(ctx, ts, channelIDs)
	if err != nil {
		slog.Warn(
			"watchSubscriptionsAsync: channels.list failed",
			"event_type", "subscriptions_api_error",
			"profile", profile,
			"error_class", "channels_list_error",
			"error", err,
		)
		if events != nil {
			_ = events.Emit("subscriptions_api_error", map[string]interface{}{
				"source":      "yt_monitored",
				"profile":     profile,
				"error_class": "channels_list_error",
				"error":       err.Error(),
			})
		}
		return err
	}

	// Step 3: for each channel, fetch recent uploads and enqueue new videos.
	var totalEnqueued, totalSkipped int
	channelsPolled := 0

	for _, sub := range subs {
		uploadsID, ok := uploadsPlaylists[sub.ChannelID]
		if !ok || uploadsID == "" {
			continue
		}

		items, err := deps.PlaylistItemsList(ctx, ts, uploadsID)
		if err != nil {
			slog.Warn(
				"watchSubscriptionsAsync: playlistItems.list failed",
				"event_type", "subscriptions_api_error",
				"profile", profile,
				"channel_id", sub.ChannelID,
				"error_class", "playlist_items_error",
				"error", err,
			)
			if events != nil {
				_ = events.Emit("subscriptions_api_error", map[string]interface{}{
					"source":      "yt_monitored",
					"profile":     profile,
					"error_class": "playlist_items_error",
					"error":       err.Error(),
				})
			}
			// Per-channel error: log and continue to next channel.
			continue
		}

		channelsPolled++
		newVideoCount := 0

		for _, item := range items {
			if item.VideoID == "" {
				continue
			}
			isNew, err := q.IsNewContent("yt_monitored", item.VideoID)
			if err != nil {
				slog.Warn("watchSubscriptionsAsync: DB check failed", "video_id", item.VideoID, "error", err)
				continue
			}
			if !isNew {
				totalSkipped++
				if events != nil {
					_ = events.Emit("source_item_skipped", map[string]interface{}{
						"source":   "yt_monitored",
						"profile":  profile,
						"video_id": item.VideoID,
						"reason":   "already_seen",
					})
				}
				continue
			}

			videoURL := "https://www.youtube.com/watch?v=" + item.VideoID

			// EPIC-098 F3: dedup write happens BEFORE the enqueue gate (RG-2 invariant)
			// This ensures re-enabling auto_enqueue doesn't cause backfill of old items
			if autoEnqueue {
				req := &ShareRequest{
					URL:     videoURL,
					Type:    "url",
					Profile: profile,
					Title:   item.Title,
					Action:  "uinit_auto",
				}
				rowID, err := q.Enqueue(req)
				if err != nil {
					slog.Warn("watchSubscriptionsAsync: enqueue failed", "video_id", item.VideoID, "error", err)
					continue
				}
				_ = q.MarkContentSeen("yt_monitored", item.VideoID, rowID)

				newVideoCount++
				totalEnqueued++

				if events != nil {
					_ = events.Emit("source_item_enqueued", map[string]interface{}{
						"source":       "yt_monitored",
						"profile":      profile,
						"channel_id":   sub.ChannelID,
						"video_id":     item.VideoID,
						"queue_row_id": rowID,
					})
				}
			} else {
				// Observe-only mode: track dedup but don't enqueue (EPIC-098 F3)
				_ = q.MarkContentSeen("yt_monitored", item.VideoID, 0)
				if events != nil {
					_ = events.Emit("yt_enqueue_skipped_by_config", map[string]interface{}{
						"source":   "yt_monitored",
						"video_id": item.VideoID,
					})
				}
				slog.Debug("yt_enqueue_skipped_by_config", "source", "yt_monitored", "video_id", item.VideoID)
			}
		}

		if events != nil {
			_ = events.Emit("subscription_channel_discovered", map[string]interface{}{
				"source":          "yt_monitored",
				"profile":         profile,
				"channel_id":      sub.ChannelID,
				"new_video_count": newVideoCount,
			})
		}
	}

	durMS := time.Since(start).Milliseconds()
	slog.Info(
		"watchSubscriptionsAsync: complete",
		"event_type", "source_complete",
		"source", "yt_monitored",
		"profile", profile,
		"channels_polled", channelsPolled,
		"videos_enqueued", totalEnqueued,
		"videos_skipped", totalSkipped,
		"duration_ms", durMS,
	)
	if events != nil {
		_ = events.Emit("source_complete", map[string]interface{}{
			"source":          "yt_monitored",
			"profile":         profile,
			"channels_polled": channelsPolled,
			"videos_enqueued": totalEnqueued,
			"videos_skipped":  totalSkipped,
			"duration_ms":     durMS,
		})
	}

	// Step 4: daily digest if there are any scored videos today.
	worthWatching, skipped, err := q.CountScoredMonitoredVideosToday(profile)
	if err != nil {
		slog.Warn("watchSubscriptionsAsync: CountScoredMonitoredVideosToday failed", "error", err)
	} else if worthWatching+skipped > 0 {
		body := fmt.Sprintf("%d worth watching, %d skipped", worthWatching, skipped)
		if err := q.EnqueueSubscriptionDigest(profile, body, worthWatching, skipped); err != nil {
			slog.Warn("watchSubscriptionsAsync: EnqueueSubscriptionDigest failed", "error", err)
		} else if events != nil {
			_ = events.Emit("subscription_digest_sent", map[string]interface{}{
				"source":         "yt_monitored",
				"profile":        profile,
				"worth_watching": worthWatching,
				"skipped":        skipped,
			})
		}
	} else if events != nil {
		_ = events.Emit("subscription_digest_empty", map[string]interface{}{
			"source":  "yt_monitored",
			"profile": profile,
		})
	}
	return nil
}
