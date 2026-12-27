package auth

import "testing"

func TestAllowlist(t *testing.T) {
	claims := func(email string, verified bool) map[string]any {
		return map[string]any{"email": email, "email_verified": verified}
	}
	test := AllowlistFor("test", " Guest@example.com, nonsense ,")
	for _, tc := range []struct {
		c    map[string]any
		want bool
	}{
		{claims("a@spatial-ai-labs.com", true), true},
		{claims("QA-agent+x1@LPP.pw", true), true},
		{claims("guest@example.com", true), true},
		{claims("a@lpp.pw", false), false}, // typed, never confirmed
		{claims("a@example.com", true), false},
		{claims("a@lpp.pw.example.com", true), false},
		{claims("a@xlpp.pw", true), false},
		{claims("a@lpp.pw@example.com", true), false},
		{claims("@lpp.pw", true), false},
		{claims("nonsense", true), false},
		{map[string]any{}, false}, // anonymous
	} {
		if got := test.allows(tc.c); got != tc.want {
			t.Errorf("%v: %v, want %v", tc.c, got, tc.want)
		}
	}
	if AllowlistFor("prod", "guest@example.com") != nil || !AllowlistFor("prod", "").allows(claims("a@example.com", false)) {
		t.Error("prod is limited")
	}
}
