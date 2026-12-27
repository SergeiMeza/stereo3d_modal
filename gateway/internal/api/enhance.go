package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"spatial-ai-labs/stereo3d-gateway/internal/httpx"
	"spatial-ai-labs/stereo3d-gateway/internal/modalapi"
	"spatial-ai-labs/stereo3d-gateway/internal/pricing"
	"spatial-ai-labs/stereo3d-gateway/internal/store"
)

// The enhanced copy (owner 2026-12-27): an upload up to 1080p can be made
// sharper and larger, free and only when its owner asks, at the size they
// pick. The copy has the
// upload's frames and sound, so scenes and previews keep their numbers; new
// runs use it while the choice stands, and going back to the upload is one
// tap. The upload is never touched, and a copy that fails changes nothing.

// enhanceSteps are the sizes a copy can have.
var enhanceSteps = []int{1080, 1440, 2160}

const (
	enhanceMaxSource    = 1080 // a larger upload is large enough
	enhanceMinShortSide = 360  // below this there is too little to work from
	enhanceMaxSeconds   = 600.0
	// enhanceAnswerWait: how long the first preview waits for an answer
	// before it starts from the upload.
	enhanceAnswerWait = 5 * time.Minute
	// enhanceHardCap: a copy still being made after this is given up.
	enhanceHardCap = 3 * time.Hour
	// enhanceMaxOld: copies replaced or failed before a project gets no more.
	enhanceMaxOld = 5
)

// uploadOf is p as uploaded, whether or not runs use the enhanced copy.
func uploadOf(p *store.Project) *store.Project {
	if p.EnhancedFrom == nil {
		return p
	}
	cp := *p
	cp.Probe, cp.Source, cp.EnhancedFrom = p.EnhancedFrom, p.EnhancedFromSource, nil
	return &cp
}

// useEnhanced points a read project at its enhanced copy while the choice
// stands: the file, the picture's size and the bars' place. Never stored
// (writes go through UpdateProject's own copy). Safe to call twice.
func useEnhanced(p *store.Project) {
	e := p.Enhance
	if e == nil || p.EnhancedFrom != nil || p.Probe == nil || p.FilesDeletedAt != nil ||
		e.Choice != store.EnhanceChoiceFree || e.State != store.EnhanceSucceeded || e.GCSKey == "" || e.Width <= 0 || e.Height <= 0 {
		return
	}
	if fw, fh := displayedFrame(p); fw > 0 {
		if c, ok := parseCrop(p.Crop); ok {
			kx, ky := float64(e.Width)/float64(fw), float64(e.Height)/float64(fh)
			x, y := int(float64(c.X)*kx), int(float64(c.Y)*ky)
			w, h := min(int(float64(c.W)*kx), e.Width-x), min(int(float64(c.H)*ky), e.Height-y)
			p.Crop = fmt.Sprintf("%d:%d:%d:%d", w, h, x, y)
		}
	}
	pr := *p.Probe
	pr.Width, pr.Height = e.Width, e.Height
	pr.BitRate = 0 // the upload's; unknown for the copy, so sizes are estimated from the file
	p.EnhancedFrom, p.EnhancedFromSource, p.Probe = p.Probe, p.Source, &pr
	p.Source.GCSKey, p.Source.Bytes = e.GCSKey, e.Bytes
}

// enhanceSizes are the copy sizes p's upload can have: larger than it, and
// at most twice (what the model makes), except that a small one may always
// reach 1080p.
func enhanceSizes(r *pricing.Rates, p *store.Project) []int {
	up := uploadOf(p)
	short := min(probeWidth(up), probeHeight(up))
	var out []int
	for _, t := range enhanceSteps {
		if t > short && (t == enhanceSteps[0] || t <= 2*short && r.EnhanceLargeEnabled) {
			out = append(out, t)
		}
	}
	return out
}

// enhanceable: whether p's upload can have an enhanced copy, and why not.
func enhanceable(r *pricing.Rates, p *store.Project) (ok bool, why string) {
	up := uploadOf(p)
	switch pr := up.Probe; {
	case !r.EnhanceEnabled:
		return false, "off"
	case p.Sample || p.Deleted || p.FilesDeletedAt != nil || projectMethod(p) != store.MethodLifelike || pr == nil:
		return false, "project"
	case min(pr.Width, pr.Height) > enhanceMaxSource || len(enhanceSizes(r, p)) == 0:
		return false, "large_enough"
	case min(pr.Width, pr.Height) < enhanceMinShortSide:
		return false, "too_small"
	case pr.DurationS > enhanceLimit(r, pr):
		return false, "too_long"
	case pr.VFR: // the copy has an even frame rate, the sound wouldn't fit
		return false, "uneven_frame_rate"
	case hdrSource(up):
		return false, "hdr"
	case pr.Details != nil && pr.Details.Spatial:
		return false, "already_3d"
	}
	return true, ""
}

// enhanceLimit: the longest upload, in seconds; half as long at 1080p,
// which has over twice the picture to work through.
func enhanceLimit(r *pricing.Rates, pr *store.Probe) float64 {
	limit := cmp.Or(r.EnhanceMaxSeconds, enhanceMaxSeconds)
	if min(pr.Width, pr.Height) >= enhanceMaxSource {
		limit /= 2
	}
	return limit
}

// offerEnhance marks a just analyzed project: its first preview waits for
// the answer. An answer given while the video was being checked stands.
func (s *Service) offerEnhance(r *pricing.Rates, p *store.Project, now time.Time) {
	if ok, _ := enhanceable(r, p); !ok {
		return
	}
	if p.Enhance == nil {
		p.Enhance = &store.Enhance{}
	}
	if p.Enhance.Choice == "" && p.Enhance.State == "" {
		p.Enhance.State, p.Enhance.AskedAt = store.EnhanceAsked, &now
	}
}

// enhanceFirst: the first preview waits, for the answer or for the copy
// (started here when it was asked for during the check).
func (s *Service) enhanceFirst(ctx context.Context, p *store.Project) bool {
	if ok, _ := enhanceable(s.rates(ctx), p); !ok || p.Enhance == nil {
		return false
	}
	if p.Enhance.Choice == store.EnhanceChoiceFree && p.Enhance.State == "" {
		if _, err := s.startEnhance(ctx, p, p.Enhance.ShortSide); err != nil {
			slog.WarnContext(ctx, "enhance not started", "project_id", p.ID, "uid", p.UID, "err", err)
			return false
		}
		return true
	}
	return enhancing(p) || p.Enhance.State == store.EnhanceAsked
}

func enhancing(p *store.Project) bool {
	return p != nil && !p.Deleted && p.Enhance != nil && p.Enhance.State == store.EnhanceRunning
}

// startEnhance submits a copy at a size (0 or one that isn't offered = the
// smallest) and records the choice; it replaces a copy at another size.
func (s *Service) startEnhance(ctx context.Context, p *store.Project, short int) (*store.Project, error) {
	p = uploadOf(p)
	sizes := enhanceSizes(s.rates(ctx), p)
	if len(sizes) == 0 {
		return nil, errNotEnhanceable("large_enough")
	}
	if !slices.Contains(sizes, short) {
		short = sizes[0]
	}
	ws, err := s.projectWorkspace(p)
	if err != nil {
		return nil, err
	}
	var before string // the copy this one replaces, as we read it
	if p.Enhance != nil {
		before = p.Enhance.JobID
		if len(p.Enhance.OldJobs) >= enhanceMaxOld {
			return nil, httpx.Err(http.StatusConflict, "enhance_limit", "this video was enhanced too many times")
		}
	}
	resp, err := ws.Modal.SubmitUpscale(ctx, map[string]any{"input_path": p.Source.GCSKey, "level": "enhance", "short_side": short})
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	cancel := ""
	updated, err := s.Store.UpdateProject(ctx, p.ID, func(pp *store.Project) error {
		cancel = ""
		next := &store.Enhance{Choice: store.EnhanceChoiceFree, State: store.EnhanceRunning, ShortSide: short, JobID: resp.JobID, StartedAt: &now}
		if old := pp.Enhance; old != nil {
			if old.JobID != before {
				return store.ErrStateConflict
			}
			next.OldJobs = old.OldJobs
			if old.JobID != "" {
				next.OldJobs = append(slices.Clone(old.OldJobs), old.JobID)
			}
			if old.State == store.EnhanceRunning {
				cancel = old.JobID
			}
		}
		pp.Enhance = next
		return nil
	})
	if err == nil && cancel != "" {
		_ = ws.Modal.CancelJob(ctx, cancel)
	}
	if err != nil {
		_ = ws.Modal.CancelJob(ctx, resp.JobID)
		if errors.Is(err, store.ErrStateConflict) {
			return s.Store.GetProject(ctx, p.ID) // another tap got there first
		}
		return nil, err
	}
	slog.InfoContext(ctx, "enhance started", "project_id", p.ID, "uid", p.UID, "job_id", resp.JobID)
	return updated, nil
}

// refreshEnhance polls a running copy and folds its end.
func (s *Service) refreshEnhance(ctx context.Context, p *store.Project) (*store.Project, error) {
	if !enhancing(p) || p.Enhance.JobID == "" {
		return p, nil
	}
	job, err := s.projectJob(ctx, p, p.Enhance.JobID)
	if err != nil {
		var upstream *modalapi.UpstreamError
		if errors.As(err, &upstream) && upstream.StatusCode == 404 {
			return s.endEnhance(ctx, p, nil, "job record lost upstream (404)")
		}
		slog.WarnContext(ctx, "enhance poll failed", "project_id", p.ID, "err", err)
		return p, nil
	}
	switch job.Status {
	case "completed":
		return s.endEnhance(ctx, p, job, "")
	case "failed", "canceled":
		return s.endEnhance(ctx, p, job, cmp.Or(job.Error, "enhance job "+job.Status))
	}
	if at := p.Enhance.StartedAt; at != nil && time.Since(*at) > enhanceHardCap {
		return s.endEnhance(ctx, p, job, "still "+cmp.Or(job.Status, "running")+" past "+enhanceHardCap.String())
	}
	pp, e := *p, *p.Enhance
	e.Progress, e.Stage = job.Progress, job.Stage
	pp.Enhance = &e
	s.saveJobProgress(ctx, p.ID, store.JobEnhance, e.JobID, store.JobProgress{Progress: job.Progress, Stage: job.Stage})
	return &pp, nil
}

// endEnhance records the copy, or why there is none, and lets the first
// preview start; a copy that isn't the upload frame for frame is refused.
func (s *Service) endEnhance(ctx context.Context, p *store.Project, job *modalapi.Job, failure string) (*store.Project, error) {
	var copyOf store.Enhance
	if failure == "" {
		var meta struct {
			Enhanced struct {
				Width, Height, Frames int
				Bytes                 int64
			} `json:"enhanced"`
		}
		raw, _ := json.Marshal(job.Metadata)
		if err := json.Unmarshal(raw, &meta); err != nil {
			failure = "unreadable result: " + err.Error()
		}
		copyOf = store.Enhance{GCSKey: s.collectOutputs(ctx, "enhance:"+p.ID, job)["enhanced"],
			Width: meta.Enhanced.Width, Height: meta.Enhanced.Height, Bytes: meta.Enhanced.Bytes}
		switch up := uploadOf(p); {
		case failure != "":
		case copyOf.GCSKey == "" || copyOf.Width <= 0 || copyOf.Height <= 0:
			failure = "no copy in the result"
		case up.Probe == nil || meta.Enhanced.Frames != up.Probe.NumFrames:
			failure = fmt.Sprintf("the copy has %d frames, the upload %d", meta.Enhanced.Frames, probeFrames(up))
		}
	}
	won := false
	updated, err := s.Store.UpdateProject(ctx, p.ID, func(pp *store.Project) error {
		won = false
		if pp.Enhance == nil || pp.Enhance.State != store.EnhanceRunning || pp.Enhance.JobID != p.Enhance.JobID {
			return nil // another reader folded it
		}
		won = true
		e := pp.Enhance
		e.Progress, e.Stage, e.ProgressAt = 0, "", nil
		if job != nil {
			e.CostUSD = job.CostSummary.TotalUSD
		}
		if failure != "" {
			e.State, e.Error = store.EnhanceFailed, failure[:min(len(failure), 500)]
			return nil
		}
		e.State, e.GCSKey, e.Width, e.Height, e.Bytes = store.EnhanceSucceeded, copyOf.GCSKey, copyOf.Width, copyOf.Height, copyOf.Bytes
		return nil
	})
	if err != nil {
		return nil, err
	}
	if won {
		if failure != "" {
			slog.ErrorContext(ctx, "enhance failed", "project_id", p.ID, "uid", p.UID, "job_id", p.Enhance.JobID, "err", failure)
			s.Slack.ConversionFailed(ctx, "enhance:"+p.ID, p.UID, "enhance", failure)
		} else {
			slog.InfoContext(ctx, "enhance succeeded", "project_id", p.ID, "uid", p.UID, "width", copyOf.Width, "height", copyOf.Height)
		}
		s.startAutoPreview(ctx, updated)
	}
	return updated, nil
}

// sweepEnhance finishes copies nobody is watching, and starts the first
// preview from the upload when the question went unanswered.
func (s *Service) sweepEnhance(ctx context.Context, stats map[string]int) {
	list, err := s.Store.ListProjectsEnhancing(ctx, 100)
	if err != nil {
		slog.WarnContext(ctx, "enhance sweep: not listed", "err", err)
		return
	}
	for _, p := range list {
		callCtx, cancel := context.WithTimeout(ctx, modalCallTimeout)
		if enhancing(p) {
			if _, err := s.refreshEnhance(callCtx, p); err != nil {
				slog.WarnContext(ctx, "enhance sweep failed", "project_id", p.ID, "err", err)
			}
			stats["enhance_polled"]++
		} else if at := p.Enhance.AskedAt; p.Deleted || at == nil || time.Since(*at) > enhanceAnswerWait {
			if _, err := s.answerOriginal(callCtx, p, ""); err != nil {
				slog.WarnContext(ctx, "enhance sweep failed", "project_id", p.ID, "err", err)
			}
			stats["enhance_unanswered"]++
		}
		cancel()
	}
}

// answerOriginal keeps the upload (choice "" = no answer came: the offer
// stays) and lets a waiting first preview start.
func (s *Service) answerOriginal(ctx context.Context, p *store.Project, choice string) (*store.Project, error) {
	waited := false
	updated, err := s.Store.UpdateProject(ctx, p.ID, func(pp *store.Project) error {
		waited = false
		if pp.Enhance == nil {
			pp.Enhance = &store.Enhance{}
		}
		if pp.Enhance.State == store.EnhanceAsked {
			pp.Enhance.State, waited = "", true
		}
		if choice != "" {
			pp.Enhance.Choice = choice
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if waited && !updated.Deleted {
		s.startAutoPreview(ctx, updated)
	}
	return updated, nil
}

// HandleEnhance: POST /v1/projects/{id}/enhance {"choice": "enhance" |
// "original", "short_side"?: 1080 | 1440 | 2160}. The answer to the offer, and the switch afterwards. It may
// come while the video is still being checked: the copy starts after.
func (s *Service) HandleEnhance(w http.ResponseWriter, r *http.Request, user *AuthedUser, id string) {
	ctx := r.Context()
	var req struct {
		Choice    string `json:"choice"`
		ShortSide int    `json:"short_side"` // 0 = the smallest offered, or the copy there is
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
		req.Choice != store.EnhanceChoiceFree && req.Choice != store.EnhanceChoiceOriginal {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("choice must be enhance or original"))
		return
	}
	p, err := s.ownedProject(ctx, user, id)
	if err == nil {
		err = requireFiles(p)
	}
	if err == nil && p.Sample {
		err = httpx.ErrConflict("the sample can't be changed")
	}
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	var updated *store.Project
	have := p.Enhance != nil && (p.Enhance.State == store.EnhanceRunning || p.Enhance.State == store.EnhanceSucceeded) &&
		(req.ShortSide == 0 || req.ShortSide == p.Enhance.ShortSide)
	if req.Choice == store.EnhanceChoiceFree && req.ShortSide != 0 && !have && p.Probe != nil &&
		!slices.Contains(enhanceSizes(s.rates(ctx), p), req.ShortSide) {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("short_side isn't one of this video's sizes"))
		return
	}
	switch {
	case req.Choice == store.EnhanceChoiceOriginal:
		updated, err = s.answerOriginal(ctx, p, req.Choice)
	case p.Analyze.State == store.AnalyzeRunning || have:
		// remembered, or back to a copy that is there (or on its way)
		if !s.rates(ctx).EnhanceEnabled {
			httpx.WriteErr(ctx, w, errNotEnhanceable("off"))
			return
		}
		updated, err = s.Store.UpdateProject(ctx, id, func(pp *store.Project) error {
			if pp.Enhance == nil {
				pp.Enhance = &store.Enhance{}
			}
			pp.Enhance.Choice = req.Choice
			if pp.Enhance.JobID == "" {
				pp.Enhance.ShortSide = req.ShortSide // checked when it starts
			}
			return nil
		})
	default:
		if ok, why := enhanceable(s.rates(ctx), p); !ok {
			httpx.WriteErr(ctx, w, errNotEnhanceable(why))
			return
		}
		if updated, err = s.startEnhance(ctx, p, req.ShortSide); err != nil {
			httpx.Log(ctx).Error("enhance submit failed", "project_id", id, "err", err)
			if ae := (*httpx.APIError)(nil); errors.As(err, &ae) {
				httpx.WriteErr(ctx, w, err)
				return
			}
			err = httpx.Err(http.StatusBadGateway, "upstream_error", "the video could not be enhanced right now; try again")
		}
	}
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	httpx.Log(ctx).Info("enhance answered", "project_id", id, "uid", user.UID, "choice", req.Choice)
	s.markBarsRemoval(ctx, updated)
	httpx.WriteOK(w, s.projectResponse(updated, nil))
}

func errNotEnhanceable(why string) error {
	return httpx.Err(http.StatusConflict, "enhance_unavailable", "this video can't be enhanced ("+why+")")
}

// requireEnhanceSettled: a run started while the copy is being made would
// use the upload the customer asked to improve.
func requireEnhanceSettled(p *store.Project) error {
	if enhancing(p) && p.Enhance.Choice == store.EnhanceChoiceFree {
		return httpx.Err(http.StatusConflict, "enhancing", "the sharper version is still being made; try again when it's ready")
	}
	return nil
}

// enhanceJSON is what the page shows; nil when there is nothing to offer.
func (s *Service) enhanceJSON(p *store.Project) map[string]any {
	r := s.rates(context.Background())
	ok, _ := enhanceable(r, p)
	e := p.Enhance
	if !ok && (e == nil || e.State == "") {
		return nil
	}
	up := uploadOf(p)
	out := map[string]any{"available": ok, "choice": "", "state": "", "in_use": p.EnhancedFrom != nil,
		"from_short_side": min(probeWidth(up), probeHeight(up)), "sizes": enhanceSizes(r, p), "short_side": 0}
	if e != nil {
		out["choice"], out["state"], out["short_side"] = e.Choice, e.State, e.ShortSide
		if e.State == store.EnhanceRunning {
			out["progress"] = e.Progress
		}
	}
	return out
}
