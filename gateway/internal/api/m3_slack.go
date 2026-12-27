package api

import (
	"context"
	"fmt"
	"hash/fnv"
	"strings"
	"time"
)

// What the nightly check tells Slack. A clean night says nothing; Monday
// morning (Tokyo) says one line, so silence never means the check stopped.
// The same finding is told once a week, not every night.

// tokyo is the owner's clock (Japan has no daylight saving).
var tokyo = time.FixedZone("JST", 9*60*60)

// m3Words says a flag in plain words.
var m3Words = map[string]string{
	"no_record":                "A payment with no order behind it",
	"not_current":              "A payment its order doesn't know about",
	"double_paid":              "An order paid twice",
	"no_invoice":               "A payment without an invoice",
	"invoice_mismatch":         "An invoice that doesn't match its payment",
	"open_invoice":             "An invoice still open after its payment",
	"refund_no_record":         "A refund that isn't in our records",
	"invoice_overpaid":         "An invoice paid too much",
	"run_past_expiry":          "An order stuck before payment",
	"balance_mismatch":         "A balance that doesn't add up",
	"topup_entries":            "A top-up not added to the balance exactly once",
	"leaked_hold":              "Money still held for a finished order",
	"plan_entitlement_missing": "A web plan that didn't unlock Pro in the app",
	"plan_credit_missed":       "A yearly plan that missed a month's credit",
	"promo_regrant_retry":      "Free Pro not given back yet",
}

// m3Fixed: the check, or a sweep behind it, put this one right.
func m3Fixed(f M3Flag) bool {
	switch f.Flag {
	case "no_record":
		return strings.HasPrefix(f.Action, "refunded")
	case "not_current":
		return strings.HasPrefix(f.Action, "replayed")
	case "double_paid", "leaked_hold":
		return true
	case "plan_entitlement_missing":
		return strings.HasPrefix(f.Action, "granted again")
	case "plan_credit_missed":
		return f.Action == "granted"
	case "promo_regrant_retry":
		return f.Action == "now done"
	}
	return false
}

func m3Line(f M3Flag) string {
	what := m3Words[f.Flag]
	if what == "" {
		what = strings.ReplaceAll(f.Flag, "_", " ")
	}
	if f.Cents != 0 {
		what += ", " + money(f.Cents)
	}
	line := "• " + what
	if f.UID != "" {
		line += " (`" + f.UID + "`)"
	}
	var tail []string
	for _, t := range []string{f.Detail, f.Action} {
		if t = strings.TrimSpace(t); t != "" {
			tail = append(tail, t)
		}
	}
	if f.Ref != "" && f.Ref != f.UID {
		tail = append(tail, "`"+f.Ref+"`")
	}
	if len(tail) > 0 {
		line += ": " + strings.Join(tail, " · ")
	}
	return line
}

// nightlyMessage picks what to say about a night. fresh reports whether a
// finding hasn't been told this week. kind is "" when there is nothing to say.
func nightlyMessage(rep *M3Report, now time.Time, fresh func(finding string) bool) (kind, text string) {
	var act, fixed []string
	for _, f := range rep.Flags {
		done := m3Fixed(f)
		if !fresh(fmt.Sprintf("%s|%s|%t", f.Flag, f.Ref, done)) {
			continue
		}
		if done {
			fixed = append(fixed, m3Line(f))
		} else {
			act = append(act, m3Line(f))
		}
	}
	for _, e := range rep.Errors {
		if fresh("error|" + e) {
			act = append(act, "• A check couldn't run: "+truncateRunes(e, 200))
		}
	}
	const most = 8 // of each; the report has the rest
	cut := func(lines []string) string {
		if len(lines) > most {
			return strings.Join(lines[:most], "\n") + fmt.Sprintf("\n… and %d more", len(lines)-most)
		}
		return strings.Join(lines, "\n")
	}
	switch {
	case len(act) > 0:
		text = cut(act)
		if len(fixed) > 0 {
			text += fmt.Sprintf("\nAlso fixed by itself: %d", len(fixed))
		}
		return "nightly_needs_you", text
	case len(fixed) > 0:
		return "nightly_fixed", cut(fixed)
	case len(rep.Flags) == 0 && len(rep.Errors) == 0 && now.In(tokyo).Weekday() == time.Monday:
		return "nightly_clear", "Checked again last night, nothing to do. The check runs every night and is quiet until Monday unless it finds something."
	}
	return "", ""
}

func truncateRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func (s *Service) tellNightly(ctx context.Context, rep *M3Report, now time.Time) {
	year, week := now.In(tokyo).ISOWeek()
	kind, text := nightlyMessage(rep, now, func(finding string) bool {
		h := fnv.New64a()
		h.Write([]byte(finding))
		first, err := s.Store.RunOnce(ctx, fmt.Sprintf("slack_%d_w%02d_%x", year, week, h.Sum64()))
		return first || err != nil // told twice is better than never
	})
	if kind != "" {
		s.Slack.Alert(ctx, kind, text)
	}
}
