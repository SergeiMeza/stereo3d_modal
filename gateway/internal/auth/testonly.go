package auth

import (
	"slices"
	"strings"
)

// Who may use the TEST gateway (owner 2026-12-27, when staging's Vercel
// login went): confirmed addresses at the company's domains, plus the ones
// listed in TEST_ALLOWED_EMAILS. An address nobody confirmed doesn't count:
// anyone can type one at sign-up. Test and prod share the Firebase project,
// so without this every customer could sign in there.

var testDomains = []string{"spatial-ai-labs.com", "lpp.pw"}

// Allowlist decides by the token's address; nil lets everyone in (prod).
type Allowlist struct{ emails []string }

// AllowlistFor is the environment's list; prod never has one.
func AllowlistFor(env, extra string) *Allowlist {
	if env != "test" {
		return nil
	}
	a := &Allowlist{}
	for _, e := range strings.Split(extra, ",") {
		if e = strings.ToLower(strings.TrimSpace(e)); strings.Contains(e, "@") {
			a.emails = append(a.emails, e)
		}
	}
	return a
}

func (a *Allowlist) allows(claims map[string]any) bool {
	if a == nil {
		return true
	}
	email, _ := claims["email"].(string)
	verified, _ := claims["email_verified"].(bool)
	email = strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndex(email, "@")
	if !verified || at < 1 {
		return false
	}
	return slices.Contains(testDomains, email[at+1:]) || slices.Contains(a.emails, email)
}

type errNotAllowedType struct{}

func (errNotAllowedType) Error() string { return "this account can't use the test server" }

var errNotAllowed = errNotAllowedType{}

// IsNotAllowed: a good token of an account outside the test server's list.
func IsNotAllowed(err error) bool { return err == errNotAllowed }
