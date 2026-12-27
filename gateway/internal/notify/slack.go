// Package notify posts to Slack what the owner should know, so problems
// surface before the support ticket does. No-op when SLACK_WEBHOOK_URL is
// unset, which it is outside production (config.Load).
//
// Every message says what happened, whether somebody has to act, and what
// to do (guide.go). A message that never asks for anything trains its
// reader to skip the one that does: until 2026-12-28 the nightly check
// posted every night, 90 times in 45 days, without one finding to act on.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

type Slack struct {
	// AdminURL is the console's origin; a message about one account links it.
	AdminURL string

	webhookURL string
	env        string
	http       *http.Client

	mu   sync.Mutex
	sent map[string]time.Time // message text → last posted
}

// repeatAfter: the same words are not posted again sooner. A sweep that
// fails the same way every minute is one message, not sixty an hour
// (2026-10-03: about 4,000). Per instance, in memory.
const repeatAfter = 6 * time.Hour

func (s *Slack) repeated(text string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at, ok := s.sent[text]; ok && now.Sub(at) < repeatAfter {
		return true
	}
	if s.sent == nil {
		s.sent = map[string]time.Time{}
	}
	for t, at := range s.sent {
		if now.Sub(at) >= repeatAfter {
			delete(s.sent, t)
		}
	}
	s.sent[text] = now
	return false
}

func NewSlack(webhookURL, env string) *Slack {
	return &Slack{webhookURL: webhookURL, env: env, http: &http.Client{Timeout: 10 * time.Second}}
}

func (s *Slack) post(ctx context.Context, text string) {
	if s.webhookURL == "" || s.repeated(text, time.Now()) {
		return
	}
	body, _ := json.Marshal(map[string]string{"text": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.webhookURL, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		slog.WarnContext(ctx, "slack notify failed", "err", err)
		return
	}
	resp.Body.Close()
}

// message lays one out: the icon and title, what happened, what to do, and
// a last line with the account's page and the kind to search the code for.
func (s *Slack) message(kind, text string) string {
	g, ok := guide[kind]
	if !ok {
		g = entry{watch, strings.ReplaceAll(kind, "_", " "), ""}
	}
	var b strings.Builder
	b.WriteString(string(g.level) + " *" + g.title + "*")
	if s.env != "prod" {
		b.WriteString(" (" + s.env + ")")
	}
	b.WriteString("\n" + strings.TrimSpace(text))
	if g.do != "" {
		b.WriteString("\n→ " + g.do)
	}
	b.WriteString("\n")
	if m := accountID.FindStringSubmatch(text); m != nil && s.AdminURL != "" {
		b.WriteString("<" + s.AdminURL + "/accounts/" + m[1] + "|Open the account> · ")
	}
	b.WriteString("`" + kind + "`")
	return b.String()
}

// accountID finds a Firebase uid (28 letters and digits) in backticks.
var accountID = regexp.MustCompile("`([A-Za-z0-9]{28})`")

func (s *Slack) ConversionFailed(ctx context.Context, conversionID, uid, stage, internalErr string) {
	s.post(ctx, s.message("conversion_failed", fmt.Sprintf(
		"Run `%s` of `%s`, at `%s`\n```%s```", conversionID, uid, stage, truncate(internalErr, 500))))
}

// SettleFailed flags money that needs manual follow-up (e.g. capture failed
// because the hold expired). These are the tickets to catch proactively.
func (s *Slack) SettleFailed(ctx context.Context, conversionID, uid, action string, err error) {
	s.post(ctx, s.message("settle_failed", fmt.Sprintf(
		"Stripe %s for run `%s` of `%s`\n```%v```", action, conversionID, uid, err)))
}

// BatchChargeFailed: a batched charge hit a card decision — the account is
// delinquent with several steps' worth of delivered work behind it.
func (s *Slack) BatchChargeFailed(ctx context.Context, batchID, uid string, items int, cents int64, err error) {
	s.post(ctx, s.message("batch_charge_failed", fmt.Sprintf(
		"$%d.%02d for %d finished step(s) of `%s`, batch `%s`\n```%v```", cents/100, cents%100, items, uid, batchID, err)))
}

// ConversionOverdue: a run is well past its estimate and still going.
func (s *Slack) ConversionOverdue(ctx context.Context, conversionID, uid, stage string, elapsed, expected time.Duration) {
	s.post(ctx, s.message("conversion_overdue", fmt.Sprintf(
		"Run `%s` of `%s`: %s so far, %s expected, at `%s`",
		conversionID, uid, elapsed.Round(time.Minute), expected.Round(time.Minute), stage)))
}

// ConversionReported: the user pressed "Report it" on a slow run.
func (s *Slack) ConversionReported(ctx context.Context, conversionID, uid, email, stage string, elapsed time.Duration, note string) {
	text := fmt.Sprintf("Run `%s` of `%s` %s, %s so far, at `%s`",
		conversionID, uid, email, elapsed.Round(time.Minute), stage)
	if note != "" {
		text += fmt.Sprintf("\n```%s```", truncate(note, 1000))
	}
	s.post(ctx, s.message("conversion_reported", text))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}

// Alert posts a one-off operational alert: kind picks its title and what
// to do (guide.go), text says what happened.
func (s *Slack) Alert(ctx context.Context, kind, text string) {
	s.post(ctx, s.message(kind, truncate(text, 1500)))
}
