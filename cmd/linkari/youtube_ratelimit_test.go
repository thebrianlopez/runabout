package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// runScoreYouTubeWithStub enqueues a relayed YouTube row, runs scoreYouTubeAsync
// against a yt-dlp stub that always returns stubErr, and returns the queue,
// row id, events log, and number of yt-dlp invocations.
func runScoreYouTubeWithStub(t *testing.T, stubErr error, preRetryCount int) (*Queue, int64, string, int32) {
	t.Helper()
	var calls int32
	deps := &ytDeps{Ytdlp: func(_ context.Context, _, _ string) (string, ytVideoMeta, error) {
		atomic.AddInt32(&calls, 1)
		return "", ytVideoMeta{}, stubErr
	}}
	deps.FallbackToAudio = boolPtr(false)
	deps.SubtitleMaxRetries = intPtr(2)

	evtPath := filepath.Join(t.TempDir(), "events.jsonl")
	el, err := NewEventLogger(evtPath)
	if err != nil {
		t.Fatalf("NewEventLogger: %v", err)
	}
	defer el.Close()

	q := newTestQueue(t)
	req := ShareRequest{Type: "url", URL: "https://www.youtube.com/watch?v=rl", Profile: "eng"}
	id, err := q.Enqueue(&req)
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := q.MarkRelayed(id); err != nil {
		t.Fatalf("MarkRelayed: %v", err)
	}
	if preRetryCount > 0 {
		if _, err := q.db.Exec("UPDATE queue SET retry_count=? WHERE id=?", preRetryCount, id); err != nil {
			t.Fatalf("set retry_count: %v", err)
		}
	}
	req.QueueRowID = id

	done := make(chan struct{})
	go func() {
		defer close(done)
		scoreYouTubeAsync(req, q, "yt-dlp", el, "", nil, deps)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("scoreYouTubeAsync timed out")
	}
	return q, id, readEventLog(t, el, evtPath), atomic.LoadInt32(&calls)
}

func TestIsYTRateLimited(t *testing.T) {
	if !isYTRateLimited(fmt.Errorf("%w: exit status 1: ERROR: unable to download video subtitles: HTTP Error 429: Too Many Requests", errYTExtractFailed)) {
		t.Error("429 error not detected")
	}
	if isYTRateLimited(fmt.Errorf("yt-dlp: exit status 1: HTTP Error 403: Forbidden")) {
		t.Error("403 misdetected as rate limit")
	}
	if isYTRateLimited(nil) {
		t.Error("nil misdetected as rate limit")
	}
}

func TestYTRateLimitBackoff_Schedule(t *testing.T) {
	want := []time.Duration{60 * time.Second, 120 * time.Second, 240 * time.Second, 480 * time.Second, 960 * time.Second}
	for i, w := range want {
		if got := ytRateLimitBackoff(i + 1); got != w {
			t.Errorf("attempt %d: got %v, want %v", i+1, got, w)
		}
	}
}

// 429: single yt-dlp call, no fast retries, row re-queued pending with a long
// retry_after and the distinct reason; terminal-failure event not emitted.
func TestScoreYouTube_429_RequeuesWithBackoff(t *testing.T) {
	err429 := fmt.Errorf("%w: exit status 1: ERROR: HTTP Error 429: Too Many Requests", errYTExtractFailed)
	before := time.Now().Unix()
	q, id, events, calls := runScoreYouTubeWithStub(t, err429, 0)

	if calls != 1 {
		t.Errorf("yt-dlp calls = %d, want 1 (no fast retries on 429)", calls)
	}
	row, err := q.GetByID(id)
	if err != nil || row == nil {
		t.Fatalf("GetByID: %v", err)
	}
	if row.Status != "pending" {
		t.Errorf("status = %q, want pending", row.Status)
	}
	if row.ErrorReason != errReasonYTRateLimited {
		t.Errorf("error_reason = %q, want %q", row.ErrorReason, errReasonYTRateLimited)
	}
	if row.RetryCount != 1 {
		t.Errorf("retry_count = %d, want 1", row.RetryCount)
	}
	if delay := row.RetryAfter - before; delay < 59 || delay > 70 {
		t.Errorf("retry_after delay = %ds, want ~60s", delay)
	}
	if !strings.Contains(events, `"yt_dlp_rate_limited"`) {
		t.Errorf("yt_dlp_rate_limited event missing:\n%s", events)
	}
	if strings.Contains(events, `"yt_dlp_terminal_failed"`) {
		t.Errorf("429 must not emit yt_dlp_terminal_failed:\n%s", events)
	}
	// Pending row must not be replayed before retry_after elapses.
	pending, _ := q.Pending()
	for _, p := range pending {
		if p.ID == id {
			t.Error("rate-limited row is immediately eligible for replay")
		}
	}
}

// Backoff doubles with each 429 retry and the 429 retries are capped.
func TestScoreYouTube_429_BackoffDoublesAndCaps(t *testing.T) {
	err429 := fmt.Errorf("%w: HTTP Error 429", errYTExtractFailed)

	before := time.Now().Unix()
	q, id, _, _ := runScoreYouTubeWithStub(t, err429, 2)
	row, _ := q.GetByID(id)
	if row.RetryCount != 3 {
		t.Errorf("retry_count = %d, want 3", row.RetryCount)
	}
	if delay := row.RetryAfter - before; delay < 239 || delay > 250 {
		t.Errorf("third 429 retry delay = %ds, want ~240s", delay)
	}

	q, id, events, _ := runScoreYouTubeWithStub(t, err429, ytRateLimitMaxRetries)
	row, _ = q.GetByID(id)
	if row.Status != "failed" || row.ErrorReason != errReasonYTRateLimitedExhausted {
		t.Errorf("past cap: got (%q, %q), want (failed, %q)", row.Status, row.ErrorReason, errReasonYTRateLimitedExhausted)
	}
	if strings.Contains(events, `"yt_dlp_terminal_failed"`) {
		t.Errorf("exhausted 429 must not use yt_dlp_terminal_failed reason:\n%s", events)
	}
}

// Non-429 failures keep the existing fast-retry + terminal-failure behavior.
func TestScoreYouTube_Non429_KeepsFastRetryAndTerminalFailure(t *testing.T) {
	q, id, events, calls := runScoreYouTubeWithStub(t, fmt.Errorf("yt-dlp: exit status 1: HTTP Error 403: Forbidden"), 0)

	if calls != 3 {
		t.Errorf("yt-dlp calls = %d, want 3 (1 + SubtitleMaxRetries=2)", calls)
	}
	row, _ := q.GetByID(id)
	if row.Status != "failed" || row.ErrorReason != "yt_dlp_terminal_failed" {
		t.Errorf("got (%q, %q), want (failed, yt_dlp_terminal_failed)", row.Status, row.ErrorReason)
	}
	if strings.Contains(events, "yt_dlp_rate_limited") {
		t.Errorf("non-429 emitted rate-limit event:\n%s", events)
	}
}

// A row that cleared its 429 and reaches no-subtitles gets its retry_count
// reset so the audio fallback budget is intact.
func TestClearRateLimitRetries(t *testing.T) {
	q := newTestQueue(t)
	req := ShareRequest{Type: "url", URL: "https://www.youtube.com/watch?v=clr", Profile: "eng"}
	id, err := q.Enqueue(&req)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.EnqueueRateLimitedRetry(id, 3, time.Minute); err != nil {
		t.Fatal(err)
	}
	q.ClearRateLimitRetries(id)
	row, _ := q.GetByID(id)
	if row.RetryCount != 0 || row.ErrorReason != "" || row.RetryAfter != 0 {
		t.Errorf("not cleared: %+v", row)
	}
	// Audio retry state must be untouched.
	if err := q.EnqueueAudioRetry(id, 2); err != nil {
		t.Fatal(err)
	}
	q.ClearRateLimitRetries(id)
	row, _ = q.GetByID(id)
	if row.RetryCount != 2 || row.ErrorReason != "yt_audio_pending_retry" {
		t.Errorf("audio retry state clobbered: %+v", row)
	}
}
