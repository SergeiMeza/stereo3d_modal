package api

import (
	"strings"
	"testing"
	"time"
)

func TestNightlyMessage(t *testing.T) {
	// 18:00 UTC is 03:00 the next day in Tokyo
	monday := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	tuesday := monday.Add(24 * time.Hour)
	always := func(string) bool { return true }
	never := func(string) bool { return false }
	regrant := M3Flag{Flag: "plan_entitlement_missing", Ref: "u1", UID: "u1", Detail: "pro plan", Action: "granted again until 2027-01-04"}
	overpaid := M3Flag{Flag: "invoice_overpaid", Ref: "in_1", Cents: 1250}

	for _, c := range []struct {
		name  string
		rep   M3Report
		now   time.Time
		fresh func(string) bool
		kind  string
		has   []string
	}{
		{"a clean night is silent", M3Report{}, tuesday, always, "", nil},
		{"a clean Monday says so", M3Report{}, monday, always, "nightly_clear", nil},
		{"what it fixed asks for nothing", M3Report{Flags: []M3Flag{regrant}}, tuesday, always, "nightly_fixed", []string{"didn't unlock Pro", "`u1`"}},
		{"the same finding again is silent", M3Report{Flags: []M3Flag{regrant, overpaid}, Errors: []string{"x"}}, monday, never, "", nil},
		{"money that is wrong needs somebody", M3Report{Flags: []M3Flag{regrant, overpaid}}, tuesday, always, "nightly_needs_you", []string{"paid too much, $12.50", "`in_1`", "Also fixed by itself: 1"}},
		{"a check that couldn't run needs somebody", M3Report{Errors: []string{"stripe search: timeout"}}, tuesday, always, "nightly_needs_you", []string{"couldn't run: stripe search"}},
	} {
		kind, text := nightlyMessage(&c.rep, c.now, c.fresh)
		if kind != c.kind {
			t.Errorf("%s: kind %q, want %q", c.name, kind, c.kind)
		}
		for _, h := range c.has {
			if !strings.Contains(text, h) {
				t.Errorf("%s: %q is missing from %q", c.name, h, text)
			}
		}
	}
}

func TestPromoFailureIsToldOnceAWeek(t *testing.T) {
	var told []int
	for n := 1; n <= 45; n++ {
		if promoTell(n) {
			told = append(told, n)
		}
	}
	if len(told) != 8 { // 1, 2, 7, 14, 21, 28, 35, 42
		t.Errorf("told on tries %v", told)
	}
}
