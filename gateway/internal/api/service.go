// Package api: HTTP handlers and the conversion orchestration shared by the
// webhook, the reconciler sweep, and read-through polling on GET.
//
// Money invariant: every state transition that implies a Stripe action is
// committed FIRST with pi_status capture_pending/cancel_pending, and the
// Stripe call happens after. A crash between the two leaves a pending marker
// the reconciler sweeps, so holds are never silently leaked and captures are
// never silently lost.
package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stripe/stripe-go/v78"

	"spatial-ai-labs/stereo3d-gateway/internal/auth"
	"spatial-ai-labs/stereo3d-gateway/internal/config"
	"spatial-ai-labs/stereo3d-gateway/internal/gcsx"
	"spatial-ai-labs/stereo3d-gateway/internal/mail"
	"spatial-ai-labs/stereo3d-gateway/internal/modalapi"
	"spatial-ai-labs/stereo3d-gateway/internal/notify"
	"spatial-ai-labs/stereo3d-gateway/internal/pricing"
	"spatial-ai-labs/stereo3d-gateway/internal/probe"
	"spatial-ai-labs/stereo3d-gateway/internal/revenuecat"
	"spatial-ai-labs/stereo3d-gateway/internal/store"
	"spatial-ai-labs/stereo3d-gateway/internal/stripex"
)

const (
	pollStaleness = 10 * time.Second // read-through poll budget on GET
	createTTL     = 24 * time.Hour   // unpaid conversions expire after this
	paidTTL       = 2 * time.Hour    // paid but unsubmittable → fail + release hold
	processingTTL = 24 * time.Hour   // hard ceiling (Modal orchestrator cap is 8h)
	analyzeTTL    = 3 * time.Hour    // analyze polls failing this long → fail (Modal's cap is 2h)
	// analyzeHardCap: an analyze job still "running" this long after it
	// started has ended without telling (Modal stops the function at 2 h;
	// a call whose history expired never updates its record).
	analyzeHardCap = 2*time.Hour + 15*time.Minute
	analyzeRetries = 1 // automatic re-runs before an ended analyze fails
	uploadURLTTL   = 15 * time.Minute
	// resumableSessionTTL is how long storage keeps a resumable upload
	// session open.
	resumableSessionTTL = 7 * 24 * time.Hour
	downloadTTL         = 24 * time.Hour
)

type Service struct {
	Cfg     *config.Config
	Auth    *auth.Verifier
	Store   *store.Store
	Pricing *pricing.Service
	Stripe  *stripex.Client
	// Modal and Lifelike are the DEFAULT workspace's pipelines (S3D-40,
	// workspace.go); Lifelike nil = the method is off there.
	Modal    *modalapi.Client
	Lifelike *modalapi.Client
	// DefaultWorkspaceID names that workspace ("" reads as it too);
	// ExtraWorkspaces are further ones by id (none today).
	DefaultWorkspaceID string
	ExtraWorkspaces    map[string]*Workspace
	GCS                *gcsx.Client
	// Mail sends the owner alerts and customer notices (Resend; nil or
	// unconfigured = logged only).
	Mail  *mail.Resend
	Slack *notify.Slack
	// RevenueCat answers whether a uid holds SVS Pro (S3D-67); nil or
	// unconfigured = nobody gets the Pro discount.
	RevenueCat *revenuecat.Client
	// Downloads queues the M8 download and play log (nil = not logged).
	Downloads *store.DownloadLog

	// reconciling is set while this instance runs a reconcile sweep.
	reconciling atomic.Bool
	// liveJobs: this instance's watchers on running project jobs that a
	// live stream shows (live_jobs.go).
	liveJobsOnce sync.Once
	liveJobs     *liveJobs
	// drain is closed on SIGTERM: streams say bye (drain.go).
	drainInit, drainClose sync.Once
	drain                 chan struct{}

	// EventsAuth answers the viewer of GET /v1/events from its request
	// (tests); nil = the Firebase ID token. EventsTiming shortens the
	// stream's clock (tests); nil = 20 s heartbeat, 55 min max age.
	EventsAuth      func(r *http.Request) (string, bool)
	AdminEventsAuth func(r *http.Request) *store.StreamTicket
	EventsTiming    *eventsTiming

	// DeletionCallbackPost sends a deletion completion to svs-backend
	// (status code); nil = a Google ID token from the gateway's own
	// service account, audience = the URL's origin.
	DeletionCallbackPost func(ctx context.Context, url string, body []byte) (int, []byte, error)
	// InternalCaller checks a Google ID token on an internal route and
	// answers its service account; nil = idtoken.Validate against
	// Cfg.InternalOIDCAudiences.
	InternalCaller func(ctx context.Context, token string) (string, error)

	// SignInLookup reads how an account signs in (admin account view,
	// BL-29); nil = Auth.SignInOf.
	SignInLookup func(ctx context.Context, uid string) (*auth.SignInInfo, error)

	// MintToken mints a Firebase custom token (customer passkey sign-in,
	// ADR 0136); nil = Auth.CustomToken.
	MintToken func(ctx context.Context, uid string) (string, error)

	// Identities reads and changes sign-in methods (nil = Auth);
	// Sessions makes sessions without the SDK (identity.Client: passkey
	// session:true, Apple/Google links); EmailCodes checks an email code
	// for an email link (emailcode.Service).
	// UserExists: is the Firebase user still there (orphan sweep); nil =
	// Auth.UserExists.
	UserExists func(ctx context.Context, uid string) (bool, error)

	Identities IdentityAdmin
	Sessions   SessionIssuer
	EmailCodes EmailCodeChecker

	// pkRPs: the admin passkey relying parties by origin (ADR 0135), and
	// cpkRPs the customers' (ADR 0136), each built once.
	pkOnce  sync.Once
	pkRPs   map[string]*passkeyRP
	cpkOnce sync.Once
	cpkRPs  map[string]*passkeyRP
}

// ---------------------------------------------------------------- submission

// inlineSubmitFloor is the least time a request must have left to submit
// inline. With less, the submit is left to the reconciler: one that starts
// with seconds to spare times out while Modal is still answering.
const inlineSubmitFloor = 15 * time.Second

// submitInline submits from a request handler when its deadline allows.
func (s *Service) submitInline(ctx context.Context, id string) error {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < inlineSubmitFloor {
		return errors.New("too little request time left; left to the reconciler")
	}
	return s.submitToModal(ctx, id)
}

// submitToModal moves paid → processing. Called from the Stripe webhook and,
// as a lost-webhook fallback, from the reconciler. The paid-state transaction
// guard makes double submission impossible.
func (s *Service) submitToModal(ctx context.Context, id string) error {
	conv, err := s.Store.GetConversion(ctx, id)
	if err != nil {
		return err
	}
	if conv.State != store.StatePaid {
		return nil // already submitted (or terminal) — idempotent no-op
	}

	client := s.modalFor(conv)
	if client == nil {
		// Lifelike was configured when this run was created and isn't now:
		// leave it paid; paidTTL fails it and returns the money.
		return fmt.Errorf("pipeline not configured (workspace %q, method %q)", s.workspaceID(conv.Workspace), store.MethodOr(conv.Method))
	}
	rates := s.Pricing.Rates(ctx)
	var body map[string]any
	if conv.Method == store.MethodLifelike {
		gpus := rates.GPUWorkersFor(store.MethodLifelike)
		if conv.Params.Express {
			gpus = rates.ExpressGPUWorkers() // Express: 8 GPUs, first in the slot scheduler
		}
		body = lifelikeBody(conv, gpus)
	} else {
		body = s.modalBody(conv, rates.GPUWorkersFor(store.MethodClassic))
	}
	// Modal returns the job it already started for this ref, so a submit
	// retried after a timeout (the reconciler's, after an inline one gave
	// up while Modal was still answering) never runs the GPUs twice.
	body["client_ref"] = conv.ID
	var resp *modalapi.SubmitResponse
	if conv.Kind == "image" {
		resp, err = client.SubmitImage(ctx, body)
	} else {
		resp, err = client.SubmitVideo(ctx, body)
	}
	if err != nil {
		slog.ErrorContext(ctx, "modal submit failed",
			"conversion_id", id, "uid", conv.UID, "err", err)
		var up *modalapi.UpstreamError
		if conv.Method == store.MethodLifelike && errors.As(err, &up) && up.StatusCode == http.StatusBadRequest {
			// Lifelike refused a field (a preset it doesn't render yet,
			// say): no retry can change that, so fail now and return the
			// money rather than retrying until paidTTL.
			return s.rejectSubmit(ctx, conv, up)
		}
		// Leave state=paid: the reconciler retries until paidTTL, then fails
		// the conversion and releases the hold.
		return err
	}

	now := time.Now().UTC()
	_, err = s.Store.Transition(ctx, id, []string{store.StatePaid}, func(c *store.Conversion) error {
		c.State = store.StateProcessing
		c.Modal.JobID = resp.JobID
		c.Modal.SubmittedAt = &now
		if c.Method == store.MethodLifelike && c.Params.Express && c.Step != store.StepLifelikePreview {
			c.Modal.ExpressCostFactor = rates.ExpressCostFactor() // cost reporting: 8 vs 4 GPUs
		}
		return nil
	})
	if errors.Is(err, store.ErrStateConflict) {
		// Lost the race: another submitter got there first, or the run was
		// canceled meanwhile. client_ref makes Modal answer both submitters
		// with the SAME job, so this one is usually the run's own job, not a
		// duplicate; canceling it killed previews with "job canceled
		// upstream" (4 of the first 37, 2026-12).
		fresh, gerr := s.Store.GetConversion(ctx, id)
		if gerr != nil {
			slog.WarnContext(ctx, "lost submit race; run not read, job left running", "conversion_id", id, "modal_job_id", resp.JobID, "err", gerr)
			return nil
		}
		if fresh.Modal.JobID == resp.JobID && (fresh.State == store.StateProcessing || fresh.State == store.StateSucceeded) {
			return nil
		}
		_ = client.CancelJob(ctx, resp.JobID)
		return nil
	}
	slog.InfoContext(ctx, "submitted to modal", "conversion_id", id, "modal_job_id", resp.JobID,
		"method", store.MethodOr(conv.Method))
	return err
}

// modalBody builds the whitelisted request forwarded to Modal. Nothing from
// the client reaches Modal without being re-encoded here. maxGPUWorkers is
// the Firestore-tunable fan-out cap (pricing.Rates); ≤0 omits the field so
// Modal falls back to its own pipeline default.
func (s *Service) modalBody(c *store.Conversion, maxGPUWorkers int) map[string]any {
	body := map[string]any{
		"input_path": c.Source.GCSKey, // bucket-prefix-relative is accepted; full key is unambiguous
		"notify":     true,
	}
	if c.Kind == "image" {
		// A still keeps its frame. Modal trims black bars by default, which
		// suits letterboxed video; on a photo it returned eyes smaller than
		// the original, and the app, which builds the spatial photo against
		// the original's size, failed it (2026-10-03, a 1357×1920 photo
		// came back 1357×1551).
		body["remove_black_bars"] = false
		body["formats"] = []string{"lr"}
		if len(c.Params.Formats) > 0 {
			body["formats"] = c.Params.Formats
		}
		if c.Params.Displacement > 0 {
			body["displacement"] = c.Params.Displacement
		}
		if len(c.Params.Placement) == 2 {
			body["placement"] = c.Params.Placement
		}
		if c.Params.StereoMode != "" {
			body["stereo_mode"] = c.Params.StereoMode
		}
		if c.Params.Warp != "" {
			body["warp"] = c.Params.Warp
		}
		if c.Params.Inpaint != "" {
			body["inpaint"] = c.Params.Inpaint
		}
		if c.Params.OutputDepthmap != nil {
			body["output_depthmap"] = *c.Params.OutputDepthmap
		}
		return body
	}
	body["preset"] = c.Params.Preset
	if c.Params.DepthOnly {
		// Depth page: stop after the depth stage — Modal publishes depth +
		// depth_vis and completes. No formats: nothing is encoded.
		body["depth_only"] = true
	} else {
		body["formats"] = c.Params.Formats
	}
	if c.Params.Displacement > 0 {
		body["displacement"] = c.Params.Displacement
	}
	if len(c.Params.Placement) == 2 {
		body["placement"] = c.Params.Placement
	}
	if c.Params.TargetFPS > 0 {
		body["target_fps"] = c.Params.TargetFPS
	}
	// trim is frame-exact, half-open [from_frame, to_frame) — never seconds
	if c.Params.FromFrame > 0 {
		body["from_frame"] = c.Params.FromFrame
	}
	if c.Params.ToFrame > 0 {
		body["to_frame"] = c.Params.ToFrame
	}
	if c.Step != "" {
		// The pro flow's cut list is authoritative and ALWAYS sent — [] means
		// "one scene", which Modal honors. Omitting an empty list would make
		// Modal re-run auto detection and silently override the user's scene
		// edit (and mistarget scene_overrides). nil-coalesce: a nil slice
		// would marshal to JSON null, which Modal reads as "absent".
		cuts := c.Params.SceneCuts
		if cuts == nil {
			cuts = []int{}
		}
		body["scene_cuts"] = cuts
	} else if len(c.Params.SceneCuts) > 0 {
		body["scene_cuts"] = c.Params.SceneCuts
	}
	if c.Params.DepthModel != "" {
		body["depth_model"] = c.Params.DepthModel
	}
	if c.Params.Inpaint != "" {
		body["inpaint"] = c.Params.Inpaint
	}
	if c.Params.Warp != "" {
		body["warp"] = c.Params.Warp
	}
	if c.Params.DepthRes > 0 {
		body["depth_res"] = c.Params.DepthRes
	}
	if c.Params.DepthSource != "" {
		// user-uploaded depth map: Modal skips the depth stage and warps
		// against this file (frame-exactness re-verified pipeline-side)
		body["depth_source"] = c.Params.DepthSource
	}
	if c.Params.DepthScale > 0 {
		body["depth_scale"] = c.Params.DepthScale
	}
	if len(c.Params.SceneOverrides) > 0 {
		body["scene_overrides"] = encodeSceneOverrides(c.Params.SceneOverrides)
	}
	// Every video runs the adaptive per-shot profiler. Pro steps: product
	// default, its depth_script is folded back into project.scene_profile
	// on success. Mobile one-shot (since 2026-09-05): free and hidden — not
	// in the quote or the app's params; Modal treats the app's global
	// displacement as the standard-class anchor it scales the script from
	// (depth_scale = displacement / standard), and the app's placement as
	// the fallback plane pair. Images have no profiler.
	body["adaptive"] = true
	if c.Step != "" && c.Params.OutputBitrateBps > 0 {
		// pro steps' bitrate choice (S3D-56); absent = auto. The mobile
		// one-shot never sets it.
		body["output_bitrate_bps"] = c.Params.OutputBitrateBps
	}
	if c.Params.SkipReuse { // from-scratch: nothing stale picked up silently
		body["skip_reuse_preprocess"] = true
		body["skip_reuse_depth"] = true
		body["skip_reuse_scenes"] = true
	}
	if maxGPUWorkers > 0 {
		// clamp to the app's 8-GPU ceiling so a fat-fingered Firestore
		// value can't queue-storm the fleet
		body["max_gpu_workers"] = min(maxGPUWorkers, pricing.MaxGPUWorkersPerJob)
	}
	return body
}

// encodeSceneOverrides re-encodes the validated overrides into the exact
// Modal request shape — only the keys the user actually set are sent.
func encodeSceneOverrides(overrides []store.SceneOverride) []map[string]any {
	out := make([]map[string]any, 0, len(overrides))
	for _, o := range overrides {
		m := map[string]any{"first": o.First}
		if o.Displacement > 0 {
			m["displacement"] = o.Displacement
		}
		if o.ShotType != "" {
			m["shot_type"] = o.ShotType
		}
		if len(o.Placement) == 2 {
			m["placement"] = o.Placement
		}
		if o.Passthrough {
			m["passthrough"] = true
		}
		out = append(out, m)
	}
	return out
}

// ---------------------------------------------------------------- settlement

// refreshFromModal polls the Modal job behind an active conversion and
// settles terminal states. Shared by the reconciler sweep and GET
// read-through. Safe under concurrency: terminal transitions go through the
// transaction guard and Stripe calls are idempotent per PaymentIntent.
func (s *Service) refreshFromModal(ctx context.Context, conv *store.Conversion) (*store.Conversion, error) {
	if conv.State != store.StateProcessing || conv.Modal.JobID == "" {
		return conv, nil
	}
	ttl := processingDeadline(conv)
	client := s.modalFor(conv)
	var job *modalapi.Job
	var err error
	if client == nil {
		err = fmt.Errorf("pipeline not configured (workspace %q, method %q)", s.workspaceID(conv.Workspace), store.MethodOr(conv.Method))
	} else {
		job, err = client.GetJob(ctx, conv.Modal.JobID)
	}
	if err != nil {
		var upstream *modalapi.UpstreamError
		if errors.As(err, &upstream) && upstream.StatusCode == 404 {
			// Modal's job Dict has ~7-day retention; a 404 means the record
			// is gone and will never come back — fail and release the hold.
			return s.settleFailure(ctx, conv, "job record lost upstream (404): "+conv.Modal.JobID)
		}
		if conv.Modal.SubmittedAt != nil && time.Since(*conv.Modal.SubmittedAt) > ttl {
			return s.settleFailure(ctx, conv, fmt.Sprintf("processing exceeded %s; last poll error: %v", ttl, err))
		}
		slog.WarnContext(ctx, "modal poll failed", "conversion_id", conv.ID, "err", err)
		return conv, nil // transient; next poll retries
	}

	s.foldSourceVFR(ctx, conv, job)
	now := time.Now().UTC()
	switch job.Status {
	case "completed":
		return s.settleSuccess(ctx, conv, job)
	case "failed":
		if job.ErrorCode != "" {
			return s.settleFailure(ctx, conv, job.Error+" (error_code "+job.ErrorCode+")")
		}
		return s.settleFailure(ctx, conv, job.Error)
	case "canceled":
		// Lifelike: canceled upstream without our DELETE (ours claims the
		// conversion first, so it never reaches a poll).
		return s.settleFailure(ctx, conv, "job canceled upstream: "+job.Error)
	default: // pending | in_progress
		if conv.Modal.SubmittedAt != nil && time.Since(*conv.Modal.SubmittedAt) > ttl {
			return s.settleFailure(ctx, conv, fmt.Sprintf("processing exceeded %s (job still %s)", ttl, job.Status))
		}
		s.alertIfOverdue(ctx, conv)
		updated, err := s.Store.Transition(ctx, conv.ID, []string{store.StateProcessing}, func(c *store.Conversion) error {
			c.Modal.Progress = job.Progress
			c.Modal.Stage = job.Stage
			c.Modal.ETASeconds = job.ProgressDetail.ETASeconds
			noteStart(c, c.Modal.WaitingForGPU, job.WaitingForGPU, now)
			switch {
			case job.WaitingForGPU && c.Modal.WaitingSince == nil:
				c.Modal.WaitingSince = &now
			case !job.WaitingForGPU:
				c.Modal.WaitingSince = nil
			}
			c.Modal.WaitingForGPU = job.WaitingForGPU
			c.Modal.QueuedS = job.QueuedS
			c.Modal.LastPolledAt = &now
			noteScheduling(c, job)
			if parts := splitParts(job); parts != nil {
				c.Parts = parts
			}
			return nil
		})
		if errors.Is(err, store.ErrStateConflict) {
			return s.Store.GetConversion(ctx, conv.ID)
		}
		return updated, err
	}
}

// settleSuccess: claim processing→succeeded (with outputs) FIRST, then
// settle the money (capture the hold, or charge the saved card in auto
// mode). A concurrent user cancel can no longer race the settlement — once
// succeeded is committed, cancel conflicts and returns the terminal state.
func (s *Service) settleSuccess(ctx context.Context, conv *store.Conversion, job *modalapi.Job) (*store.Conversion, error) {
	outputs := s.collectOutputs(ctx, conv.ID, job)
	if len(outputs) == 0 {
		// Modal said completed but nothing usable came back: a success here
		// would bill the user for an empty result (audit, 2026-10-03).
		return s.settleFailure(ctx, conv, "completed with no usable outputs")
	}
	now := time.Now().UTC()
	updated, err := s.Store.Transition(ctx, conv.ID, []string{store.StateProcessing}, func(c *store.Conversion) error {
		c.State = store.StateSucceeded
		c.Outputs = outputs
		c.OutputsMedia = workerOutputsMedia(job, outputs) // measured by the worker, when it reports it
		c.Modal.Progress = 1
		c.Modal.Stage = ""
		c.Modal.CostUSD = job.CostSummary.TotalUSD
		c.Modal.CostUSDRaw = job.CostSummary.TotalUSDRaw
		c.Modal.Experimental = job.Experimental()
		c.Modal.OutputBitDepth, c.Modal.OutputBitDepthReason = job.BitDepth()
		c.Modal.WaitingForGPU = false
		c.Modal.QueuedS = max(c.Modal.QueuedS, job.QueuedS)
		c.Modal.LastPolledAt = &now
		noteScheduling(c, job)
		c.Parts = splitParts(job)
		c.Stripe.PIStatus = settlementAfterSuccess(c)
		return nil
	})
	if errors.Is(err, store.ErrStateConflict) {
		return s.Store.GetConversion(ctx, conv.ID)
	}
	if err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "conversion succeeded",
		"conversion_id", conv.ID, "uid", conv.UID, "modal_cost_usd", job.CostSummary.TotalUSD)
	defer s.fillOutputsMedia(context.WithoutCancel(ctx), updated.ID) // after the money: ffprobe what the worker didn't report
	if updated.ProjectID != "" && updated.Kind == "video" {
		s.foldSceneProfile(ctx, updated, job)
	}
	s.queuePreviewMail(ctx, updated) // "your free 3D preview is ready", when nobody opens it
	s.queueReadyMail(ctx, updated)   // "your 3D video is ready", web only, after a short window
	s.checkFramesOverQuote(ctx, updated)
	switch updated.Stripe.Mode {
	case store.BillingModeAuto:
		return s.settleAutoCharge(ctx, updated)
	case store.BillingModeAutoPrecharge:
		// Charged before the run; it delivered, so the money is now earned.
		s.creditLifetime(ctx, updated.UID, updated.Stripe.CapturedCents)
		s.recordRunCharge(ctx, updated) // C6: a paid-at-start run succeeded
		return updated, nil
	}
	return s.captureHold(ctx, updated)
}

// splitParts is the job's split layout for the conversion record: nil
// unless the output really is several files.
func splitParts(job *modalapi.Job) []store.Part {
	parts := job.Parts()
	if len(parts) < 2 {
		return nil
	}
	out := make([]store.Part, 0, len(parts))
	for _, p := range parts {
		out = append(out, store.Part{
			Index: p.Index, FromFrame: p.FromFrame, ToFrame: p.ToFrame,
			StartS: p.StartS, DurationS: p.DurationS,
		})
	}
	return out
}

// processingDeadline is how long a run may process before it is failed:
// processingTTL, or three times its own estimate (plus the time it waited
// for a GPU) when that is longer — Lifelike has no length limit, and an
// hours-long source must not be cut off by a ceiling sized for 10-minute
// ones.
func processingDeadline(c *store.Conversion) time.Duration {
	own := 3*time.Duration(c.Support.ExpectedSeconds)*time.Second +
		time.Duration(overdueQueueAllowance(c))*time.Second
	return max(processingTTL, own)
}

// foldSceneProfile persists the adaptive profiler's per-shot depth script
// (job metadata depth_script) onto the project, so the web Stereo page can
// seed per-scene displacement / shot-type editors from what the pipeline
// actually measured. Latest succeeded run wins. Best-effort: a fold failure
// never blocks money settlement.
func (s *Service) foldSceneProfile(ctx context.Context, conv *store.Conversion, job *modalapi.Job) {
	shots := profileShots(job.Metadata)
	if len(shots) == 0 {
		return
	}
	now := time.Now().UTC()
	if _, err := s.Store.UpdateProject(ctx, conv.ProjectID, func(p *store.Project) error {
		p.SceneProfile = &store.SceneProfile{
			ConversionID:  conv.ID,
			ScenesVersion: conv.ScenesVer,
			Shots:         shots,
			UpdatedAt:     now,
		}
		return nil
	}); err != nil {
		slog.WarnContext(ctx, "scene profile fold failed",
			"conversion_id", conv.ID, "project_id", conv.ProjectID, "err", err)
	} else {
		slog.InfoContext(ctx, "scene profile folded",
			"conversion_id", conv.ID, "project_id", conv.ProjectID, "shots", len(shots))
	}
}

// profileShots decodes metadata.depth_script defensively: entries carry extra
// research keys (keyframes etc — ignored), and entries missing first_src /
// last_src (older pipeline versions) are unusable in SOURCE-frame space and
// skipped. Any decode problem yields nil, never an error — the profile is a
// UX seed, not a settlement input.
func profileShots(meta json.RawMessage) []store.ProfileShot {
	if len(meta) == 0 {
		return nil
	}
	var m struct {
		DepthScript []struct {
			FirstSrc     *int      `json:"first_src"`
			LastSrc      *int      `json:"last_src"`
			ShotType     string    `json:"shot_type"`
			Displacement float64   `json:"displacement"`
			Placement    []float64 `json:"placement"`
		} `json:"depth_script"`
	}
	if err := json.Unmarshal(meta, &m); err != nil {
		return nil
	}
	shots := make([]store.ProfileShot, 0, len(m.DepthScript))
	for _, e := range m.DepthScript {
		if e.FirstSrc == nil || e.LastSrc == nil {
			continue
		}
		shots = append(shots, store.ProfileShot{
			FirstSrc:     *e.FirstSrc,
			LastSrc:      *e.LastSrc,
			ShotType:     e.ShotType,
			Displacement: e.Displacement,
			Placement:    e.Placement,
		})
	}
	return shots
}

func (s *Service) settleFailure(ctx context.Context, conv *store.Conversion, internalErr string) (*store.Conversion, error) {
	now := time.Now().UTC()
	updated, err := s.Store.Transition(ctx, conv.ID, []string{store.StateProcessing}, func(c *store.Conversion) error {
		c.State = store.StateFailed
		c.Modal.LastPolledAt = &now
		c.Stripe.PIStatus = store.PICancelPending
		code, msg := failureCopy(c, internalErr)
		c.Error = &store.Error{Code: code, UserMessage: msg, InternalMessage: internalErr}
		return nil
	})
	if errors.Is(err, store.ErrStateConflict) {
		return s.Store.GetConversion(ctx, conv.ID)
	}
	if err != nil {
		return nil, err
	}
	s.Slack.ConversionFailed(ctx, conv.ID, conv.UID, conv.Modal.Stage, internalErr)
	return s.releaseHold(ctx, updated)
}

// settlementAfterSuccess is the money still owed once a conversion has
// succeeded: a charge for an auto-billed one, a capture for one held on a
// PaymentIntent, and nothing for one that never had Stripe state (a free
// daily image, a photo credit, any $0 run). Marking a free run
// capture_pending sent the reconciler to capture an empty PaymentIntent
// id every minute, forever (2026-10-03, 68 free photos, ~4,000 failed
// Stripe calls an hour).
func settlementAfterSuccess(c *store.Conversion) string {
	switch {
	case c.Stripe.Mode == store.BillingModeAutoPrecharge:
		return c.Stripe.PIStatus // charged before the run
	case c.Stripe.Mode == store.BillingModeAuto:
		return store.PIChargePending
	case c.Stripe.PaymentIntentID != "":
		return store.PICapturePending
	default:
		return c.Stripe.PIStatus
	}
}

// Without a PaymentIntent there is nothing to capture. A $0 run was free
// and is simply done; one with a price but no PaymentIntent is a bug that
// lost the hold, flagged once and parked as capture_failed rather than
// retried.
const (
	captureNothing = iota // free: clear the pending marker
	captureLost           // priced but no PaymentIntent: capture_failed + Slack
	captureStripe         // the normal path
)

func captureDecision(c *store.Conversion) int {
	if c.Stripe.PaymentIntentID != "" {
		return captureStripe
	}
	if c.Quote.AmountCents == 0 {
		return captureNothing
	}
	return captureLost
}

// captureHold settles the money for a conversion whose state is already
// succeeded with pi_status=capture_pending. Retried by the reconciler sweep
// until it lands (or the PI turns out to be uncapturable → capture_failed,
// flagged to Slack: result delivered, revenue needs manual follow-up).
func (s *Service) captureHold(ctx context.Context, conv *store.Conversion) (*store.Conversion, error) {
	if conv.Stripe.PIStatus != store.PICapturePending {
		return conv, nil
	}
	if decision := captureDecision(conv); decision != captureStripe {
		updated, err := s.Store.Transition(ctx, conv.ID, []string{store.StateSucceeded}, func(c *store.Conversion) error {
			if err := stillPI(c, store.PICapturePending); err != nil {
				return err
			}
			if decision == captureNothing {
				c.Stripe.PIStatus = ""
				c.Stripe.SettleError = ""
			} else {
				c.Stripe.PIStatus = store.PICaptureFailed
				c.Stripe.SettleError = "capture: no payment intent on a priced conversion"
			}
			return nil
		})
		if decision == captureLost {
			slog.ErrorContext(ctx, "capture without payment intent", "conversion_id", conv.ID, "amount_cents", conv.Quote.AmountCents)
			s.Slack.SettleFailed(ctx, conv.ID, conv.UID, "capture", errors.New("no payment intent on a priced conversion"))
		} else {
			slog.InfoContext(ctx, "free conversion settled without stripe", "conversion_id", conv.ID)
		}
		if errors.Is(err, store.ErrStateConflict) {
			return s.Store.GetConversion(ctx, conv.ID)
		}
		return updated, err
	}
	captured, capErr := s.Stripe.Capture(conv.Stripe.PaymentIntentID)
	now := time.Now().UTC()
	updated, err := s.Store.Transition(ctx, conv.ID, []string{store.StateSucceeded}, func(c *store.Conversion) error {
		if err := stillPI(c, store.PICapturePending); err != nil {
			return err
		}
		if capErr == nil {
			c.Stripe.PIStatus = store.PISucceeded
			c.Stripe.CapturedCents = captured
			c.Stripe.CapturedAt = &now
			c.Stripe.SettleError = ""
			return nil
		}
		firstFailure := c.Stripe.SettleError == ""
		c.Stripe.SettleError = fmt.Sprintf("capture: %v", capErr)
		if s.Stripe.IsTerminallyUncapturable(conv.Stripe.PaymentIntentID) {
			c.Stripe.PIStatus = store.PICaptureFailed // stop retrying
		}
		if firstFailure || c.Stripe.PIStatus == store.PICaptureFailed {
			s.Slack.SettleFailed(ctx, c.ID, c.UID, "capture", capErr)
		}
		return nil
	})
	if capErr != nil {
		slog.ErrorContext(ctx, "stripe capture failed",
			"conversion_id", conv.ID, "payment_intent", conv.Stripe.PaymentIntentID, "err", capErr)
	} else if err == nil {
		s.creditLifetime(ctx, conv.UID, captured)
		s.recordRunCharge(ctx, updated)
	}
	if errors.Is(err, store.ErrStateConflict) {
		return s.Store.GetConversion(ctx, conv.ID)
	}
	return updated, err
}

// chargeConversion collects the money for a succeeded auto-billed
// conversion (pi_status=charge_pending): one off-session PaymentIntent per
// conversion (deterministic idempotency key on create; retries Confirm the
// same PI), confirmed against the saved default card. Transient failures
// stay charge_pending for the reconciler sweep; card decisions become
// charge_failed — the account is then delinquent and new paid steps are
// blocked until POST /v1/billing/settle (or the web 3DS fallback) clears it.
func (s *Service) chargeConversion(ctx context.Context, conv *store.Conversion) (*store.Conversion, error) {
	if conv.State != store.StateSucceeded || conv.Stripe.Mode != store.BillingModeAuto ||
		conv.Stripe.PIStatus != store.PIChargePending {
		return conv, nil
	}
	cust, err := s.Store.GetCustomer(ctx, conv.UID)
	if err != nil {
		return conv, err
	}

	var pi *stripe.PaymentIntent
	var chErr error
	switch {
	case conv.Stripe.PaymentIntentID != "":
		pi, chErr = s.Stripe.ConfirmSavedCharge(conv.Stripe.PaymentIntentID, cust.DefaultPaymentMethod, cust.Email)
	case cust.DefaultPaymentMethod == "":
		// Method removed between the gate and success — needs the user.
		return s.recordChargeFailure(ctx, conv, stripex.ChargeFailure{
			Code: "no_payment_method", Message: "no default payment method on file",
		})
	default:
		pi, chErr = s.Stripe.ChargeSaved(cust.StripeCustomerID, cust.DefaultPaymentMethod,
			conv.Quote.AmountCents, conv.Quote.Currency, stripex.Job{
				Web:          conv.ProjectID != "",
				ConversionID: conv.ID,
				UID:          conv.UID,
				Description:  piDescription(conv),
				Metadata:     s.jobMetadata(ctx, conv),
				ReceiptEmail: cust.Email,
			})
	}

	if chErr == nil && pi.Status == stripe.PaymentIntentStatusProcessing {
		// P2: accepted, not settled — waiting for payment; the webhook or
		// the processing sweep settles it.
		updated, terr := s.Store.Transition(ctx, conv.ID, []string{store.StateSucceeded}, func(c *store.Conversion) error {
			if err := stillPI(c, store.PIChargePending); err != nil {
				return err
			}
			c.Stripe.PaymentIntentID = pi.ID
			c.Stripe.PIStatus = store.PIProcessing
			return nil
		})
		if errors.Is(terr, store.ErrStateConflict) {
			return s.Store.GetConversion(ctx, conv.ID)
		}
		return updated, terr
	}
	if chErr == nil && pi.Status == stripe.PaymentIntentStatusSucceeded {
		now := time.Now().UTC()
		charged := pi.AmountReceived
		if charged == 0 {
			charged = pi.Amount
		}
		updated, terr := s.Store.Transition(ctx, conv.ID, []string{store.StateSucceeded}, func(c *store.Conversion) error {
			if err := stillPI(c, store.PIChargePending, store.PIProcessing); err != nil {
				return err
			}
			c.Stripe.PaymentIntentID = pi.ID
			c.Stripe.PIStatus = store.PISucceeded
			c.Stripe.CapturedCents = charged
			c.Stripe.CapturedAt = &now
			c.Stripe.SettleError = ""
			return nil
		})
		if errors.Is(terr, store.ErrStateConflict) {
			return s.Store.GetConversion(ctx, conv.ID)
		}
		slog.InfoContext(ctx, "conversion charged",
			"conversion_id", conv.ID, "uid", conv.UID, "payment_intent", pi.ID, "amount_cents", charged)
		if terr == nil {
			s.creditLifetime(ctx, conv.UID, charged)
			s.recordRunCharge(ctx, updated)
			if pi.PaymentMethod != nil {
				s.noteMethodPaid(ctx, conv.UID, pi.PaymentMethod.ID) // C1 account facts
			}
		}
		return updated, terr
	}

	var fail stripex.ChargeFailure
	if chErr != nil {
		fail = stripex.ClassifyChargeError(chErr)
	} else {
		// Confirm "succeeded" but the PI needs more (3DS after a settle
		// retry, or a stale payment method) — a card decision either way.
		fail = stripex.ChargeFailure{
			PaymentIntentID: pi.ID,
			Code:            string(pi.Status),
			NeedsAction:     pi.Status == stripe.PaymentIntentStatusRequiresAction,
			Message:         "payment intent is " + string(pi.Status),
		}
	}
	slog.ErrorContext(ctx, "stripe charge failed",
		"conversion_id", conv.ID, "uid", conv.UID, "code", fail.Code,
		"transient", fail.Transient, "needs_action", fail.NeedsAction, "err", fail.Message)
	return s.recordChargeFailure(ctx, conv, fail)
}

// recordChargeFailure commits a failed charge attempt. Transient failures
// keep charge_pending (auto-retried); card decisions become charge_failed
// and are Slack-flagged once — result already delivered, revenue needs the
// user (or support).
func (s *Service) recordChargeFailure(ctx context.Context, conv *store.Conversion, fail stripex.ChargeFailure) (*store.Conversion, error) {
	firstFailure := conv.Stripe.SettleError == ""
	updated, err := s.Store.Transition(ctx, conv.ID, []string{store.StateSucceeded}, func(c *store.Conversion) error {
		if err := stillPI(c, store.PIChargePending); err != nil {
			return err
		}
		if fail.PaymentIntentID != "" {
			c.Stripe.PaymentIntentID = fail.PaymentIntentID
		}
		c.Stripe.SettleError = "charge: " + fail.Message
		if !fail.Transient {
			c.Stripe.PIStatus = store.PIChargeFailed
		}
		return nil
	})
	if !fail.Transient && firstFailure {
		s.Slack.SettleFailed(ctx, conv.ID, conv.UID, "charge",
			fmt.Errorf("%s (%s)", fail.Message, fail.Code))
	}
	if !fail.Transient && err == nil {
		s.markChargeFailed(ctx, conv.UID)
		s.payDebtsFromBalance(ctx, conv.UID) // v7.1 R10: app debts too, from the web balance
	}
	if errors.Is(err, store.ErrStateConflict) {
		return s.Store.GetConversion(ctx, conv.ID)
	}
	return updated, err
}

// releaseHold cancels the PaymentIntent for a conversion already committed to
// a terminal state with pi_status=cancel_pending. Retried by the reconciler
// sweep. If the PI was already captured (should be impossible under the state
// machine, but money code assumes nothing), it flags Slack for a manual
// refund instead of retrying forever.
//
// Auto-billed conversions reach here from the shared cancel/failure paths
// with NO PaymentIntent (nothing is held before success) — finalized with no
// Stripe call.
func (s *Service) releaseHold(ctx context.Context, conv *store.Conversion) (*store.Conversion, error) {
	if conv.Stripe.PIStatus != store.PICancelPending {
		return conv, nil
	}
	if conv.Stripe.Mode == store.BillingModeAutoPrecharge && conv.Stripe.PaymentIntentID != "" {
		return s.refundPrecharge(ctx, conv)
	}
	if conv.Stripe.PaymentIntentID == "" {
		now := time.Now().UTC()
		updated, err := s.Store.Transition(ctx, conv.ID, []string{conv.State}, func(c *store.Conversion) error {
			if err := stillPI(c, store.PICancelPending); err != nil {
				return err
			}
			c.Stripe.PIStatus = store.PICanceled
			c.Stripe.CanceledAt = &now
			return nil
		})
		s.restoreCredit(ctx, conv)
		if err == nil {
			s.refundPhotoCredit(ctx, conv)
		}
		if errors.Is(err, store.ErrStateConflict) {
			return s.Store.GetConversion(ctx, conv.ID)
		}
		return updated, err
	}
	cancelErr := s.Stripe.CancelHold(conv.Stripe.PaymentIntentID)
	now := time.Now().UTC()
	updated, err := s.Store.Transition(ctx, conv.ID, []string{conv.State}, func(c *store.Conversion) error {
		if err := stillPI(c, store.PICancelPending); err != nil {
			return err
		}
		if cancelErr == nil {
			c.Stripe.PIStatus = store.PICanceled
			c.Stripe.CanceledAt = &now
			c.Stripe.SettleError = ""
			return nil
		}
		firstFailure := c.Stripe.SettleError == ""
		c.Stripe.SettleError = fmt.Sprintf("cancel: %v", cancelErr)
		if s.Stripe.IsCaptured(conv.Stripe.PaymentIntentID) {
			c.Stripe.PIStatus = store.PICancelFailed // needs manual refund
		}
		if firstFailure || c.Stripe.PIStatus == store.PICancelFailed {
			s.Slack.SettleFailed(ctx, c.ID, c.UID, "cancel", cancelErr)
		}
		return nil
	})
	if cancelErr != nil {
		slog.ErrorContext(ctx, "stripe cancel failed",
			"conversion_id", conv.ID, "payment_intent", conv.Stripe.PaymentIntentID, "err", cancelErr)
	}
	// A conversion ending without a capture gives the project's analyze
	// credit back (idempotent: guarded by credit_consumed_by == this id).
	s.restoreCredit(ctx, conv)
	if errors.Is(err, store.ErrStateConflict) {
		return s.Store.GetConversion(ctx, conv.ID)
	}
	return updated, err
}

// stillPI refuses a settle write when the payment status is no longer the
// pending one it acts on: two sweeps on two instances can both reach the
// same conversion, and only the first may record the outcome (and credit the
// lifetime spend, or refund a photo credit) (audit, 2026-10-03).
func stillPI(c *store.Conversion, want ...string) error {
	if !slices.Contains(want, c.Stripe.PIStatus) {
		return fmt.Errorf("%w: pi_status is %q, not %q", store.ErrStateConflict, c.Stripe.PIStatus, want)
	}
	return nil
}

func (s *Service) restoreCredit(ctx context.Context, conv *store.Conversion) {
	if conv.ProjectID == "" {
		return
	}
	if err := s.Store.RestoreAnalyzeCredit(ctx, conv.ProjectID, conv.ID); err != nil {
		slog.WarnContext(ctx, "analyze credit restore failed",
			"conversion_id", conv.ID, "project_id", conv.ProjectID, "err", err)
	}
}

// ------------------------------------------------------------ analyze jobs

// refreshAnalyze polls the free analyze job behind a project and folds the
// result (probe, scenes, thumbnails, crop) into the project doc. Shared by
// GET read-through and the reconciler sweep.
func (s *Service) refreshAnalyze(ctx context.Context, p *store.Project) (*store.Project, error) {
	if p.Analyze.State != store.AnalyzeRunning {
		return p, nil
	}
	if p.Analyze.JobID == "" { // running without a job: never submitted
		if !p.CreatedAt.IsZero() && time.Since(p.CreatedAt) > analyzeHardCap {
			return s.analyzeEnded(ctx, p, "running without an analyze job past "+analyzeHardCap.String())
		}
		return p, nil
	}
	job, err := s.projectJob(ctx, p, p.Analyze.JobID)
	if err != nil {
		var upstream *modalapi.UpstreamError
		if errors.As(err, &upstream) && upstream.StatusCode == 404 {
			return s.analyzeEnded(ctx, p, "job record lost upstream (404)")
		}
		if time.Since(p.UpdatedAt) > analyzeTTL {
			// Modal's analyze function stops at 2 h; a job that could not be
			// read for longer than this was retried every minute for ever.
			return s.failAnalyze(ctx, p, "analyze job unreachable past "+analyzeTTL.String()+": "+err.Error())
		}
		slog.WarnContext(ctx, "analyze poll failed", "project_id", p.ID, "err", err)
		return p, nil
	}
	switch job.Status {
	case "completed":
		meta, derr := job.DecodeAnalyzeMetadata()
		if derr != nil {
			return s.failAnalyze(ctx, p, "undecodable analyze metadata: "+derr.Error())
		}
		rates := s.Pricing.Rates(ctx)
		// Beta source caps: the probe is the first (and only) place the
		// gateway learns the real duration/resolution. Rejecting here
		// leaves the project without a probe, which blocks every paid
		// step. The web client pre-checks the same limits before upload;
		// this is the authoritative gate.
		if maxS := rates.MaxSourceDurationFor(projectMethod(p)); maxS > 0 && meta.Probe.Duration > maxS {
			return s.rejectSource(ctx, p, fmt.Sprintf(
				"this video is %s long — during the beta, videos can be at most %s",
				formatMinSec(meta.Probe.Duration), formatMinSec(maxS)))
		}
		// The pixel cap is Classic's: Lifelike scales bigger sources down
		// to 4K (S3D-04).
		if maxPx := rates.MaxSourcePixels; maxPx > 0 && projectMethod(p) == store.MethodClassic &&
			meta.Probe.Width*meta.Probe.Height > maxPx {
			return s.rejectSource(ctx, p, fmt.Sprintf(
				"this video is %d×%d — during the beta, resolution can be at most 4K (3840×2160)",
				meta.Probe.Width, meta.Probe.Height))
		}
		// The frames the file really holds, not the header's claim: a
		// variable-frame-rate source is priced at the higher rate, and
		// one above 120 fps is refused (the job can't take it).
		counted := s.countedFrames(ctx, p)
		if r := max(meta.Probe.FPS, countedRate(counted, meta.Probe.Duration)); r > fpsPlanMax*1.001 {
			return s.rejectSource(ctx, p, fmt.Sprintf(
				"this video runs at %.0f fps; videos can be at most 120 fps", r))
		}
		// Dynamic range (owner 2026-11-05): Dolby Vision without a
		// displayable base layer can't be converted, refused before any
		// charge (worded without HDR, which may be hidden).
		dr := s.dynamicRangeOf(ctx, p)
		if dr != nil && dr.Range == probe.RangeDV5 {
			return s.rejectSource(ctx, p, errDolbyVision5Text)
		}
		details := s.sourceDetailsOf(ctx, p) // the source details panel (owner 2026-11-07)
		credit := rates.AnalyzeCreditCents
		now := time.Now().UTC()
		won := false
		updated, uerr := s.Store.UpdateProject(ctx, p.ID, func(pp *store.Project) error {
			won = false
			if pp.Analyze.State != store.AnalyzeRunning {
				return nil // lost a race; the winner already folded results
			}
			won = true
			pp.Analyze.State = store.AnalyzeSucceeded
			pp.Analyze.CostUSD = job.CostSummary.TotalUSD
			pp.Analyze.CreditCents = credit
			pp.Probe = &store.Probe{
				Width: meta.Probe.Width, Height: meta.Probe.Height,
				FPS: meta.Probe.FPS, FPSRational: meta.Probe.FPSRational,
				DurationS: meta.Probe.Duration, NumFrames: meta.Probe.NumFrames,
				BitRate: max(meta.Probe.VideoBitRate, meta.Probe.BitRate),
			}
			if counted > 0 {
				pp.Probe.CountedFrames = counted
				pp.Probe.VFR = pp.Probe.CountedFPS() > pp.Probe.FPS*1.01
			}
			if dr != nil {
				pp.Probe.DynamicRange, pp.Probe.DynamicRangeBase = dr.Range, dr.Base
			}
			pp.Probe.Details = details
			s.offerEnhance(rates, pp, now)
			pp.Crop = meta.Crop
			pp.PreviewURL = meta.Preview.URL
			cuts := meta.SceneCuts
			if cuts == nil {
				cuts = []int{} // single-shot source: an empty list, never null
			}
			pp.Scenes = &store.Scenes{Version: 1, Cuts: cuts, UpdatedAt: now}
			pp.StripThumbs = make([]store.Thumb, 0, len(meta.Thumbnails.Strip))
			for _, t := range meta.Thumbnails.Strip {
				pp.StripThumbs = append(pp.StripThumbs, store.Thumb{Frame: t.Frame, URL: t.URL})
			}
			pp.SceneThumbs = make([]store.Thumb, 0, len(meta.Thumbnails.Scenes))
			for _, t := range meta.Thumbnails.Scenes {
				pp.SceneThumbs = append(pp.SceneThumbs, store.Thumb{Frame: t.Frame, URL: t.URL})
			}
			pp.Poster = nil
			if t := meta.Thumbnails.Poster; t != nil && t.URL != "" {
				pp.Poster = &store.Thumb{Frame: t.Frame, URL: t.URL}
			}
			return nil
		})
		if uerr != nil {
			return nil, uerr
		}
		slog.InfoContext(ctx, "analyze succeeded",
			"project_id", p.ID, "scenes", len(meta.SceneCuts)+1, "cost_usd", job.CostSummary.TotalUSD)
		if won && !s.enhanceFirst(ctx, updated) {
			s.startAutoPreview(ctx, updated)
		}
		return updated, nil
	case "failed", "canceled":
		return s.analyzeEnded(ctx, p, cmp.Or(job.Error, "analyze job "+job.Status))
	default:
		if reason := analyzeStuck(job, time.Now()); reason != "" {
			return s.analyzeEnded(ctx, p, reason)
		}
		// Still running: live progress for the caller, and onto the project
		// (throttled) so the live stream carries it.
		pp := *p
		pp.Analyze.Progress = job.Progress
		pp.Analyze.Stage = job.Stage
		pp.Analyze.ETASeconds = job.ProgressDetail.ETASeconds
		s.saveJobProgress(ctx, p.ID, store.JobAnalyze, p.Analyze.JobID,
			store.JobProgress{Progress: job.Progress, Stage: job.Stage, ETASeconds: job.ProgressDetail.ETASeconds})
		return &pp, nil
	}
}

// refreshProfile polls the standalone shot-profiling job and folds its
// depth script into project.scene_profile on completion. GET read-through
// only (the Stereo page polls while the job runs).
func (s *Service) refreshProfile(ctx context.Context, p *store.Project) (*store.Project, error) {
	if p.Profile == nil || p.Profile.State != "running" || p.Profile.JobID == "" {
		return p, nil
	}
	job, err := s.projectJob(ctx, p, p.Profile.JobID)
	if err != nil {
		var upstream *modalapi.UpstreamError
		if errors.As(err, &upstream) && upstream.StatusCode == 404 {
			return s.failProfile(ctx, p, "job record lost upstream (404)")
		}
		slog.WarnContext(ctx, "profile poll failed", "project_id", p.ID, "err", err)
		return p, nil
	}
	switch job.Status {
	case "completed":
		shots := profileShots(job.Metadata)
		if len(shots) == 0 {
			return s.failProfile(ctx, p, "profile job returned no usable shots")
		}
		now := time.Now().UTC()
		updated, uerr := s.Store.UpdateProject(ctx, p.ID, func(pp *store.Project) error {
			if pp.Profile == nil || pp.Profile.State != "running" {
				return nil // lost a race; the winner already folded
			}
			pp.Profile.State = "succeeded"
			pp.Profile.UpdatedAt = now
			pp.Profile.Progress, pp.Profile.Stage, pp.Profile.ProgressAt = 0, "", nil
			pp.SceneProfile = &store.SceneProfile{
				ConversionID:  "profile:" + pp.Profile.JobID,
				ScenesVersion: pp.Profile.ScenesVersion,
				Shots:         shots,
				UpdatedAt:     now,
			}
			return nil
		})
		if uerr != nil {
			return nil, uerr
		}
		slog.InfoContext(ctx, "profile succeeded", "project_id", p.ID, "shots", len(shots))
		return updated, nil
	case "failed":
		return s.failProfile(ctx, p, job.Error)
	default:
		pp := *p
		prof := *pp.Profile
		prof.Progress = job.Progress
		prof.Stage = job.Stage
		pp.Profile = &prof
		s.saveJobProgress(ctx, p.ID, store.JobProfile, p.Profile.JobID, store.JobProgress{Progress: job.Progress, Stage: job.Stage})
		return &pp, nil
	}
}

func (s *Service) failProfile(ctx context.Context, p *store.Project, internalErr string) (*store.Project, error) {
	slog.ErrorContext(ctx, "profile failed", "project_id", p.ID, "uid", p.UID, "err", internalErr)
	return s.Store.UpdateProject(ctx, p.ID, func(pp *store.Project) error {
		if pp.Profile == nil || pp.Profile.State != "running" {
			return nil
		}
		pp.Profile.State = "failed"
		pp.Profile.Progress, pp.Profile.Stage, pp.Profile.ProgressAt = 0, "", nil
		pp.Profile.Error = "shot profiling failed — retry, or contact support with project ID " + p.ID
		pp.Profile.UpdatedAt = time.Now().UTC()
		return nil
	})
}

// rejectSource fails the analyze with a specific user-facing message (the
// beta source caps) — unlike failAnalyze, this is a policy rejection, not
// an error: no Slack alert, and the copy explains exactly what to change.
func (s *Service) rejectSource(ctx context.Context, p *store.Project, userMsg string) (*store.Project, error) {
	slog.InfoContext(ctx, "source rejected by beta caps", "project_id", p.ID, "uid", p.UID, "reason", userMsg)
	return s.Store.UpdateProject(ctx, p.ID, func(pp *store.Project) error {
		if pp.Analyze.State != store.AnalyzeRunning {
			return nil
		}
		pp.Analyze.State = store.AnalyzeFailed
		pp.Analyze.Error = userMsg
		return nil
	})
}

// formatMinSec renders seconds as "5m" / "6m 32s" for limit messages.
func formatMinSec(seconds float64) string {
	total := int(math.Round(seconds))
	m, sec := total/60, total%60
	if sec == 0 {
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%dm %ds", m, sec)
}

// analyzeStuck says why a job that reads running has in fact ended: past
// the hard cap since it started, or its Modal call's history expired
// before it recorded an end ("" while it may still be running).
func analyzeStuck(job *modalapi.Job, now time.Time) string {
	if job.CreatedAt > 0 {
		started := time.Unix(int64(job.CreatedAt), 0)
		if now.Sub(started) > analyzeHardCap {
			return "analyze job still " + cmp.Or(job.Status, "running") + " past " + analyzeHardCap.String()
		}
	}
	if strings.Contains(job.Error, "call history expired") {
		return job.Error
	}
	return ""
}

// analyzeEnded: the analyze call ended without a result. The first time
// it runs again under the same project (a new job on the same source);
// after analyzeRetries it fails, so a project never stays analyzing.
func (s *Service) analyzeEnded(ctx context.Context, p *store.Project, reason string) (*store.Project, error) {
	if p.Analyze.Retries >= analyzeRetries || p.Source.GCSKey == "" {
		return s.failAnalyze(ctx, p, reason)
	}
	ws, err := s.projectWorkspace(p)
	if err != nil {
		return s.failAnalyze(ctx, p, reason+"; no workspace to re-run: "+err.Error())
	}
	resp, err := ws.Modal.SubmitAnalyze(ctx, map[string]any{"input_path": p.Source.GCSKey, "notify": false})
	if err != nil {
		slog.WarnContext(ctx, "analyze re-run not submitted", "project_id", p.ID, "reason", reason, "err", err)
		return p, nil // the next sweep tries again
	}
	old := p.Analyze.JobID
	updated, uerr := s.Store.UpdateProject(ctx, p.ID, func(pp *store.Project) error {
		if pp.Analyze.State != store.AnalyzeRunning || pp.Analyze.JobID != old {
			return store.ErrStateConflict // another poll got there first
		}
		pp.Analyze.JobID, pp.Analyze.Retries, pp.Analyze.Error, pp.Analyze.InternalError = resp.JobID, pp.Analyze.Retries+1, "", ""
		pp.Analyze.Progress, pp.Analyze.Stage, pp.Analyze.ETASeconds, pp.Analyze.ProgressAt = 0, "", 0, nil
		return nil
	})
	if uerr != nil {
		_ = ws.Modal.CancelJob(ctx, resp.JobID)
		if errors.Is(uerr, store.ErrStateConflict) {
			return s.Store.GetProject(ctx, p.ID)
		}
		return nil, uerr
	}
	slog.WarnContext(ctx, "analyze re-run", "project_id", p.ID, "reason", reason, "old_job", old, "job", resp.JobID)
	return updated, nil
}

// analyzeCopy is what the customer reads when the analyze fails: what to do
// about a file we can't read, else that it was us.
func analyzeCopy(internalErr string) string {
	for _, sign := range []string{"decode truncated", "produced no frames", "'ffprobe'", "'ffmpeg'"} {
		if strings.Contains(internalErr, sign) {
			return "We couldn't read this video. The file may be incomplete or damaged. Export it again as MP4 or MOV (H.264 or HEVC), then upload it."
		}
	}
	return "Something went wrong on our side while checking this video. Try again, or contact support."
}

func (s *Service) failAnalyze(ctx context.Context, p *store.Project, internalErr string) (*store.Project, error) {
	slog.ErrorContext(ctx, "analyze failed", "project_id", p.ID, "uid", p.UID, "err", internalErr)
	s.Slack.ConversionFailed(ctx, "analyze:"+p.ID, p.UID, "analyze", internalErr)
	return s.Store.UpdateProject(ctx, p.ID, func(pp *store.Project) error {
		if pp.Analyze.State != store.AnalyzeRunning {
			return nil
		}
		pp.Analyze.State = store.AnalyzeFailed
		pp.Analyze.Error = analyzeCopy(internalErr) + " Project ID: " + p.ID
		pp.Analyze.InternalError = internalErr[:min(len(internalErr), 500)]
		return nil
	})
}

// collectOutputs flattens Modal's outputs map to name → GCS key. Video jobs
// return {name: url}; image jobs return {item_id: {name: url}} — both are
// handled. Keys outside our env prefix are dropped (Modal is trusted, but
// signed URLs for foreign keys must never be issuable).
func (s *Service) collectOutputs(ctx context.Context, conversionID string, job *modalapi.Job) map[string]string {
	outputs := map[string]string{}
	add := func(name, publicURL string) {
		key, err := s.GCS.KeyFromPublicURL(publicURL)
		if err != nil || !s.GCS.InPrefix(key) {
			slog.ErrorContext(ctx, "dropping unexpected output URL",
				"conversion_id", conversionID, "name", name, "url", publicURL, "err", err)
			return
		}
		outputs[name] = key
	}
	for name, raw := range job.Outputs {
		var flat string
		if json.Unmarshal(raw, &flat) == nil {
			if flat != "" {
				add(name, flat)
			}
			continue
		}
		// an object of URLs; other values (the worker's measured
		// video_kbps and the like, 2026-11) are skipped, never a reason to
		// drop the output
		var nested map[string]json.RawMessage
		if json.Unmarshal(raw, &nested) == nil {
			for sub, v := range nested {
				var u string
				if json.Unmarshal(v, &u) == nil && u != "" && strings.HasPrefix(u, "http") {
					add(name+"/"+sub, u)
				}
			}
		}
	}
	return outputs
}

// noteScheduling records what a Lifelike job echoed of its scheduling
// (priority, max_gpu_workers).
func noteScheduling(c *store.Conversion, job *modalapi.Job) {
	// The brand intro's facts (BL-25): recorded, never billed.
	if f := job.Intro(); f.IntroS > 0 || f.VideoFrames > 0 {
		c.Modal.IntroS, c.Modal.IntroFrames, c.Modal.VideoFrames = f.IntroS, f.IntroFrames, f.VideoFrames
	}
	if usd := job.StageUSD("brand_intro"); usd > 0 {
		c.Modal.BrandIntroUSD = usd
	}
	if vfr, n := job.SourceVFR(); vfr != nil {
		c.Modal.SourceVFR, c.Modal.SourceCountedFrames = vfr, n
	}
	if f := job.SourceCrop(); f.Requested != nil || f.Applied != nil || len(f.DisplaySize) == 2 {
		box := func(b *modalapi.CropBox) *store.Crop {
			if b == nil {
				return nil
			}
			return &store.Crop{X: b.X, Y: b.Y, W: b.W, H: b.H}
		}
		c.Modal.SourceCrop, c.Modal.SourceCropRequested = box(f.Applied), box(f.Requested)
		if len(f.DisplaySize) == 2 {
			c.Modal.SourceDisplaySize = f.DisplaySize
		}
	}
	if p, n := job.Scheduling(); p != "" || n > 0 {
		if p != "" {
			c.Modal.Priority = p
		}
		if n > 0 {
			c.Modal.GPUWorkers = n
		}
	}
}
