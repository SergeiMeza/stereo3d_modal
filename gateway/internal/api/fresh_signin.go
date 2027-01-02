package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"spatial-ai-labs/stereo3d-gateway/internal/httpx"
)

// FreshSignInWindow: sensitive operations need a sign-in this recent
// (owner 2026-11-06: "Sensitive operations require fresh sign ins"). The
// age is the verified ID token's auth_time: refreshing keeps it (Firebase
// carries the original sign-in time), and a China-mode session's tokens
// come from a custom-token sign-in at the gateway, so they carry its time.
const FreshSignInWindow = 5 * time.Minute

// errReauthRequired is 401 reauth_required {max_age_s, method:
// "firebase"}: sign in again (any method), then retry within max_age_s.
func errReauthRequired(message string) *httpx.APIError {
	e := httpx.Err(http.StatusUnauthorized, "reauth_required", message)
	e.Details = map[string]any{"max_age_s": int(FreshSignInWindow.Seconds()), "method": "firebase"}
	return e
}

// requireFreshSignIn: nil when user signed in within FreshSignInWindow; a
// missing auth_time counts as stale.
func requireFreshSignIn(user *AuthedUser) *httpx.APIError {
	if user == nil || user.AuthTime.IsZero() || time.Since(user.AuthTime) > FreshSignInWindow {
		return errReauthRequired("For your security, sign in again to do this.")
	}
	return nil
}

// Fresh wraps a signed-in route with requireFreshSignIn (the routes are
// listed in cmd/gateway/main.go).
func Fresh(h func(http.ResponseWriter, *http.Request, *AuthedUser)) func(http.ResponseWriter, *http.Request, *AuthedUser) {
	return func(w http.ResponseWriter, r *http.Request, user *AuthedUser) {
		if err := requireFreshSignIn(user); err != nil {
			httpx.WriteErr(r.Context(), w, err)
			return
		}
		h(w, r, user)
	}
}

// Tries at a first email without a fresh sign-in, before any lookup.
const (
	firstEmailPerUIDHour = 10
	firstEmailPerIPHour  = 30
)

// FreshOrFirstEmail is Fresh for the link route, with one way past a stale
// sign-in: an anonymous account adding its first email. Such an account has
// nothing to sign in again with, and its auth_time is the app's first
// launch, so Fresh alone refused every email sign-in from the app
// (2026-12-03). The emailed code proves the address, as it does for
// /v1/auth/email/verify, and its limits are the same ones.
//
// Everything else stays refused: other providers, replace, and any account
// that has a sign-in method by the live record. The token alone isn't
// trusted for that: it keeps saying "anonymous" after a link. A lookup that
// fails refuses too.
func (s *Service) FreshOrFirstEmail(h func(http.ResponseWriter, *http.Request, *AuthedUser)) func(http.ResponseWriter, *http.Request, *AuthedUser) {
	return func(w http.ResponseWriter, r *http.Request, user *AuthedUser) {
		stale := requireFreshSignIn(user)
		if stale == nil {
			h(w, r, user)
			return
		}
		ctx := r.Context()
		if user == nil || user.UID == "" || !user.Anonymous {
			httpx.WriteErr(ctx, w, stale)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
		var req struct {
			Provider string `json:"provider"`
			Replace  bool   `json:"replace"`
		}
		if err != nil || json.Unmarshal(raw, &req) != nil || req.Provider != providerEmail || req.Replace {
			httpx.WriteErr(ctx, w, stale)
			return
		}
		now := time.Now()
		if !eventAllowed("first-email-ip:"+clientIP(r), firstEmailPerIPHour, now) ||
			!eventAllowed("first-email-uid:"+user.UID, firstEmailPerUIDHour, now) {
			writeRateLimited(ctx, w)
			return
		}
		none, err := s.noSignInMethod(ctx, user.UID)
		if err != nil {
			httpx.WriteErr(ctx, w, identityErr(ctx, "first_email", err))
			return
		}
		if !none {
			httpx.WriteErr(ctx, w, stale)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		h(w, r, user)
	}
}

// noSignInMethod: uid is live and has no provider (a password included),
// no email and no passkey, read from the records.
func (s *Service) noSignInMethod(ctx context.Context, uid string) (bool, error) {
	admin := s.identities()
	if admin == nil || s.Store == nil {
		return false, errIdentityUnavailable()
	}
	id, err := admin.IdentityOf(ctx, uid)
	if err != nil {
		return false, err
	}
	if id.Disabled || len(id.Providers) > 0 || strings.TrimSpace(id.Email) != "" {
		return false, nil
	}
	emails, err := s.Store.ListAccountEmails(ctx, uid)
	if err != nil || len(emails) > 0 {
		return false, err
	}
	n, err := s.passkeyCount(ctx, uid)
	return err == nil && n == 0, err
}
