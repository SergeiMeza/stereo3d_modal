// Package auth verifies Firebase ID tokens (the app's existing sign-in flow,
// anonymous accounts included).
package auth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	firebase "firebase.google.com/go/v4"
	fbauth "firebase.google.com/go/v4/auth"
	identitytoolkit "google.golang.org/api/identitytoolkit/v1"
)

type User struct {
	UID      string
	Email    string    // empty for anonymous users
	AuthTime time.Time // when they last signed in (the token's auth_time)
	// Anonymous: the token's sign-in provider is "anonymous" (no sign-in
	// method on the account).
	Anonymous bool
}

type Verifier struct {
	client *fbauth.Client
	// accounts sets what the Admin SDK can't (SetVerifiedEmail).
	accounts  *identitytoolkit.Service
	projectID string
}

func New(ctx context.Context, projectID string) (*Verifier, error) {
	app, err := firebase.NewApp(ctx, &firebase.Config{ProjectID: projectID})
	if err != nil {
		return nil, err
	}
	client, err := app.Auth(ctx)
	if err != nil {
		return nil, err
	}
	accounts, err := identitytoolkit.NewService(ctx)
	if err != nil {
		return nil, err
	}
	return &Verifier{client: client, accounts: accounts, projectID: projectID}, nil
}

// FromRequest validates the Authorization: Bearer <firebase-id-token> header.
func (v *Verifier) FromRequest(r *http.Request) (*User, error) {
	header := r.Header.Get("Authorization")
	parts := strings.SplitN(header, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || parts[1] == "" {
		return nil, errUnauthorized
	}
	token, err := v.client.VerifyIDToken(r.Context(), parts[1])
	if err != nil {
		return nil, errUnauthorized
	}
	user := &User{UID: token.UID, AuthTime: time.Unix(token.AuthTime, 0).UTC(), Anonymous: token.Firebase.SignInProvider == "anonymous"}
	if email, ok := token.Claims["email"].(string); ok {
		user.Email = email
	}
	return user, nil
}

// DeleteUser removes the user's sign-in. An already-deleted user is not
// an error.
func (v *Verifier) DeleteUser(ctx context.Context, uid string) error {
	if err := v.client.DeleteUser(ctx, uid); err != nil && !fbauth.IsUserNotFound(err) {
		return err
	}
	return nil
}

// PasswordResetCode generates a password-reset code for email (the
// oobCode of the Admin SDK's reset link; the link itself is not used, so
// the project's action URL and templates stay as they are). found is false,
// with no error, when no account has that email (an error or an empty link,
// depending on the project's enumeration protection).
func (v *Verifier) PasswordResetCode(ctx context.Context, email string) (code string, found bool, err error) {
	link, err := v.client.PasswordResetLink(ctx, email)
	if fbauth.IsUserNotFound(err) || fbauth.IsEmailNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if link == "" {
		// With email enumeration protection on, an unknown email gets an
		// empty answer rather than an error.
		return "", false, nil
	}
	code, err = OOBCode(link)
	if err != nil {
		return "", false, err
	}
	return code, true, nil
}

// OOBCode reads the oobCode parameter of an email action link.
func OOBCode(link string) (string, error) {
	u, err := url.Parse(link)
	if err != nil {
		return "", errors.New("unreadable action link")
	}
	code := u.Query().Get("oobCode")
	if code == "" {
		return "", errors.New("action link without a code")
	}
	return code, nil
}

var errUnauthorized = errUnauthorizedType{}

type errUnauthorizedType struct{}

func (errUnauthorizedType) Error() string { return "unauthorized" }

func IsUnauthorized(err error) bool { return err == errUnauthorized }

// Admin is a verified admin-console caller (spec M1): the svs_admin
// custom claim and when they signed in. The second factor is a passkey
// session the API checks (ADR 0135), never a Firebase one.
type Admin struct {
	UID      string
	Email    string
	IsAdmin  bool
	AuthTime time.Time
}

// AdminFromRequest verifies the token (revocation checked) and reads the
// admin facts; the caller decides what they allow.
func (v *Verifier) AdminFromRequest(r *http.Request) (*Admin, error) {
	header := r.Header.Get("Authorization")
	parts := strings.SplitN(header, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || parts[1] == "" {
		return nil, errUnauthorized
	}
	token, err := v.client.VerifyIDTokenAndCheckRevoked(r.Context(), parts[1])
	if err != nil {
		return nil, errUnauthorized
	}
	return adminOf(token), nil
}

func adminOf(token *fbauth.Token) *Admin {
	a := &Admin{UID: token.UID, AuthTime: time.Unix(token.AuthTime, 0).UTC()}
	if email, ok := token.Claims["email"].(string); ok {
		a.Email = email
	}
	a.IsAdmin, _ = token.Claims["svs_admin"].(bool)
	return a
}
