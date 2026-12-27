package api

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"time"

	"spatial-ai-labs/stereo3d-gateway/internal/pricing"
	"spatial-ai-labs/stereo3d-gateway/internal/store"
)

// The automatic first preview (owner 2026-12-27). Most people whose first
// upload was ready never started the free preview it comes with, so the
// server starts it: the one the Preview page's button would make (its
// length, the best quality the video reaches), from a moment that isn't
// black. It is that same free preview, not an extra one: it counts, and
// comes back if the run delivers nothing. Once per account, never a charge,
// and whatever goes wrong here leaves the button as it was.

// startAutoPreview is called by the one reader that folded p's analysis.
func (s *Service) startAutoPreview(ctx context.Context, p *store.Project) {
	r := s.rates(ctx)
	if s.Store == nil || !r.AutoPreviewEnabled || !r.FreePreviewsEnabled {
		return
	}
	if why, err := s.autoPreview(ctx, p, r); err != nil {
		slog.WarnContext(ctx, "auto preview not started", "project_id", p.ID, "uid", p.UID, "err", err)
	} else if why != "" {
		slog.InfoContext(ctx, "auto preview skipped", "project_id", p.ID, "uid", p.UID, "reason", why)
	}
}

// autoPreview creates and submits the run; why says what ruled it out.
func (s *Service) autoPreview(ctx context.Context, p *store.Project, r *pricing.Rates) (why string, err error) {
	if p.Sample || p.Deleted || p.Probe == nil || projectMethod(p) != store.MethodLifelike || !s.lifelikeIn(p) {
		return "not a Lifelike upload", nil
	}
	if ferr := requireFiles(p); ferr != nil {
		return "files gone", nil
	}
	if serr := methodSourceError(r, p, store.MethodLifelike); serr != nil {
		return "source: " + serr.Code, nil
	}
	// the account's first upload, nothing started and no preview used yet
	fp := s.freePreviewStatus(ctx, p.UID, s.accountTier(ctx, p.UID), 1)
	if !fp.Free || fp.Used > 0 || !s.onFirstProject(ctx, p.UID) {
		return "not the first free preview", nil
	}
	if runs, lerr := s.Store.ListProjectConversions(ctx, p.ID, 1); lerr != nil {
		return "", lerr
	} else if len(runs) > 0 {
		return "the project has runs", nil
	}

	s.markBarsRemoval(ctx, p)
	useEnhanced(p)
	qs := lifelikeQualities(p, r.EnabledLifelikePresets())
	if len(qs) == 0 {
		return "no quality", nil
	}
	from, to := autoPreviewRange(p, r.LifelikePreviewSeconds().DefaultS)
	req := &stepConvReq{Step: store.StepLifelikePreview, Preset: qs[len(qs)-1].Preset,
		FromFrame: from, ToFrame: to, Platform: "web", web: true}
	params, perr := s.resolveParams(ctx, req, p)
	if perr != nil {
		return "params: " + perr.Code, nil // a video shorter than a preview may be
	}
	at := s.accountTier(ctx, p.UID)
	if at.Plan.CommercialIncluded(time.Now()) {
		params.Commercial, params.CommercialIncluded = true, true
	}
	s.applyIntro(ctx, nil, p.UID, req.Step, &params)
	email := s.accountEmail(ctx, p.UID)
	if email == "" && s.Auth != nil {
		// no billing record yet (the web makes one at sign-in; an API caller
		// may not have): it's made here, so it needs the address too
		if id, ierr := s.Auth.IdentityOf(ctx, p.UID); ierr == nil {
			email = id.Email
		}
	}
	cust, berr := s.requireRunnable(ctx, &AuthedUser{UID: p.UID, Email: email})
	if berr != nil {
		return "account: " + berr.Error(), nil
	}
	if n, cerr := s.Store.CountActiveForUser(ctx, p.UID); cerr != nil {
		return "", cerr
	} else if n >= s.maxActiveFor(ctx, p.UID, r.MaxActivePerUser) {
		return "runs in progress", nil
	}
	quote, reuse, qerr := s.quoteStep(ctx, p, params, req.Step, 0)
	if qerr != nil {
		return "quote: " + qerr.Code, nil
	}
	if quote.AmountCents != 0 || quote.Breakdown["free_preview"] != true {
		return "not free", nil
	}

	key := "auto-preview:" + p.ID // one per project, whoever folds it
	conv := &store.Conversion{
		ID: s.idempotentConversionID(p.UID, key), IdemKey: key, UID: p.UID, Env: s.Cfg.Env, Kind: "video",
		ProjectID: p.ID, Step: req.Step, Method: store.MethodLifelike, AutoStarted: true,
		Workspace: s.workspaceID(p.Workspace),
		Client:    store.Client{Platform: "web"},
		Source: store.Source{
			GCSKey: p.Source.GCSKey, Bytes: p.Source.Bytes,
			DurationS: probeDuration(p), Frames: probeFrames(p),
			FPS: probeFPS(p), Width: probeWidth(p), Height: probeHeight(p),
			PricingFPS: p.Probe.PricingFPS(),
		},
		Params: params, Quote: *quote,
		State: store.StatePaid, PaymentFlow: store.FlowFreePreview,
		Stripe: store.Stripe{CustomerID: cust.StripeCustomerID, Mode: store.BillingModeFreePreview},
	}
	stampScenes(conv, p)
	conv.Support.ExpectedSeconds = s.stepETA(ctx, p, params, req.Step, store.MethodLifelike, reuse)
	if !s.consumeFreePreview(ctx, conv) {
		return "free preview taken meanwhile", nil
	}
	if cerr := s.createRunRecord(ctx, conv); cerr != nil {
		s.Store.GiveBackFreePreview(ctx, conv.UID, conv.FreePreview)
		if errors.Is(cerr, store.ErrAlreadyExists) {
			return "already started", nil
		}
		return "", cerr
	}
	slog.InfoContext(ctx, "auto preview started", "conversion_id", conv.ID, "project_id", p.ID, "uid", p.UID,
		"from_frame", from, "to_frame", to, "preset", params.Preset)
	if serr := s.submitInline(ctx, conv.ID); serr != nil {
		slog.WarnContext(ctx, "auto preview submit failed; reconciler will retry", "conversion_id", conv.ID, "err", serr)
	}
	return "", nil
}

// autoPreviewRange is seconds of p around its poster frame (the first that
// isn't black), kept inside that frame's scene when the scene is long
// enough, and always inside the video.
func autoPreviewRange(p *store.Project, seconds float64) (from, to int) {
	total := p.Probe.NumFrames
	n := min(max(int(math.Round(seconds*p.Probe.FPS)), 1), total)
	if p.Poster != nil {
		from = min(max(p.Poster.Frame, 0), total)
	}
	start, end := 0, total
	if p.Scenes != nil {
		for _, c := range p.Scenes.Cuts { // each scene's first frame, ascending
			if c <= from {
				start = c
			} else {
				end = min(end, c)
			}
		}
	}
	if from+n > end {
		from = max(end-n, start)
	}
	from = max(min(from, total-n), 0)
	return from, from + n
}
