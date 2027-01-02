package auth

import (
	"errors"
	"testing"

	fbauth "firebase.google.com/go/v4/auth"
	"google.golang.org/api/googleapi"
)

// Only an account with no way in keeps its sessions, from when they were
// already valid: a revocation isn't undone.
func TestKeepSessionsSince(t *testing.T) {
	user := func(email string, revoked int64, providers ...string) *fbauth.UserRecord {
		u := &fbauth.UserRecord{UserInfo: &fbauth.UserInfo{UID: "u", Email: email}, TokensValidAfterMillis: revoked,
			UserMetadata: &fbauth.UserMetadata{CreationTimestamp: 1_700_000_000_900}}
		for _, p := range providers {
			u.ProviderUserInfo = append(u.ProviderUserInfo, &fbauth.UserInfo{ProviderID: p})
		}
		return u
	}
	if since, ok := keepSessionsSince(user("", 0)); !ok || since != 1_700_000_000 {
		t.Fatalf("never revoked: %d %v", since, ok)
	}
	if since, ok := keepSessionsSince(user("", 1_790_000_000_000)); !ok || since != 1_790_000_000 {
		t.Fatalf("revoked before: %d %v", since, ok)
	}
	off := user("", 0)
	off.Disabled = true
	for name, u := range map[string]*fbauth.UserRecord{
		"an email": user("a@b.c", 0), "apple": user("", 0, "apple.com"), "disabled": off,
	} {
		if _, ok := keepSessionsSince(u); ok {
			t.Errorf("%s: sessions kept", name)
		}
	}
}

func TestIsEmailInUse(t *testing.T) {
	if !IsEmailInUse(&googleapi.Error{Code: 400, Message: "EMAIL_EXISTS"}) || IsEmailInUse(errors.New("EMAIL_EXISTS")) || IsEmailInUse(nil) {
		t.Fatal("email in use")
	}
}
