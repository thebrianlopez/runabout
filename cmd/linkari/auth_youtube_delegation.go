package main

// EPIC-184: YouTube Account Delegation — POST /auth/youtube serverAuthCode exchange.
// Receives a one-time serverAuthCode from the Android client, exchanges it for a
// refresh_token via server-to-server POST to Google's token endpoint, and stores
// the credential in youtube_oauth_slots keyed by the authenticated user_id.
//
// An Android serverAuthCode is minted by the native Google Sign-In flow, which
// uses no browser redirect. The token exchange must therefore send an EMPTY
// redirect_uri: Google rejects "postmessage" (the JavaScript/Web SDK sentinel)
// for native codes with `400 redirect_uri_mismatch`. Observed live 2026-12-04
// against the linkari k3s deployment.
//
// The GCP OAuth client must be type "Android" (matched by package name + SHA-1
// at runtime); the web-application client is used only for the server-side
// token exchange.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// serverAuthCodeExchanger is the injectable interface for Google OAuth token exchange.
// The real implementation calls oauth2.googleapis.com/token.
// The test implementation returns controlled responses without network calls.
type serverAuthCodeExchanger interface {
	Exchange(ctx context.Context, code, clientID, clientSecret string) (refreshToken string, expiresAt int64, err error)
}

// googleAuthCodeExchanger is the production implementation of serverAuthCodeExchanger.
type googleAuthCodeExchanger struct{}

// tokenExchangeForm builds the form body for the authorization_code exchange.
// Kept as a pure function so the redirect_uri contract (empty for native codes)
// is unit-testable without a network round trip.
func tokenExchangeForm(code, clientID, clientSecret string) url.Values {
	return url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		// Empty, not "postmessage": the code came from the native Android SDK,
		// which performs no browser redirect. Any non-empty value that is not a
		// registered redirect URI returns 400 redirect_uri_mismatch.
		"redirect_uri": {""},
	}
}

func (g *googleAuthCodeExchanger) Exchange(ctx context.Context, code, clientID, clientSecret string) (string, int64, error) {
	vals := tokenExchangeForm(code, clientID, clientSecret)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://oauth2.googleapis.com/token",
		strings.NewReader(vals.Encode()))
	if err != nil {
		return "", 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("token exchange request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("google token endpoint %d: %s", resp.StatusCode, string(body))
	}

	var tok struct {
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return "", 0, fmt.Errorf("parse token response: %w", err)
	}
	if tok.RefreshToken == "" {
		// Google issues a refresh_token only on the first authorization for a
		// given user+client. A repeat consent returns 200 with no refresh_token:
		// the existing slot is still valid, so this is not an error. Reported as
		// a sentinel so the handler can return already_authorized (EPIC-184).
		return "", 0, errNoRefreshToken
	}

	expiresAt := time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
	return tok.RefreshToken, expiresAt, nil
}

// errNoRefreshToken marks a token exchange that succeeded but returned no
// refresh_token because Google already issued one for this user+client.
var errNoRefreshToken = errors.New("token exchange returned no refresh_token")

// tokenExchangeFailure is the classified outcome of a failed token exchange.
// F-A (EPIC-278): Google errors are mapped to machine-readable classes so
// the Android client can act on them instead of parsing a raw 502 body.
type tokenExchangeFailure struct {
	status     int
	errorClass string
	retryable  bool
	detail     string
}

// classifyTokenExchangeError maps an exchanger error to a failure class.
// Errors from googleAuthCodeExchanger carry "google token endpoint <status>:
// <body>"; transport errors carry no status prefix and default to 502.
func classifyTokenExchangeError(err error) tokenExchangeFailure {
	unmapped := tokenExchangeFailure{
		status:     http.StatusBadGateway,
		errorClass: "token_exchange_failed",
		retryable:  true,
		detail:     err.Error(),
	}
	msg := err.Error()
	brace := strings.IndexByte(msg, '{')
	if !strings.HasPrefix(msg, "google token endpoint 4") || brace < 0 {
		return unmapped
	}
	var body struct {
		GoogleError      string `json:"error"`
		ErrorSubtype     string `json:"error_subtype"`
		ErrorDescription string `json:"error_description"`
	}
	if jerr := json.Unmarshal([]byte(msg[brace:]), &body); jerr != nil {
		return unmapped
	}
	base := tokenExchangeFailure{
		status:     http.StatusBadRequest,
		errorClass: "invalid_grant",
		retryable:  false,
		detail:     body.ErrorDescription,
	}
	switch body.GoogleError {
	case "invalid_grant":
		if body.ErrorSubtype == "rapt_required" || strings.Contains(body.ErrorDescription, "rapt_required") {
			base.status = http.StatusConflict
			base.errorClass = "reauth_required"
		}
		return base
	case "access_not_configured":
		base.status = http.StatusForbidden
		base.errorClass = "org_policy_blocked"
		return base
	default:
		return unmapped
	}
}

// youTubeAuthRequest is the JSON body for POST /auth/youtube.
type youTubeAuthRequest struct {
	ServerAuthCode string `json:"server_auth_code"`
	Slot           string `json:"slot"`
}

// handleYouTubeAuth exchanges a serverAuthCode for a refresh token and stores it
// in youtube_oauth_slots for the authenticated user. EPIC-184 F1.
func (s *Server) handleYouTubeAuth(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	// Require session token auth — resolves user_id from the sessions table.
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	bearer := strings.TrimPrefix(auth, "Bearer ")
	userID, ok := s.checkSessionAuth(bearer)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}

	// Decode request body.
	var req youTubeAuthRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		slog.WarnContext(ctx, "youtube delegation request body undecodable",
			"event_type", "youtube_delegation_request",
			"stage", "decode_body_failed", "user_id", userID, "error_class", "bad_request")
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.ServerAuthCode == "" {
		slog.WarnContext(ctx, "youtube delegation request missing server auth code",
			"event_type", "youtube_delegation_request",
			"stage", "missing_code", "user_id", userID, "error_class", "bad_request")
		writeError(w, http.StatusBadRequest, "missing_server_auth_code")
		return
	}
	slot := req.Slot
	if slot == "" {
		slot = "personal"
	}
	slog.InfoContext(ctx, "youtube delegation request received",
		"event_type", "youtube_delegation_request",
		"stage", "received", "user_id", userID, "slot", slot,
		"code_len", len(req.ServerAuthCode))

	// Exchange serverAuthCode → refresh_token (server-to-server, no browser redirect).
	exchanger := s.authCodeExchanger
	if exchanger == nil {
		exchanger = &googleAuthCodeExchanger{}
	}
	refreshToken, expiresAt, err := exchanger.Exchange(ctx, req.ServerAuthCode, s.googleClientID, s.googleClientSecret)
	if err != nil {
		// Retry tap after a successful earlier authorization: Google returns 200
		// with no refresh_token, and the stored slot is still valid. Return 200
		// already_authorized instead of surfacing a failure to the client.
		if errors.Is(err, errNoRefreshToken) {
			if existingToken, _, tokErr := s.queue.GetYouTubeSlotToken(userID, slot); tokErr == nil && existingToken != "" {
				slog.InfoContext(ctx, "youtube_delegation_already_authorized",
					"slot", slot, "user_id", userID)
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]string{
					"slot":   slot,
					"status": "already_authorized",
				})
				return
			}
		}
		// stage=exchange_failed is the Google side failing; the auth code was
		// delivered and non-empty, so client consent succeeded. F-A: classify
		// the Google error so clients can act on error_class + retryable.
		failure := classifyTokenExchangeError(err)
		slog.ErrorContext(ctx, "youtube_delegation_exchange_failed",
			"slot", slot, "user_id", userID,
			"error_class", failure.errorClass, "http_status", failure.status,
			"detail", failure.detail)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(failure.status)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error":       "token_exchange_failed",
			"error_class": failure.errorClass,
			"retryable":   failure.retryable,
			"detail":      failure.detail,
		})
		return
	}
	slog.InfoContext(ctx, "youtube delegation auth code exchanged",
		"event_type", "youtube_delegation_request",
		"stage", "exchanged", "user_id", userID, "slot", slot,
		"expires_at", expiresAt, "refresh_token_len", len(refreshToken))

	// Store in youtube_oauth_slots with source="android".
	existing, _, _ := s.queue.GetYouTubeSlotToken(userID, slot)
	if err := s.queue.SetYouTubeSlotTokenWithSource(userID, slot, refreshToken, expiresAt, "android"); err != nil {
		slog.ErrorContext(ctx, "youtube_delegation_store_failed",
			"slot", slot, "user_id", userID, "err", err)
		writeError(w, http.StatusInternalServerError, "store_failed")
		return
	}

	if existing != "" {
		slog.InfoContext(ctx, "youtube_delegation_overwrite", "slot", slot, "user_id", userID)
	} else {
		slog.InfoContext(ctx, "youtube_delegation_stored", "slot", slot, "user_id", userID, "source", "android")
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"slot":   slot,
		"status": "stored",
	})
	slog.InfoContext(ctx, "youtube delegation complete",
		"event_type", "youtube_delegation_request",
		"stage", "completed", "user_id", userID, "slot", slot,
		"had_previous_token", existing != "")
}
