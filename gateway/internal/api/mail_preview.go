package api

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"spatial-ai-labs/stereo3d-gateway/internal/mail"
	"spatial-ai-labs/stereo3d-gateway/internal/store"
)

// PR, "your free 3D preview is ready" (owner 2026-12-27): the first preview
// starts by itself and takes a few minutes, so whoever closed the page
// never learns of it. One mail per account, ever, previewMailWait after an
// automatic preview finishes, and only while they haven't opened it or
// made a full video. "3D video ready" emails off turns this one off too.

const (
	previewKind     = "PR"
	previewMailWait = 10 * time.Minute
)

func (s *Service) queuePreviewMail(ctx context.Context, c *store.Conversion) {
	if s.Store == nil || c == nil || !c.AutoStarted || c.State != store.StateSucceeded || !s.rates(ctx).PreviewReadyMailEnabled {
		return
	}
	if _, err := s.Store.DeferMail(ctx, "PR_"+c.UID, c.UID, previewKind, c.ID, time.Now().UTC().Add(previewMailWait)); err != nil {
		slog.WarnContext(ctx, "preview mail not queued", "conversion_id", c.ID, "err", err)
	}
}

// sendPreviewMail sends a due PR, or closes it when it's no longer needed.
func (s *Service) sendPreviewMail(ctx context.Context, m *store.DeferredMail) bool {
	c, err := s.Store.GetConversion(ctx, m.ConversionID)
	if err != nil {
		slog.WarnContext(ctx, "preview mail waits", "conversion_id", m.ConversionID, "err", err)
		return false
	}
	p, why, err := s.previewMailNeeded(ctx, c)
	if err != nil {
		slog.WarnContext(ctx, "preview mail waits", "conversion_id", c.ID, "err", err)
		return false
	}
	if why != "" {
		if ok, cerr := s.Store.ClaimMail(ctx, m.Key, c.UID, previewKind); cerr == nil && ok {
			s.Store.MarkMail(ctx, m.Key, "skipped: "+why)
		}
		return false
	}
	link := strings.TrimRight(s.Cfg.SiteURL, "/") + "/projects/" + c.ProjectID + "#tab=preview"
	s.mailCustomer(ctx, m.Key, c.UID, s.accountEmail(ctx, c.UID), previewMail(p.Name, link))
	return true
}

// previewMailNeeded: why is what makes the mail pointless now.
func (s *Service) previewMailNeeded(ctx context.Context, c *store.Conversion) (p *store.Project, why string, err error) {
	if !s.rates(ctx).PreviewReadyMailEnabled {
		return nil, "switched off", nil
	}
	cust, err := s.Store.GetCustomer(ctx, c.UID)
	if err != nil {
		return nil, "", err
	}
	if cust.NotifyReadyOff || cust.AccountDeleted || cust.DeletionPending || cust.Blocked {
		return nil, "account", nil
	}
	if p, err = s.Store.GetProject(ctx, c.ProjectID); err != nil {
		return nil, "", err
	}
	if p.Deleted || p.FilesDeletedAt != nil {
		return p, "project gone", nil
	}
	seen, err := s.Store.ListDownloads(ctx, c.ID, 1) // plays and downloads
	if err != nil {
		return p, "", err
	}
	if len(seen) > 0 {
		return p, "opened", nil
	}
	runs, err := s.Store.ListProjectConversions(ctx, c.ProjectID, 100)
	if err != nil {
		return p, "", err
	}
	for _, r := range runs {
		if r.Step == store.StepProduction && (r.State == store.StatePaid || r.State == store.StateProcessing || r.State == store.StateSucceeded) {
			return p, "full video made", nil
		}
	}
	return p, "", nil
}

func previewMail(name, link string) customerMail {
	return customerMail{Kind: previewKind, Render: func(lang string) mail.Layout {
		return mail.Layout{Lang: lang, Subject: t(lang, "preview.subject"), Title: t(lang, "preview.subject"), Lifelike: true,
			Preheader: t(lang, "preview.preheader"),
			Paras:     []string{mail.T(lang, "preview.body", mail.Args{"name": runInfo{Name: name}.name(lang)})},
			Notes:     []string{t(lang, "preview.next")},
			Button:    t(lang, "preview.button"), ButtonURL: link,
			Reason: t(lang, "common.reason.preview")}
	}}
}
