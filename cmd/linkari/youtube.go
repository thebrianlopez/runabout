// EPIC-009 M3/M4: YouTube transcription via yt-dlp.
//
// runYtdlpExtract downloads subtitles for a YouTube URL using yt-dlp, strips
// SRT timing markers, and returns the plain-text transcript and video title.
// scoreYouTubeAsync is the async pipeline goroutine that wires extraction into
// the scoring, persistence, and FCM push flow. EPIC-009 M4.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var errYTNoSubtitles = errors.New("yt-dlp: no subtitle track available")

var errYTExtractFailed = errors.New("yt-dlp: subtitle extraction failed")

const ytStderrMaxChars = 512

func ytdlpStderrTail(err error) string {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || len(exitErr.Stderr) == 0 {
		return ""
	}

	var errorLines []string
	var allLines []string
	for _, line := range strings.Split(string(exitErr.Stderr), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		allLines = append(allLines, line)
		if strings.HasPrefix(line, "ERROR:") {
			errorLines = append(errorLines, line)
		}
	}

	lines := errorLines
	if len(lines) == 0 {
		lines = allLines
	}
	if len(lines) == 0 {
		return ""
	}

	detail := strings.Join(lines, "; ")
	if len(detail) > ytStderrMaxChars {
		detail = detail[len(detail)-ytStderrMaxChars:]
	}
	return detail
}

func ytdlpExitDetail(err error) string {
	if err == nil {
		return ""
	}
	if tail := ytdlpStderrTail(err); tail != "" {
		return fmt.Sprintf("%v: %s", err, tail)
	}
	return err.Error()
}

// ytSubtitleLangs is the yt-dlp --sub-langs value. Defaults to "en.*,en".
// Overridden by ServerConfig.YouTube.SubtitleLangs via initClaudeConfig().
var ytSubtitleLangs = "en.*,en"

// ytCookiesFile is the yt-dlp --cookies path (EPIC-279). Empty omits the flag.
var ytCookiesFile string

// ytdlpCookieArgs returns the --cookies args for the configured file, or nil.
// applyYouTubeCookies wires the configured cookies file (EPIC-279 M1b).
func applyYouTubeCookies(cfg *ServerConfig) {
	ytCookiesFile = youTubeCookiesPath(cfg)
}

func youTubeCookiesPath(cfg *ServerConfig) string {
	if cfg == nil {
		return ""
	}
	return cfg.YouTube.CookiesFile
}

func ytdlpCookieArgs() []string { return cookieArgsFor(ytCookiesFile) }

func cookieArgsFor(file string) []string {
	if file == "" {
		return nil
	}
	return []string{"--cookies", file}
}

// ytdlpArgs prepends cookie args to args.
func ytdlpArgs(args ...string) []string {
	return append(ytdlpCookieArgs(), args...)
}

// ytTimeoutSeconds is the yt-dlp extraction timeout in seconds. Defaults to 30.
// Overridden by ServerConfig.YouTube.TimeoutSeconds via initClaudeConfig().
var ytTimeoutSeconds = 30

// ytFallbackToAudio enables the audio-download fallback when yt-dlp finds no
// subtitles. When true, scoreYouTubeAsync and transcribeYouTubeAsync attempt
// yt-dlp audio download → ffmpeg → whisper before marking the row failed.
// Default true (EPIC-003 M5). Overridable via server.yaml youtube.fallback_to_audio: false.
var ytFallbackToAudio = true

// ytSubtitleTimeoutSecs is the yt-dlp subtitle extraction deadline in seconds.
// Default 30; configurable via [server.youtube].subtitle_timeout_secs. EPIC-109.
var ytSubtitleTimeoutSecs = 30

// ytSubtitleMaxRetries is the dead-letter retry limit for yt_dlp_failed on
// subtitle extraction. Default 2; configurable via [server.youtube].max_retries. EPIC-109.
var ytSubtitleMaxRetries = 2

// ytRateLimitMaxRetries is the number of row-level retries allowed after YouTube
// answers a subtitle download with HTTP 429. These retries are tracked in
// queue.retry_count and are independent of ytSubtitleMaxRetries, so a rate
// limit never consumes the yt_dlp_terminal_failed budget.
const ytRateLimitMaxRetries = 5

// ytRateLimitBaseDelay is the first 429 backoff; each further retry doubles it
// (60s, 120s, 240s, 480s, 960s).
const ytRateLimitBaseDelay = 60 * time.Second

// Queue error_reason values for HTTP 429 handling. The first marks a row that
// is pending a delayed retry; the second marks a row that stayed rate limited
// past ytRateLimitMaxRetries.
const (
	errReasonYTRateLimited          = "yt_dlp_rate_limited"
	errReasonYTRateLimitedExhausted = "yt_dlp_rate_limited_exhausted"
)

// progressTranscribingAudio is the queue progress value set while whisper-cli
// runs. CPU-bound inference of long videos can legitimately outlast the relayed
// watchdog max age, so the watchdog skips rows in this state.
const progressTranscribingAudio = "transcribing_audio"

// isYTRateLimited reports whether a yt-dlp failure was an HTTP 429 from YouTube.
func isYTRateLimited(err error) bool {
	return err != nil && strings.Contains(err.Error(), "HTTP Error 429")
}

// ytRateLimitBackoff returns the retry delay for the nth (1-based) 429 retry.
func ytRateLimitBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	return ytRateLimitBaseDelay << (attempt - 1)
}

// ytSubtitleSem bounds concurrent yt-dlp subtitle invocations to at most
// max_concurrency simultaneous jobs. Default cap=3; resized by initClaudeConfig
// from [server.youtube].max_concurrency. EPIC-109.
var ytSubtitleSem = make(chan struct{}, 3)

// ytAudioSem serializes whisper-cli invocations to prevent concurrent model loads
// from exhausting available memory (EPIC-108 M1). Cap=1 by default; resized by
// initClaudeConfig when [server.whisper].max_concurrency is set.
var ytAudioSem = make(chan struct{}, 1)

// ytWhisperTimeoutSecs overrides the computed whisper deadline when > 0.
// Set by initClaudeConfig from [server.whisper].timeout_secs. EPIC-108 M2.
var ytWhisperTimeoutSecs int

// ytAudioMaxRetries is the dead-letter retry limit for audio fallback jobs.
// Default 3; configurable via [server.whisper].max_retries. EPIC-108 M3.
var ytAudioMaxRetries = 3

// whisperDeadlineSecs returns the wall-clock budget for a single whisper-cli run.
// If configSecs > 0 it wins; otherwise uses max(audioDurationSecs×2, 900).
func whisperDeadlineSecs(audioDurationSecs, configSecs int) int {
	if configSecs > 0 {
		return configSecs
	}
	d := audioDurationSecs * 2
	if d < 900 {
		d = 900
	}
	return d
}

// enqueueTranscriptPush is the production FCM transcript push delivery.
// EPIC-110 M1. EPIC-258 M2: was the package var enqueueTranscriptPushFn;
// now threaded through ytDeps.TranscriptPush.
func enqueueTranscriptPush(q *Queue, profile, slug, verdict, url string) error {
	return q.EnqueueTranscriptPush(profile, slug, verdict, url)
}

// ytVideoMeta is the subset of yt-dlp JSON output we care about.
// EPIC-090 M4: added Duration and SubtitleType.
// EPIC-012 M4: added IsShorts and ChannelID.
type ytVideoMeta struct {
	Title        string `json:"title"`
	ID           string `json:"id"`
	Duration     int    `json:"duration"` // seconds
	ChannelID    string `json:"channel_id"`
	SubtitleType string // "manual" | "auto" — detected from yt-dlp JSON
	IsShorts     bool   // set by detectShorts after meta is populated
}

// ytRawMeta is used to parse the subtitle availability fields from yt-dlp JSON
// so we can determine whether the extracted subtitles are manually uploaded
// ("manual") or auto-generated ("auto"). EPIC-090 M4.
type ytRawMeta struct {
	Title             string                     `json:"title"`
	ID                string                     `json:"id"`
	Duration          int                        `json:"duration"`
	ChannelID         string                     `json:"channel_id"`
	Subtitles         map[string]json.RawMessage `json:"subtitles"`
	AutomaticCaptions map[string]json.RawMessage `json:"automatic_captions"`
}

// detectShorts reports whether the given YouTube video is a Short.
// A video is a Short if its URL contains /shorts/ or its duration is 1–60s.
// Duration=0 (unknown) is never classified as a Short to avoid false positives.
func detectShorts(videoURL string, durationSec int) bool {
	if strings.Contains(videoURL, "/shorts/") {
		return true
	}
	return durationSec > 0 && durationSec <= 60
}

// selectShortsRubric returns shortsTemplate when non-empty, otherwise fallback.
func selectShortsRubric(shortsTemplate, fallback string) string {
	if shortsTemplate != "" {
		return shortsTemplate
	}
	return fallback
}

// detectSubtitleType returns "manual" when the yt-dlp JSON reports at least
// one manually uploaded English subtitle track, otherwise returns "auto".
func detectSubtitleType(raw ytRawMeta) string {
	for lang := range raw.Subtitles {
		if strings.HasPrefix(lang, "en") {
			return "manual"
		}
	}
	return "auto"
}

// srtTimingRE matches SRT timing lines (e.g. "00:00:01,000 --> 00:00:04,000")
// and sequence number lines (digits-only lines). Both are stripped from transcripts.
var (
	srtTimingRE   = regexp.MustCompile(`(?m)^\d{2}:\d{2}:\d{2}[,\.]\d{3}\s*-->\s*\d{2}:\d{2}:\d{2}[,\.]\d{3}$`)
	srtSequenceRE = regexp.MustCompile(`(?m)^\d+$`)
)

// srtTagRE strips HTML-style tags sometimes present in auto-generated subtitles
// (e.g. <c>, <00:00:01.000>, font tags).
var srtTagRE = regexp.MustCompile(`<[^>]+>`)

// stripSRT removes SRT timing markers, sequence numbers, and HTML tags from
// subtitle content, returning clean paragraph text.
func stripSRT(raw string) string {
	raw = srtTimingRE.ReplaceAllString(raw, "")
	raw = srtSequenceRE.ReplaceAllString(raw, "")
	raw = srtTagRE.ReplaceAllString(raw, "")

	// Collapse blank lines and trim.
	lines := strings.Split(raw, "\n")
	var kept []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// ytDeps carries the YouTube pipeline's execution seams.
//
// EPIC-258 M2 step 2: execYtdlp was a package-level var that tests swapped
// (20 sites across 7 files) while scoring goroutines read it at
// extractYTSubtitles and transcribeYouTubeAsync. The race detector reported
// it on every seed measured, writer pipeline_contract_test.go:630 against
// reader youtube.go:203.
//
// A nil *ytDeps is valid and resolves to production defaults, so call sites
// with nothing to inject may pass nil.
type ytDeps struct {
	// Ytdlp extracts subtitles for a video URL.
	// EPIC-090 M4: returns ytVideoMeta (title + id + duration + subtitle_type).
	Ytdlp func(ctx context.Context, ytdlpPath, videoURL string) (transcript string, meta ytVideoMeta, err error)
	// YtdlpAudio downloads the audio track for a video URL. nil selects the
	// production runYtdlpAudioDownload. EPIC-258 M2: was package var
	// execYtdlpAudio.
	YtdlpAudio func(ctx context.Context, ytdlpPath, videoURL string) (audioPath string, meta ytVideoMeta, err error)
	// NormalizeURL resolves redirect wrappers to the canonical YouTube URL.
	// nil selects the production normalizeYouTubeURL. EPIC-258 M2: was package
	// var execNormalizeURL.
	NormalizeURL func(ctx context.Context, rawURL string) (string, error)
	// Backend is the scoring backend for rubric scoring. nil uses the process
	// default (activeScoringBackend). EPIC-258 M2.
	Backend ScoringBackend
	// FfmpegConvert converts an audio file to 16kHz mono WAV. nil selects the
	// production ffmpeg invocation. EPIC-258 M2: was package var
	// execFfmpegConvert.
	FfmpegConvert func(ctx context.Context, inputPath, outputPath string) error
	// Whisper transcribes a WAV file. nil selects the production whisper-cli
	// invocation. EPIC-258 M2: was package var execWhisper.
	Whisper func(ctx context.Context, wavPath, modelPath string) (string, error)
	// TranscriptPush delivers the FCM transcript push. nil selects the
	// production queue-backed delivery. EPIC-258 M2: was package var
	// enqueueTranscriptPushFn.
	TranscriptPush func(q *Queue, profile, slug, verdict, url string) error

	// Tuning knobs. Zero values resolve to the package-level defaults, which
	// are written once at startup by triage config application and never
	// after. EPIC-258 M2: tests previously wrote the package vars directly
	// while scoring goroutines read them.

	// FallbackToAudio gates the audio-download fallback. nil = package default.
	FallbackToAudio *bool
	// SubtitleTimeoutSecs overrides the yt-dlp subtitle deadline when > 0.
	SubtitleTimeoutSecs int
	// SubtitleMaxRetries overrides the subtitle dead-letter retry limit. nil =
	// package default (pointer so tests can inject an explicit 0).
	SubtitleMaxRetries *int
	// AudioMaxRetries overrides the audio-fallback retry limit. nil = package
	// default (pointer so tests can inject an explicit 0).
	AudioMaxRetries *int
	// WhisperTimeoutSecs overrides the computed whisper deadline when > 0.
	WhisperTimeoutSecs int
	// SubtitleSem bounds concurrent yt-dlp subtitle invocations. nil = the
	// process-wide package semaphore (sharing it preserves the global limit).
	SubtitleSem chan struct{}
	// AudioSem serializes whisper invocations. nil = the process-wide package
	// semaphore.
	AudioSem chan struct{}
}

// resolve returns d with any nil field filled from production defaults.
// Accepts a nil receiver.
func (d *ytDeps) resolve() *ytDeps {
	out := ytDeps{}
	if d != nil {
		out = *d
	}
	if out.Ytdlp == nil {
		out.Ytdlp = runYtdlpExtract
	}
	if out.NormalizeURL == nil {
		normalizeClient := newNormalizeHTTPClient()
		out.NormalizeURL = func(ctx context.Context, rawURL string) (string, error) {
			return normalizeYouTubeURL(ctx, rawURL, normalizeClient)
		}
	}
	if out.YtdlpAudio == nil {
		out.YtdlpAudio = runYtdlpAudioDownload
	}
	if out.FfmpegConvert == nil {
		out.FfmpegConvert = runFfmpegConvert
	}
	if out.Whisper == nil {
		out.Whisper = runWhisperCLI
	}
	if out.TranscriptPush == nil {
		out.TranscriptPush = enqueueTranscriptPush
	}
	if out.FallbackToAudio == nil {
		v := ytFallbackToAudio
		out.FallbackToAudio = &v
	}
	if out.SubtitleTimeoutSecs <= 0 {
		out.SubtitleTimeoutSecs = ytSubtitleTimeoutSecs
	}
	if out.SubtitleMaxRetries == nil {
		v := ytSubtitleMaxRetries
		out.SubtitleMaxRetries = &v
	}
	if out.AudioMaxRetries == nil {
		v := ytAudioMaxRetries
		out.AudioMaxRetries = &v
	}
	if out.WhisperTimeoutSecs <= 0 {
		out.WhisperTimeoutSecs = ytWhisperTimeoutSecs
	}
	if out.SubtitleSem == nil {
		out.SubtitleSem = ytSubtitleSem
	}
	if out.AudioSem == nil {
		out.AudioSem = ytAudioSem
	}
	return &out
}

// extractYTSubtitles invokes execYtdlp for subtitle extraction, emits the
// appropriate event, and returns the outcome as a named event string.
//
// Return values:
//   - "yt_subtitles_ok"  — subtitles found; transcript is non-empty; err is nil
//   - "yt_no_subtitles"  — yt-dlp exited normally with no subtitle track; err is nil; caller triggers F2
//   - "yt_dlp_failed"    — yt-dlp error or timeout; err is non-nil; caller dead-letters the row
//
// The function acquires ytSubtitleSem before invoking execYtdlp and emits
// a structured event on the EventLogger for each outcome. EPIC-109 M2.
// EPIC-098 F3: Added serverConfig parameter for transcription gate access.
func extractYTSubtitles(ctx context.Context, ytPath, videoURL string, rowID int64, events *EventLogger, serverConfig *ServerConfig, deps *ytDeps) (subtitleEvent string, transcript string, meta ytVideoMeta, err error) {
	deps = deps.resolve()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(deps.SubtitleTimeoutSecs)*time.Second)
	defer cancel()

	select {
	case deps.SubtitleSem <- struct{}{}:
	case <-ctx.Done():
		if events != nil {
			_ = events.Emit("yt_dlp_failed", map[string]interface{}{
				"row_id": rowID, "url": videoURL, "step": "subtitle", "error_reason": "timeout",
			})
		}
		return "yt_dlp_failed", "", ytVideoMeta{}, ctx.Err()
	}
	defer func() { <-deps.SubtitleSem }()

	transcript, meta, err = deps.Ytdlp(ctx, ytPath, videoURL)
	if err == nil {
		if events != nil {
			_ = events.Emit("yt_subtitles_ok", map[string]interface{}{
				"row_id": rowID, "url": videoURL, "transcript_text": transcript,
			})
		}
		return "yt_subtitles_ok", transcript, meta, nil
	}

	errStr := err.Error()

	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		if events != nil {
			_ = events.Emit("yt_dlp_failed", map[string]interface{}{
				"row_id": rowID, "url": videoURL, "step": "subtitle", "error_reason": "timeout",
			})
		}
		return "yt_dlp_failed", "", meta, fmt.Errorf("yt_dlp_failed: timeout")
	}

	if errors.Is(err, errYTExtractFailed) {
		if events != nil {
			_ = events.Emit("yt_dlp_failed", map[string]interface{}{
				"row_id": rowID, "url": videoURL, "step": "subtitle", "error_reason": errStr,
			})
		}
		return "yt_dlp_failed", "", meta, err
	}

	if errors.Is(err, errYTNoSubtitles) || strings.Contains(errStr, "no subtitles") {
		if events != nil {
			_ = events.Emit("yt_no_subtitles", map[string]interface{}{"row_id": rowID, "url": videoURL})
		}
		return "yt_no_subtitles", "", meta, nil
	}

	if events != nil {
		_ = events.Emit("yt_dlp_failed", map[string]interface{}{
			"row_id": rowID, "url": videoURL, "step": "subtitle", "error_reason": errStr,
		})
	}
	return "yt_dlp_failed", "", meta, err
}

// runYtdlpExtract invokes yt-dlp to extract subtitles for the given YouTube
// URL. It returns the plain-text transcript and video metadata, or an error
// if extraction fails. Timeout is configurable via ytTimeoutSeconds (default 30s).
//
// Flags used:
//   - --skip-download       : do not download the video file
//   - --write-subs          : download manually-uploaded subtitles
//   - --write-auto-subs     : download auto-generated subtitles as fallback
//   - --sub-langs           : from ytSubtitleLangs (default "en.*,en")
//   - --convert-subs srt    : normalize to SRT format
//   - --no-playlist         : process single video only (never a playlist)
//   - --print-json          : dump JSON metadata to stdout after the run
//   - -o <template>         : write subtitle files to a temp dir
func runYtdlpExtract(ctx context.Context, ytdlpPath, videoURL string) (transcript string, meta ytVideoMeta, err error) {
	if ytdlpPath == "" {
		ytdlpPath = "yt-dlp"
	}

	// Verify the binary is reachable before spawning.
	if _, lookErr := exec.LookPath(ytdlpPath); lookErr != nil {
		return "", ytVideoMeta{}, fmt.Errorf("yt-dlp not found at %q: %w", ytdlpPath, lookErr)
	}

	tmpDir, tmpErr := os.MkdirTemp("", "linkari-yt-*")
	if tmpErr != nil {
		return "", ytVideoMeta{}, fmt.Errorf("create temp dir: %w", tmpErr)
	}
	defer os.RemoveAll(tmpDir)

	timeout := time.Duration(ytTimeoutSeconds) * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	langs := ytSubtitleLangs
	if langs == "" {
		langs = "en.*,en"
	}

	outTemplate := filepath.Join(tmpDir, "%(id)s.%(ext)s")
	cmd := exec.CommandContext(
		ctx, ytdlpPath,
		ytdlpArgs(
			"--skip-download",
			"--write-subs",
			"--write-auto-subs",
			"--sub-langs", langs,
			"--convert-subs", "srt",
			"--no-playlist",
			"--print-json",
			"-o", outTemplate,
			videoURL,
		)...,
	)

	jsonOut, runErr := cmd.Output()
	// runErr may be set even when subtitles were downloaded (yt-dlp exits
	// non-zero for partial failures), so we check for subtitle files first.

	// Parse metadata from JSON stdout (best-effort; tolerate empty).
	// EPIC-090 M4: parse ytRawMeta to detect Duration and SubtitleType.
	// EPIC-012 M6: extract ChannelID and detect Shorts after meta population.
	if len(jsonOut) > 0 {
		var raw ytRawMeta
		if jerr := json.Unmarshal(jsonOut, &raw); jerr == nil {
			meta.Title = raw.Title
			meta.ID = raw.ID
			meta.Duration = raw.Duration
			meta.ChannelID = raw.ChannelID
			meta.SubtitleType = detectSubtitleType(raw)
		}
	}
	if meta.SubtitleType == "" {
		meta.SubtitleType = "auto" // safe default
	}
	meta.IsShorts = detectShorts(videoURL, meta.Duration)

	// Find the .srt file written to tmpDir.
	entries, dirErr := os.ReadDir(tmpDir)
	if dirErr != nil {
		if runErr != nil {
			return "", meta, fmt.Errorf("%w: %s", errYTExtractFailed, ytdlpExitDetail(runErr))
		}
		return "", meta, fmt.Errorf("read temp dir: %w", dirErr)
	}

	var srtPath string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".srt") {
			srtPath = filepath.Join(tmpDir, e.Name())
			break
		}
	}

	if srtPath == "" {
		if runErr != nil {
			return "", meta, fmt.Errorf("%w: %s", errYTExtractFailed, ytdlpExitDetail(runErr))
		}
		return "", meta, fmt.Errorf("%w for %s", errYTNoSubtitles, videoURL)
	}

	rawSRT, readErr := os.ReadFile(srtPath)
	if readErr != nil {
		return "", meta, fmt.Errorf("read subtitle file: %w", readErr)
	}

	transcript = stripSRT(string(rawSRT))
	if transcript == "" {
		return "", meta, fmt.Errorf("yt-dlp: subtitle file was empty after stripping")
	}

	return transcript, meta, nil
}

// runYtdlpAudioDownload downloads the best-available audio track for a YouTube
// URL using yt-dlp and returns a path to the downloaded file along with basic
// video metadata. The caller is responsible for removing the returned file.
// Timeout is 3 minutes (audio downloads are slower than subtitle extraction).
//
// Flags used:
//   - --format bestaudio[ext=m4a]/bestaudio : prefer m4a; fall back to any audio
//   - --no-playlist                          : single video only
//   - -o <template>                          : output to temp dir
//   - -j                                     : dump JSON metadata to stdout
//
// EPIC-001 M3.
func runYtdlpAudioDownload(ctx context.Context, ytdlpPath, videoURL string) (audioPath string, meta ytVideoMeta, err error) {
	if ytdlpPath == "" {
		ytdlpPath = "yt-dlp"
	}
	if _, lookErr := exec.LookPath(ytdlpPath); lookErr != nil {
		return "", ytVideoMeta{}, fmt.Errorf("yt-dlp not found at %q: %w", ytdlpPath, lookErr)
	}

	tmpDir, tmpErr := os.MkdirTemp("", "linkari-ytaudio-*")
	if tmpErr != nil {
		return "", ytVideoMeta{}, fmt.Errorf("create temp dir: %w", tmpErr)
	}
	// NOTE: caller is responsible for removing the audio file, not the entire
	// dir. We remove tmpDir here only if we are returning an error (no file to
	// preserve). On success, tmpDir is left on disk; caller cleans it up via
	// defer os.RemoveAll(filepath.Dir(audioPath)).
	var success bool
	defer func() {
		if !success {
			os.RemoveAll(tmpDir)
		}
	}()

	// 3-minute timeout: audio downloads are slower than subtitle extraction.
	dlCtx, dlCancel := context.WithTimeout(ctx, 3*time.Minute)
	defer dlCancel()

	outTemplate := filepath.Join(tmpDir, "%(id)s.%(ext)s")
	cmd := exec.CommandContext(
		dlCtx, ytdlpPath,
		ytdlpArgs(
			"--format", "bestaudio[ext=m4a]/bestaudio",
			"--no-playlist",
			"--print-json",
			"-o", outTemplate,
			videoURL,
		)...,
	)

	jsonOut, runErr := cmd.Output()

	// Parse metadata from JSON stdout (best-effort).
	if len(jsonOut) > 0 {
		var raw ytRawMeta
		if jerr := json.Unmarshal(jsonOut, &raw); jerr == nil {
			meta.Title = raw.Title
			meta.ID = raw.ID
			meta.Duration = raw.Duration
		}
	}

	// Find the downloaded audio file.
	entries, dirErr := os.ReadDir(tmpDir)
	if dirErr != nil || len(entries) == 0 {
		if runErr != nil {
			return "", meta, fmt.Errorf("yt-dlp audio download failed: %s", ytdlpExitDetail(runErr))
		}
		return "", meta, fmt.Errorf("yt-dlp audio download: no file written to %s", tmpDir)
	}

	// Take the first (and only) file yt-dlp wrote.
	for _, e := range entries {
		if !e.IsDir() {
			audioPath = filepath.Join(tmpDir, e.Name())
			break
		}
	}
	if audioPath == "" {
		return "", meta, fmt.Errorf("yt-dlp audio download: no audio file in %s", tmpDir)
	}

	success = true
	return audioPath, meta, nil
}

// ytAudioFallback downloads the audio track for a YouTube video URL and
// transcribes it via ffmpeg + whisper. Used when yt-dlp subtitle extraction
// finds no subtitles (yt_no_subtitles). Returns the transcript string and
// video metadata on success, or an error if any step fails.
// EPIC-001 M3. whisperModel is passed through to execWhisper (empty = default).
// EPIC-005 M1: context.DeadlineExceeded from whisper is wrapped as yt_audio_timeout.
// EPIC-005 M2: emits yt_audio_fallback_complete / yt_audio_fallback_failed with step/duration fields.
func ytAudioFallback(ctx context.Context, ytPath, videoURL string, rowID int64, q *Queue, events *EventLogger, whisperModel string, deps *ytDeps) (string, ytVideoMeta, error) {
	deps = deps.resolve()
	start := time.Now()

	slog.Info(
		"yt_audio_fallback: start",
		"event_type", "yt_audio_fallback_start",
		"row_id", rowID,
		"url", videoURL,
	)

	if q != nil {
		q.SetProgress(rowID, "downloading_audio")
	}

	// Step 1: download audio via yt-dlp.
	audioPath, meta, dlErr := deps.YtdlpAudio(ctx, ytPath, videoURL)
	if dlErr != nil {
		slog.Warn(
			"yt_audio_fallback_failed",
			"event_type", "yt_audio_fallback_failed",
			"row_id", rowID,
			"step", "download",
			"error_reason", dlErr.Error(),
		)
		if events != nil {
			_ = events.Emit("yt_audio_fallback_failed", map[string]interface{}{
				"row_id":       rowID,
				"step":         "download",
				"error_reason": dlErr.Error(),
			})
		}
		return "", ytVideoMeta{}, fmt.Errorf("audio download: %w", dlErr)
	}
	// Remove the downloaded audio dir on exit (both success and failure).
	defer os.RemoveAll(filepath.Dir(audioPath))

	// Step 2: ffmpeg convert to wav (16kHz mono for whisper).
	if q != nil {
		q.SetProgress(rowID, "converting_audio")
	}
	wavPath := audioPath + ".wav"
	defer os.Remove(wavPath)

	ffmpegCtx, ffmpegCancel := context.WithTimeout(ctx, 60*time.Second)
	ffErr := deps.FfmpegConvert(ffmpegCtx, audioPath, wavPath)
	ffmpegCancel()
	if ffErr != nil {
		slog.Warn(
			"yt_audio_fallback_failed",
			"event_type", "yt_audio_fallback_failed",
			"row_id", rowID,
			"step", "ffmpeg",
			"error_reason", ffErr.Error(),
		)
		if events != nil {
			_ = events.Emit("yt_audio_fallback_failed", map[string]interface{}{
				"row_id":       rowID,
				"step":         "ffmpeg",
				"error_reason": ffErr.Error(),
			})
		}
		return "", meta, fmt.Errorf("ffmpeg: %w", ffErr)
	}

	// Step 3: whisper transcribe.
	if q != nil {
		q.SetProgress(rowID, progressTranscribingAudio)
	}
	// EPIC-108 M2: dynamic deadline — max(duration×2, 900s); configurable via [server.whisper].timeout_secs.
	deadlineSecs := whisperDeadlineSecs(meta.Duration, deps.WhisperTimeoutSecs)
	whisperCtx, whisperCancel := context.WithTimeout(ctx, time.Duration(deadlineSecs)*time.Second)
	transcript, whisperErr := deps.Whisper(whisperCtx, wavPath, whisperModel)
	whisperCancel()
	if whisperErr != nil {
		if errors.Is(whisperErr, context.DeadlineExceeded) {
			slog.Warn(
				"yt_audio_timeout",
				"event_type", "yt_audio_timeout",
				"row_id", rowID,
				"deadline_secs", deadlineSecs,
			)
			if events != nil {
				_ = events.Emit("yt_audio_timeout", map[string]interface{}{
					"row_id":        rowID,
					"deadline_secs": deadlineSecs,
				})
			}
			return "", meta, fmt.Errorf("yt_audio_timeout: %w", whisperErr)
		}
		slog.Warn(
			"yt_audio_fallback_failed",
			"event_type", "yt_audio_fallback_failed",
			"row_id", rowID,
			"step", "whisper",
			"error_reason", whisperErr.Error(),
		)
		if events != nil {
			_ = events.Emit("yt_audio_fallback_failed", map[string]interface{}{
				"row_id":       rowID,
				"step":         "whisper",
				"error_reason": whisperErr.Error(),
			})
		}
		return "", meta, fmt.Errorf("whisper: %w", whisperErr)
	}
	if strings.TrimSpace(transcript) == "" {
		slog.Warn(
			"yt_audio_fallback_failed",
			"event_type", "yt_audio_fallback_failed",
			"row_id", rowID,
			"step", "whisper",
			"error_reason", "empty_transcript",
		)
		if events != nil {
			_ = events.Emit("yt_audio_fallback_failed", map[string]interface{}{
				"row_id":       rowID,
				"step":         "whisper",
				"error_reason": "empty_transcript",
			})
		}
		return "", meta, fmt.Errorf("whisper: empty transcript")
	}

	elapsed := time.Since(start).Milliseconds()
	slog.Info(
		"yt_audio_fallback_complete",
		"event_type", "yt_audio_fallback_complete",
		"row_id", rowID,
		"duration_ms", elapsed,
		"subtitle_type", "audio",
	)
	if events != nil {
		_ = events.Emit("yt_audio_fallback_complete", map[string]interface{}{
			"row_id":        rowID,
			"duration_ms":   elapsed,
			"subtitle_type": "audio",
		})
	}

	return transcript, meta, nil
}

// handleYTRateLimited re-queues a row whose subtitle download hit HTTP 429, using
// the queue's retry_after scheduling (status=pending, error_reason=
// yt_dlp_rate_limited). After ytRateLimitMaxRetries re-queues the row is failed
// with yt_dlp_rate_limited_exhausted. Neither path touches yt_dlp_terminal_failed.
func handleYTRateLimited(q *Queue, events *EventLogger, req *ShareRequest, videoURL string, cause error) {
	rowID := req.QueueRowID
	if q == nil {
		return
	}
	retryCount := 0
	if row, err := q.GetByID(rowID); err == nil && row != nil {
		retryCount = row.RetryCount
	}
	if retryCount < ytRateLimitMaxRetries {
		attempt := retryCount + 1
		delay := ytRateLimitBackoff(attempt)
		if err := q.EnqueueRateLimitedRetry(rowID, attempt, delay); err == nil {
			slog.Warn(
				errReasonYTRateLimited,
				"event_type", errReasonYTRateLimited,
				"row_id", rowID,
				"attempt", attempt,
				"max_attempts", ytRateLimitMaxRetries,
				"retry_in_secs", int(delay.Seconds()),
			)
			if events != nil {
				_ = events.Emit(errReasonYTRateLimited, map[string]interface{}{
					"row_id": rowID, "url": videoURL, "attempt": attempt,
					"retry_in_secs": int(delay.Seconds()),
				})
			}
			return
		}
	}
	slog.Warn(
		errReasonYTRateLimitedExhausted,
		"event_type", errReasonYTRateLimitedExhausted,
		"row_id", rowID,
		"error", cause,
	)
	if events != nil {
		_ = events.Emit(errReasonYTRateLimitedExhausted, map[string]interface{}{
			"row_id": rowID, "url": videoURL, "attempts": retryCount,
		})
	}
	q.MarkFailedWithReason(rowID, errReasonYTRateLimitedExhausted)
	enqueuePrefilterPush(q, req, errReasonYTRateLimitedExhausted)
}

// scoreYouTubeAsync runs the full YouTube transcription + scoring pipeline in a
// goroutine. It mirrors processVoiceNoteAsync but uses yt-dlp for extraction
// instead of ffmpeg/whisper. EPIC-009 M4. EPIC-090 M3/M4/M5.
//
// Pipeline:
//  1. yt-dlp extract → transcript + ytVideoMeta
//  2. SetText on queue row
//  3. saveTranscriptFile (source="youtube", extended frontmatter)
//  4. Evaluate via HaikuJSONEvaluator
//  5. UpdateScore → status=scored
//  6. EnqueueDigestIfDue → FCM push (content_type="youtube" for M5 title template)
func scoreYouTubeAsync(req ShareRequest, q *Queue, ytPath string, events *EventLogger, whisperModel string, serverConfig *ServerConfig, deps *ytDeps) {
	deps = deps.resolve()
	outerTimeout := 120 * time.Second
	if *deps.FallbackToAudio {
		outerTimeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), outerTimeout)
	defer cancel()

	rowID := req.QueueRowID
	videoURL := req.URL
	profile := req.Profile

	slog.Info(
		"score_youtube: start",
		"event_type", "score_youtube_start",
		"row_id", rowID,
		"url", videoURL,
		"profile", profile,
	)

	if q != nil {
		q.SetProgress(rowID, "extracting")
	}

	// Step 1: normalize URL (resolve redirect wrappers to canonical YouTube form).
	// EPIC-006 M3: inserted before execYtdlp so yt-dlp always receives a canonical URL.
	if normalized, normErr := deps.NormalizeURL(ctx, videoURL); normErr == nil {
		videoURL = normalized
	}

	// Step 2: yt-dlp subtitle extraction with dead-letter retry (EPIC-109 M3).
	var transcript string
	var meta ytVideoMeta
	var subtitleEvent string
	for attempt := 1; attempt <= *deps.SubtitleMaxRetries+1; attempt++ {
		var subErr error
		subtitleEvent, transcript, meta, subErr = extractYTSubtitles(ctx, ytPath, videoURL, rowID, events, serverConfig, deps)
		if subtitleEvent == "yt_subtitles_ok" || subtitleEvent == "yt_no_subtitles" {
			if q != nil {
				q.ClearRateLimitRetries(rowID)
			}
		}
		if subtitleEvent == "yt_subtitles_ok" {
			goto subtitleReady
		}
		if subtitleEvent == "yt_no_subtitles" {
			break
		}
		// yt_dlp_failed — extractYTSubtitles already emitted the event.
		// HTTP 429 is transient: hand the row back to the replay loop with a long
		// backoff instead of burning the fast-retry budget (which would only
		// deepen the rate limit) or terminal-failing.
		if isYTRateLimited(subErr) {
			handleYTRateLimited(q, events, &req, videoURL, subErr)
			return
		}
		if attempt > *deps.SubtitleMaxRetries {
			slog.Warn(
				"yt_dlp_terminal_failed",
				"event_type", "yt_dlp_terminal_failed",
				"row_id", rowID,
				"total_attempts", attempt,
			)
			if events != nil {
				_ = events.Emit("yt_dlp_terminal_failed", map[string]interface{}{
					"row_id": rowID, "url": videoURL, "total_attempts": attempt,
				})
			}
			if q != nil {
				q.MarkFailedWithReason(rowID, "yt_dlp_terminal_failed")
				enqueuePrefilterPush(q, &req, "yt_dlp_terminal_failed")
			}
			return
		}
	}
	// yt_no_subtitles: audio fallback or fail.
	if subtitleEvent == "yt_no_subtitles" {
		slog.Warn(
			"score_youtube: extraction failed",
			"event_type", "yt_transcript_failed",
			"row_id", rowID,
			"url", videoURL,
			"verdict", "yt_no_subtitles",
		)
		if events != nil {
			_ = events.Emit("yt_transcript_failed", map[string]interface{}{
				"row_id":  rowID,
				"url":     videoURL,
				"verdict": "yt_no_subtitles",
			})
		}
		if *deps.FallbackToAudio {
			// EPIC-098 M5: transcription gate — skip Whisper if config disables it for this source.
			if q != nil && serverConfig != nil {
				source := q.SourceForQueueRow(rowID)
				if (source == "yt_monitored" && !serverConfig.YouTube.TranscribeSubscriptions) ||
					(source == "yt_watch_later" && !serverConfig.YouTube.TranscribeWatchLater) {
					slog.Debug(
						"yt_transcription_skipped_by_config",
						"event_type", "yt_transcription_skipped_by_config",
						"row_id", rowID,
						"source", source,
					)
					if events != nil {
						_ = events.Emit("yt_transcription_skipped_by_config", map[string]interface{}{
							"row_id": rowID,
							"source": source,
						})
					}
					q.MarkFailedWithReason(rowID, "yt_no_subtitles_transcription_disabled")
					return
				}
			}

			// EPIC-108 M1: acquire semaphore before spawning whisper-cli.
			select {
			case deps.AudioSem <- struct{}{}:
				// acquired immediately
			default:
				if events != nil {
					_ = events.Emit("yt_audio_queued_pending_semaphore", map[string]interface{}{"row_id": rowID})
				}
				slog.Info(
					"yt_audio_fallback: waiting for semaphore",
					"event_type", "yt_audio_queued_pending_semaphore",
					"row_id", rowID,
				)
				select {
				case deps.AudioSem <- struct{}{}:
				case <-ctx.Done():
					return
				}
			}
			var audioErr error
			transcript, meta, audioErr = ytAudioFallback(ctx, ytPath, videoURL, rowID, q, events, whisperModel, deps)
			<-deps.AudioSem
			if audioErr == nil {
				meta.SubtitleType = "audio"
				goto subtitleReady
			}
			audioVerdict := "yt_no_subtitles"
			if strings.HasPrefix(audioErr.Error(), "yt_audio_timeout") {
				audioVerdict = "yt_audio_timeout"
			}
			slog.Warn(
				"score_youtube: audio fallback also failed",
				"event_type", "score_youtube_fallback_failed",
				"row_id", rowID,
				"url", videoURL,
				"verdict", audioVerdict,
				"error", audioErr,
			)
			// EPIC-108 M3: dead-letter requeue with exponential backoff.
			if q != nil {
				if row, gErr := q.GetByID(rowID); gErr == nil && row != nil && row.RetryCount < *deps.AudioMaxRetries {
					nextAttempt := row.RetryCount + 1
					if rErr := q.EnqueueAudioRetry(rowID, nextAttempt); rErr == nil {
						slog.Info(
							"yt_audio_retry_enqueued",
							"event_type", "yt_audio_retry_enqueued",
							"row_id", rowID,
							"attempt", nextAttempt,
						)
						if events != nil {
							_ = events.Emit("yt_audio_retry_enqueued", map[string]interface{}{
								"row_id":  rowID,
								"attempt": nextAttempt,
							})
						}
						return
					}
				}
				q.MarkFailedWithReason(rowID, "yt_audio_terminal_failed")
				slog.Warn(
					"yt_audio_terminal_failed",
					"event_type", "yt_audio_terminal_failed",
					"row_id", rowID,
				)
				if events != nil {
					_ = events.Emit("yt_audio_terminal_failed", map[string]interface{}{"row_id": rowID})
				}
				enqueuePrefilterPush(q, &req, "yt_audio_terminal_failed")
			}
			return
		}
		if q != nil {
			q.MarkFailedWithReason(rowID, "yt_no_subtitles")
			enqueuePrefilterPush(q, &req, "yt_no_subtitles")
		}
		return
	}
subtitleReady:

	slog.Info(
		"score_youtube: extracted",
		"event_type", "yt_transcript_extracted",
		"row_id", rowID,
		"url", videoURL,
		"title", meta.Title,
		"video_id", meta.ID,
		"duration", meta.Duration,
		"subtitle_type", meta.SubtitleType,
		"transcript_len", len(transcript),
	)
	if events != nil {
		_ = events.Emit("yt_transcript_extracted", map[string]interface{}{
			"row_id":         rowID,
			"url":            videoURL,
			"title":          meta.Title,
			"video_id":       meta.ID,
			"duration":       meta.Duration,
			"subtitle_type":  meta.SubtitleType,
			"transcript_len": len(transcript),
		})
	}

	// Step 3a: persist Shorts detection. EPIC-012 M8/M11.
	if q != nil && rowID > 0 {
		if err := q.SetIsShorts(rowID, meta.IsShorts); err != nil {
			slog.Warn("score_youtube: SetIsShorts failed", "row_id", rowID, "error", err)
		}
	}
	if meta.IsShorts {
		detectionMethod := "duration"
		if strings.Contains(videoURL, "/shorts/") {
			detectionMethod = "url_pattern"
		}
		slog.Info(
			"score_youtube: shorts detected",
			"event_type", "shorts_detected",
			"row_id", rowID,
			"url", videoURL,
			"detection_method", detectionMethod,
		)
	}

	// Step 3b: backfill queue text.
	if q != nil {
		if err := q.SetText(rowID, transcript); err != nil {
			slog.Warn("score_youtube: SetText failed", "row_id", rowID, "error", err)
		}
	}

	// Step 4: save transcript file. EPIC-090 M4: pass video_id, duration, subtitle_type.
	txPath, err := saveTranscriptFile(resolveTranscriptsDir(serverConfig), rowID, profile, "", transcript, "youtube", videoURL, meta.Title, meta.ID, meta.Duration, meta.SubtitleType)
	if err != nil {
		slog.Warn("score_youtube: save transcript failed", "row_id", rowID, "error", err)
		// Non-fatal — continue to scoring.
	} else {
		slog.Info(
			"score_youtube: transcript saved",
			"event_type", "score_youtube_transcript_saved",
			"row_id", rowID,
			"path", txPath,
		)
	}

	// Step 5: rubric scoring.
	if q != nil {
		q.SetProgress(rowID, "scoring")
	}
	eval := HaikuJSONEvaluator{Backend: deps.resolve().Backend}
	_, sysPrompt, tmplErr := loadProfileTemplateForModeJSON(profile, "url")
	var ytScore int
	var ytVerdict, ytTags string
	var rubricSource string
	if tmplErr == nil {
		// EPIC-012 M8: Shorts rubric substitution.
		if meta.IsShorts {
			if req.ShortsRubricTemplate != "" {
				sysPrompt = req.ShortsRubricTemplate
				rubricSource = "shorts_template"
			} else {
				rubricSource = "default"
				slog.Info(
					"score_youtube: shorts rubric missing",
					"event_type", "shorts_rubric_missing",
					"row_id", rowID,
					"profile", profile,
				)
			}
		} else {
			rubricSource = "default"
		}
		rubricCtx, rubricCancel := context.WithTimeout(ctx, 60*time.Second)
		sc, evalErr := eval.Evaluate(rubricCtx, transcript, sysPrompt)
		rubricCancel()
		if evalErr != nil {
			slog.Warn("score_youtube: eval failed", "row_id", rowID, "error", evalErr)
			ytVerdict = "eval_failed"
		} else {
			ytScore = sc.Score
			ytVerdict = sc.Verdict
			ytTags = sc.Tags
		}
	} else {
		slog.Warn("score_youtube: template load failed", "row_id", rowID, "profile", profile, "error", tmplErr)
		ytVerdict = "template_missing"
	}

	// Step 6: persist score.
	if q == nil {
		return
	}
	if ytVerdict == "eval_failed" || ytVerdict == "template_missing" {
		_ = q.UpdateFailedVerdict(rowID, ytVerdict)
		_ = q.MarkFailedWithReason(rowID, ytVerdict)
		slog.Warn(
			"score_youtube: eval failed, row marked failed",
			"event_type", "score_youtube_eval_failed",
			"row_id", rowID,
			"verdict", ytVerdict,
		)
		return
	}
	slug := fmt.Sprintf("yt-%d", rowID)
	if _, err := q.ScoreByID(rowID, ytScore, ytTags, ytVerdict, slug, "", ""); err != nil {
		slog.Warn("score_youtube: ScoreByID failed", "row_id", rowID, "error", err)
		return
	}

	// Step 7: FCM push. EPIC-090 M5: tag content_type="youtube" so sendOutboxFCM
	// can render a YouTube-specific notification title.
	// EPIC-012 M8: use "youtube_shorts" for Shorts so FCM title reads "Short: ...".
	resolvePushConfigOnce(q)
	result, pushErr := q.EnqueueDigestIfDue(context.Background(), profile, ytScore, slug, ytVerdict, videoURL)
	if pushErr != nil {
		slog.Warn("score_youtube: EnqueueDigestIfDue failed", "row_id", rowID, "error", pushErr)
	} else if !result.Enqueued {
		slog.Info("score_youtube: push skipped", "event_type", "score_youtube_push_skipped",
			"row_id", rowID, "reason", result.Reason,
			"seconds_until_allowed", result.SecondsUntilAllowed)
	} else if result.ID > 0 {
		contentType := "youtube"
		if meta.IsShorts {
			contentType = "youtube_shorts"
		}
		_ = q.SetPushContentType(result.ID, contentType)
	}

	// EPIC-012 M11: Shorts scoring complete log.
	if meta.IsShorts {
		slog.Info(
			"score_youtube: shorts scoring complete",
			"event_type", "shorts_scoring_complete",
			"row_id", rowID,
			"rubric_source", rubricSource,
			"score", ytScore,
		)
	}

	slog.Info(
		"score_youtube: complete",
		"event_type", "score_youtube_complete",
		"row_id", rowID,
		"score", ytScore,
		"verdict", ytVerdict,
		"profile", profile,
	)
}

// transcribeYouTubeAsync is the transcript-only pipeline for vnote_auto YouTube
// URL shares. Unlike scoreYouTubeAsync, it does NOT score the content — it
// extracts the transcript, saves it to docs/transcripts/, and sends an FCM
// notification immediately via EnqueueTranscriptPush (bypasses min-score floor
// and throttle). EPIC-090 M2.
//
// Pipeline:
//  1. yt-dlp extract → transcript + ytVideoMeta
//  2. saveTranscriptFile (source="youtube", extended frontmatter)
//  3. EnqueueTranscriptPush → FCM push with content_type="youtube_transcript"
func transcribeYouTubeAsync(req ShareRequest, q *Queue, ytPath string, events *EventLogger, whisperModel string, serverConfig *ServerConfig, deps *ytDeps) {
	deps = deps.resolve()
	outerTimeout := 120 * time.Second
	if *deps.FallbackToAudio {
		outerTimeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), outerTimeout)
	defer cancel()

	rowID := req.QueueRowID
	videoURL := req.URL
	profile := req.Profile

	slog.Info(
		"transcribe_youtube: start",
		"event_type", "transcribe_youtube_start",
		"row_id", rowID,
		"url", videoURL,
		"profile", profile,
	)

	if q != nil {
		q.SetProgress(rowID, "extracting")
	}

	// Step 1: normalize URL (resolve redirect wrappers to canonical YouTube form).
	// EPIC-006 M3: inserted before execYtdlp so yt-dlp always receives a canonical URL.
	if normalized, normErr := deps.NormalizeURL(ctx, videoURL); normErr == nil {
		videoURL = normalized
	}

	// Step 2: yt-dlp extraction.
	transcript, meta, err := deps.Ytdlp(ctx, ytPath, videoURL)
	if err != nil {
		errStr := err.Error()
		var verdict string
		switch {
		case strings.Contains(errStr, "not found"):
			verdict = "yt_dlp_unavailable"
		case strings.Contains(errStr, "no subtitles"):
			verdict = "yt_no_subtitles"
		default:
			verdict = "yt_extraction_failed"
		}
		slog.Warn(
			"transcribe_youtube: extraction failed",
			"event_type", "yt_transcript_failed",
			"row_id", rowID,
			"url", videoURL,
			"verdict", verdict,
			"error", err,
		)
		if events != nil {
			_ = events.Emit("yt_transcript_failed", map[string]interface{}{
				"row_id":  rowID,
				"url":     videoURL,
				"verdict": verdict,
				"error":   errStr,
			})
		}
		// EPIC-001 M3: same audio fallback gate as scoreYouTubeAsync.
		if verdict == "yt_no_subtitles" && *deps.FallbackToAudio {
			// EPIC-108 M1: acquire semaphore before spawning whisper-cli.
			select {
			case deps.AudioSem <- struct{}{}:
				// acquired immediately
			default:
				if events != nil {
					_ = events.Emit("yt_audio_queued_pending_semaphore", map[string]interface{}{"row_id": rowID})
				}
				slog.Info(
					"yt_audio_fallback: waiting for semaphore",
					"event_type", "yt_audio_queued_pending_semaphore",
					"row_id", rowID,
				)
				select {
				case deps.AudioSem <- struct{}{}:
				case <-ctx.Done():
					return
				}
			}
			transcript, meta, err = ytAudioFallback(ctx, ytPath, videoURL, rowID, q, events, whisperModel, deps)
			<-deps.AudioSem
			if err == nil {
				meta.SubtitleType = "audio"
				goto txSubtitleReady
			}
			// EPIC-005 M1: surface yt_audio_timeout specifically.
			if strings.HasPrefix(err.Error(), "yt_audio_timeout") {
				verdict = "yt_audio_timeout"
			}
			slog.Warn(
				"transcribe_youtube: audio fallback also failed",
				"event_type", "transcribe_youtube_fallback_failed",
				"row_id", rowID,
				"url", videoURL,
				"verdict", verdict,
				"error", err,
			)
			// EPIC-108 M3: dead-letter requeue with exponential backoff.
			if q != nil {
				if row, gErr := q.GetByID(rowID); gErr == nil && row != nil && row.RetryCount < *deps.AudioMaxRetries {
					nextAttempt := row.RetryCount + 1
					if rErr := q.EnqueueAudioRetry(rowID, nextAttempt); rErr == nil {
						slog.Info(
							"yt_audio_retry_enqueued",
							"event_type", "yt_audio_retry_enqueued",
							"row_id", rowID,
							"attempt", nextAttempt,
						)
						if events != nil {
							_ = events.Emit("yt_audio_retry_enqueued", map[string]interface{}{
								"row_id":  rowID,
								"attempt": nextAttempt,
							})
						}
						return
					}
				}
				q.MarkFailedWithReason(rowID, "yt_audio_terminal_failed")
				slog.Warn(
					"yt_audio_terminal_failed",
					"event_type", "yt_audio_terminal_failed",
					"row_id", rowID,
				)
				if events != nil {
					_ = events.Emit("yt_audio_terminal_failed", map[string]interface{}{"row_id": rowID})
				}
				enqueuePrefilterPush(q, &req, "yt_audio_terminal_failed")
			}
			return
		}
		if q != nil {
			q.MarkFailedWithReason(rowID, verdict)
			enqueuePrefilterPush(q, &req, verdict)
		}
		return
	}
txSubtitleReady:

	slog.Info(
		"transcribe_youtube: extracted",
		"event_type", "yt_transcript_extracted",
		"row_id", rowID,
		"url", videoURL,
		"title", meta.Title,
		"video_id", meta.ID,
		"duration", meta.Duration,
		"subtitle_type", meta.SubtitleType,
		"transcript_len", len(transcript),
	)
	if events != nil {
		_ = events.Emit("yt_transcript_extracted", map[string]interface{}{
			"row_id":         rowID,
			"url":            videoURL,
			"title":          meta.Title,
			"video_id":       meta.ID,
			"duration":       meta.Duration,
			"subtitle_type":  meta.SubtitleType,
			"transcript_len": len(transcript),
		})
	}

	// M2: F3 contract — reject empty transcripts before any delivery attempt.
	// FDD §5: "F3 reads transcript_text only after a *_ok event; never processes
	// a partial/empty transcript." EPIC-110 M2.
	if strings.TrimSpace(transcript) == "" {
		slog.Warn(
			"transcribe_youtube: empty transcript — guard triggered",
			"event_type", "yt_transcript_empty_guard",
			"row_id", rowID,
		)
		if events != nil {
			_ = events.Emit("yt_transcript_empty_guard", map[string]interface{}{"row_id": rowID})
		}
		if q != nil {
			q.MarkFailedWithReason(rowID, "yt_transcript_empty")
		}
		return
	}

	// Step 3: save transcript file.
	txPath, err := saveTranscriptFile(resolveTranscriptsDir(serverConfig), rowID, profile, "", transcript, "youtube", videoURL, meta.Title, meta.ID, meta.Duration, meta.SubtitleType)
	if err != nil {
		slog.Warn("transcribe_youtube: save transcript failed", "row_id", rowID, "error", err)
		// Non-fatal — still send FCM so the user knows the transcript is done.
	} else {
		slog.Info(
			"transcribe_youtube: transcript saved",
			"event_type", "transcribe_youtube_transcript_saved",
			"row_id", rowID,
			"path", txPath,
		)
	}

	// Step 4: FCM push via deps.TranscriptPush — bypasses min-score floor
	// and throttle. Emits yt_transcript_delivered on success, fcm_push_failed
	// on error (non-fatal — vnote is stored). EPIC-110 M3.
	if q != nil {
		slug := fmt.Sprintf("yt-tx-%d", rowID)
		verdict := "transcribed"
		if meta.Title != "" {
			verdict = meta.Title
		}
		if pushErr := deps.TranscriptPush(q, profile, slug, verdict, videoURL); pushErr != nil {
			slog.Warn(
				"transcribe_youtube: EnqueueTranscriptPush failed",
				"event_type", "fcm_push_failed",
				"row_id", rowID,
				"error", pushErr,
			)
			if events != nil {
				_ = events.Emit("fcm_push_failed", map[string]interface{}{
					"row_id": rowID,
					"url":    videoURL,
					"error":  pushErr.Error(),
				})
			}
		} else {
			if events != nil {
				_ = events.Emit("yt_transcript_delivered", map[string]interface{}{
					"row_id": rowID,
					"url":    videoURL,
					"title":  meta.Title,
				})
			}
		}
	}

	slog.Info(
		"transcribe_youtube: complete",
		"event_type", "transcribe_youtube_complete",
		"row_id", rowID,
		"profile", profile,
	)
}
