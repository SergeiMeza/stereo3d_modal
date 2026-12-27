package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v78"

	"spatial-ai-labs/stereo3d-gateway/internal/httpx"
	"spatial-ai-labs/stereo3d-gateway/internal/modalapi"
	"spatial-ai-labs/stereo3d-gateway/internal/pricing"
	"spatial-ai-labs/stereo3d-gateway/internal/probe"
	"spatial-ai-labs/stereo3d-gateway/internal/store"
	"spatial-ai-labs/stereo3d-gateway/internal/stripex"
)

// Pro step pipeline (web/DESIGN.md): 1 video = 1 project, N paid step
// conversions. The free analyze job runs at project creation; its cost is
// credited against the project's first paid conversion.

// Target fps rules: NEVER above the source fps (the pipeline can only
// decimate, and offering "30" on a 23.976 clip misleads), and previews
// default to HALF the source rate. The pipeline snaps near-divisor targets
// to exact frame-select, so half-rate is always pixel-perfect decimation.
func maxTargetFPS(p *store.Project) float64 {
	if p.Probe == nil || p.Probe.FPS <= 0 {
		return 120
	}
	return p.Probe.FPS
}

func halfSourceFPS(p *store.Project) float64 {
	if p.Probe == nil || p.Probe.FPS <= 0 {
		return 0
	}
	return p.Probe.FPS / 2
}

// ------------------------------------------------------------- create/list

// POST /v1/projects {gcs_key, name?, method?} — no method means classic
// (older clients); the web app always names one.
func (s *Service) HandleCreateProject(w http.ResponseWriter, r *http.Request, user *AuthedUser) {
	ctx := r.Context()
	var req struct {
		GCSKey string `json:"gcs_key"`
		Name   string `json:"name"`
		Method string `json:"method"`
		// SourceFilename: the file's name on the device (optional; else
		// the name the upload was created with).
		SourceFilename string `json:"source_filename"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("malformed JSON body"))
		return
	}
	if req.Method == store.MethodClassic {
		// Classic 3D is retired for new projects (owner 2026-11-04).
		httpx.WriteErr(ctx, w, errClassicRetired())
		return
	}
	ws := s.assignWorkspace() // S3D-40: the project's workspace for life
	if req.Method == "" {
		if ws.Lifelike == nil {
			httpx.WriteErr(ctx, w, errClassicRetired()) // a missing method no longer means Classic
			return
		}
		req.Method = store.MethodLifelike
	}
	method, merr := s.resolveMethodFor(req.Method, ws.Lifelike != nil)
	if merr != nil {
		httpx.WriteErr(ctx, w, merr)
		return
	}
	ext := strings.ToLower(path.Ext(req.GCSKey))
	if !slices.Contains(videoExts, ext) {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("projects need a video source (.mp4/.mov/.m4v)"))
		return
	}
	if !s.GCS.InPrefix(req.GCSKey) || !strings.Contains(req.GCSKey, "/users/"+user.UID+"/") {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("gcs_key is not one of your uploads"))
		return
	}
	rates := s.Pricing.Rates(ctx)
	size, err := s.GCS.Stat(ctx, req.GCSKey)
	if err != nil {
		httpx.WriteErr(ctx, w, uploadStatError(err))
		return
	}
	if serr := sourceBytesError(rates, size, method); serr != nil {
		httpx.WriteErr(ctx, w, serr)
		return
	}
	if lerr := s.checkNewProjectRoom(ctx, user.UID, size); lerr != nil { // B14
		httpx.WriteErr(ctx, w, lerr)
		return
	}

	// Project id = upload id (same identifier across storage, analyze job
	// logs, and support). A re-created project on the same upload gets a
	// fresh id.
	id := uploadIDFromKey(req.GCSKey)
	if id == "" || len(id) != 12 {
		id = store.NewID()
	} else if _, err := s.Store.GetProject(ctx, id); err == nil {
		id = store.NewID()
	}

	// Free analyze job — submitted before the record so a Modal outage
	// fails the request instead of stranding a never-analyzed project.
	resp, err := ws.Modal.SubmitAnalyze(ctx, map[string]any{"input_path": req.GCSKey, "notify": false})
	if err != nil {
		httpx.Log(ctx).Error("analyze submit failed", "project_id", id, "err", err)
		httpx.WriteErr(ctx, w, httpx.Err(http.StatusBadGateway, "upstream_error",
			"analysis could not be started; try again"))
		return
	}

	p := &store.Project{
		ID: id, UID: user.UID, Env: s.Cfg.Env,
		Name:      strings.TrimSpace(req.Name),
		Method:    method,
		Workspace: ws.ID,
		Source:    store.Source{GCSKey: req.GCSKey, Bytes: size, Filename: cleanFilename(req.SourceFilename)},
		Analyze:   store.Analyze{JobID: resp.JobID, State: store.AnalyzeRunning},
	}
	if p.Source.Filename == "" {
		p.Source.Filename = s.Store.UploadName(ctx, uploadIDFromKey(req.GCSKey), user.UID)
	}
	noteUse(p, time.Now().UTC(), s.rates(ctx).FileKeep()) // S3D-24 clock
	if err := s.Store.CreateProject(ctx, p); err != nil {
		_ = ws.Modal.CancelJob(ctx, resp.JobID)
		httpx.WriteErr(ctx, w, err)
		return
	}
	httpx.Log(ctx).Info("project created",
		"project_id", id, "uid", user.UID, "analyze_job_id", resp.JobID, "method", method, "workspace", ws.ID)
	httpx.WriteOK(w, s.projectResponse(p, nil))
}

// POST /v1/projects/{id}/analyze — re-run the free analyze job on a FAILED
// project (transient upstream failures shouldn't force a re-upload). The
// source is still in GCS, so this is exactly the creation-time submit with
// the same project id. Policy rejections (beta caps) also land in "failed"
// — retrying those just re-rejects with the same message, which is fine.
func (s *Service) HandleRetryAnalyze(w http.ResponseWriter, r *http.Request, user *AuthedUser, id string) {
	ctx := r.Context()
	p, err := s.ownedProject(ctx, user, id)
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	if err := requireFiles(p); err != nil { // S3D-24
		httpx.WriteErr(ctx, w, err)
		return
	}
	if p.Analyze.State != store.AnalyzeFailed {
		httpx.WriteErr(ctx, w, httpx.ErrConflict("analysis can only be retried after it failed"))
		return
	}
	if cerr := s.requireProjectRunnable(ctx, p); cerr != nil {
		httpx.WriteErr(ctx, w, cerr)
		return
	}
	ws, werr := s.projectWorkspace(p)
	if werr != nil {
		httpx.Log(ctx).Error("project workspace", "project_id", id, "err", werr)
		httpx.WriteErr(ctx, w, errWorkspaceUnavailable())
		return
	}
	resp, merr := ws.Modal.SubmitAnalyze(ctx, map[string]any{"input_path": p.Source.GCSKey, "notify": false})
	if merr != nil {
		httpx.Log(ctx).Error("analyze retry submit failed", "project_id", id, "err", merr)
		httpx.WriteErr(ctx, w, httpx.Err(http.StatusBadGateway, "upstream_error",
			"analysis could not be started; try again"))
		return
	}
	updated, uerr := s.Store.UpdateProject(ctx, id, func(pp *store.Project) error {
		if pp.Analyze.State != store.AnalyzeFailed {
			return store.ErrStateConflict // raced with another retry
		}
		pp.Analyze.JobID = resp.JobID
		pp.Analyze.State = store.AnalyzeRunning
		pp.Analyze.Error, pp.Analyze.InternalError = "", ""
		pp.Analyze.Progress, pp.Analyze.Stage, pp.Analyze.ETASeconds, pp.Analyze.ProgressAt = 0, "", 0, nil
		return nil
	})
	if uerr != nil {
		_ = ws.Modal.CancelJob(ctx, resp.JobID)
		if errors.Is(uerr, store.ErrStateConflict) {
			uerr = httpx.ErrConflict("analysis can only be retried after it failed")
		}
		httpx.WriteErr(ctx, w, uerr)
		return
	}
	httpx.Log(ctx).Info("analyze retried",
		"project_id", id, "uid", user.UID, "analyze_job_id", resp.JobID)
	httpx.WriteOK(w, s.projectResponse(updated, nil))
}

// GET /v1/projects — active projects; ?archived=1 lists archived ones
// instead (restorable via PATCH {archived: false}).
func (s *Service) HandleListProjects(w http.ResponseWriter, r *http.Request, user *AuthedUser) {
	ctx := r.Context()
	wantArchived := r.URL.Query().Get("archived") == "1"
	projects, err := s.Store.ListUserProjects(ctx, user.UID, 50)
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	// Onboarding: a new account's first list brings the finished sample.
	if sample, added := s.ensureSample(ctx, user.UID, projects); added {
		projects = append([]*store.Project{sample}, projects...)
	}
	listed := make([]*store.Project, 0, len(projects))
	for _, p := range projects {
		if p.Sample && !ValidResourceID(p.ID) {
			continue // an old "smp…" sample, retired by ensureSample
		}
		if p.Archived == wantArchived && !p.Deleted {
			listed = append(listed, p)
		}
	}
	summaries := s.projectSummaries(ctx, listed)
	out := make([]map[string]any, 0, len(listed))
	for i, p := range listed {
		// Read-through poll for running analyzes so list polling (the
		// Projects screen) sees live progress, not just the reconciler's
		// 60s-stale state.
		if p.Analyze.State == store.AnalyzeRunning {
			if refreshed, rerr := s.refreshAnalyze(ctx, p); rerr == nil && refreshed != nil {
				p = refreshed
			}
		}
		resp := s.projectResponse(p, nil)
		resp["summary"] = summaries[i]
		out = append(out, resp)
	}
	httpx.WriteOK(w, map[string]any{"projects": out})
}

// PATCH /v1/projects/{id} {name?, pinned?, archived?, method?} — project
// management metadata. archived:true runs the full archive flow (cancels
// active conversions, same as DELETE); archived:false restores. method
// switches the project's conversion method for its NEXT runs (LL-D1; runs
// in flight keep theirs, earlier files stay). Classic → lifelike any time;
// lifelike → classic never, runs or not: 400 method_switch_not_allowed
// (S3D-01/30/44: Classic is being retired).
func (s *Service) HandleUpdateProject(w http.ResponseWriter, r *http.Request, user *AuthedUser, id string) {
	ctx := r.Context()
	current, err := s.ownedProject(ctx, user, id)
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	var req struct {
		Name     *string `json:"name"`
		Pinned   *bool   `json:"pinned"`
		Archived *bool   `json:"archived"`
		Method   *string `json:"method"`
		// RemoveBars (BL-03): false keeps the black bars on Lifelike runs.
		RemoveBars *bool `json:"remove_bars"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("malformed JSON body"))
		return
	}
	if req.Name == nil && req.Pinned == nil && req.Archived == nil && req.Method == nil && req.RemoveBars == nil {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("body needs at least one of name, pinned, archived, method, remove_bars"))
		return
	}
	if (req.Method != nil || req.RemoveBars != nil) && current.Sample {
		httpx.WriteErr(ctx, w, errSampleProject())
		return
	}
	if req.Method != nil {
		if *req.Method == "" {
			httpx.WriteErr(ctx, w, httpx.ErrInvalid("method must be lifelike|classic"))
			return
		}
		if _, merr := s.resolveMethodFor(*req.Method, s.lifelikeIn(current)); merr != nil {
			httpx.WriteErr(ctx, w, merr)
			return
		}
		if serr := methodSwitchError(projectMethod(current), *req.Method); serr != nil {
			httpx.WriteErr(ctx, w, serr)
			return
		}
		if serr := methodSourceError(s.Pricing.Rates(ctx), current, *req.Method); serr != nil {
			httpx.WriteErr(ctx, w, serr)
			return
		}
	}
	if req.Name != nil && len(strings.TrimSpace(*req.Name)) > maxProjectNameLen {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid(fmt.Sprintf("name must be at most %d characters", maxProjectNameLen)))
		return
	}
	if req.Archived != nil && *req.Archived {
		// Archiving is blocked while work is in flight, exactly like DELETE.
		if err := s.requireNoActiveConversions(ctx, id, "archiving"); err != nil {
			httpx.WriteErr(ctx, w, err)
			return
		}
	}
	p, err := s.Store.UpdateProject(ctx, id, func(pp *store.Project) error {
		if req.Name != nil {
			pp.Name = strings.TrimSpace(*req.Name)
		}
		if req.Pinned != nil {
			pp.Pinned = *req.Pinned
		}
		if req.Archived != nil {
			pp.Archived = *req.Archived
		}
		if req.Method != nil {
			pp.Method = *req.Method
		}
		if req.RemoveBars != nil {
			pp.RemoveBars = req.RemoveBars
		}
		return nil
	})
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	httpx.Log(ctx).Info("project updated", "project_id", id, "uid", user.UID,
		"pinned", p.Pinned, "archived", p.Archived, "method", projectMethod(p), "remove_bars", req.RemoveBars != nil && *req.RemoveBars)
	httpx.WriteOK(w, s.projectResponse(p, nil))
}

const maxProjectNameLen = 120

// GET /v1/projects/{id}
func (s *Service) HandleGetProject(w http.ResponseWriter, r *http.Request, user *AuthedUser, id string) {
	ctx := r.Context()
	p, err := s.ownedProject(ctx, user, id)
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	p = s.noteProjectUse(ctx, p, false) // opening is a use (S3D-24)
	if refreshed, rerr := s.refreshAnalyze(ctx, p); rerr == nil && refreshed != nil {
		p = refreshed
	}
	if refreshed, rerr := s.refreshProfile(ctx, p); rerr == nil && refreshed != nil {
		p = refreshed
	}
	if refreshed, rerr := s.refreshEnhance(ctx, p); rerr == nil && refreshed != nil {
		p = refreshed
	}
	convs, err := s.Store.ListProjectConversions(ctx, id, 100)
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	convOut := make([]map[string]any, 0, len(convs))
	for i, c := range convs {
		convs[i] = s.backfillSampleRun(ctx, c)
		convOut = append(convOut, s.conversionResponse(convs[i], nil))
	}
	s.addPaymentDocs(ctx, convOut, convs, false) // the Details panel's receipt or invoice
	httpx.WriteOK(w, s.projectResponse(p, convOut))
}

// requireNoActiveConversions blocks archiving while any of the project's
// conversions is still in flight. Archiving never cancels work or touches
// money — the user must wait for (or cancel) the running conversion first.
func (s *Service) requireNoActiveConversions(ctx context.Context, projectID, action string) error {
	convs, err := s.Store.ListProjectConversions(ctx, projectID, 100)
	if err != nil {
		return err
	}
	for _, c := range convs {
		if !store.IsTerminal(c.State) {
			// created (waiting for payment or approval, a card hold
			// included), paid, processing (in line for a GPU or rendering)
			return httpx.Err(http.StatusConflict, "project_has_active_run",
				"This project has a run in progress. Wait for it to finish, or cancel it, before "+action+".")
		}
	}
	return nil
}

// DELETE /v1/projects/{id} — archive (blocked while conversions are active).
func (s *Service) HandleArchiveProject(w http.ResponseWriter, r *http.Request, user *AuthedUser, id string) {
	ctx := r.Context()
	if _, err := s.ownedProject(ctx, user, id); err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	if err := s.requireNoActiveConversions(ctx, id, "archiving"); err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	p, err := s.Store.UpdateProject(ctx, id, func(pp *store.Project) error {
		pp.Archived = true
		return nil
	})
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	httpx.Log(ctx).Info("project archived", "project_id", id, "uid", user.UID)
	httpx.WriteOK(w, s.projectResponse(p, nil))
}

// POST /v1/projects/{id}/profile — start the FREE standalone shot-profiling
// job: the adaptive profiler runs over the analyze proxy + CURRENT cuts and
// its depth script folds into project.scene_profile, so the Stereo page has
// measured per-scene defaults before the first paid render.
func (s *Service) HandleProfileProject(w http.ResponseWriter, r *http.Request, user *AuthedUser, id string) {
	ctx := r.Context()
	p, err := s.ownedProject(ctx, user, id)
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	if err := requireFiles(p); err != nil { // S3D-24
		httpx.WriteErr(ctx, w, err)
		return
	}
	if cerr := s.requireProjectRunnable(ctx, p); cerr != nil { // the sample, and Classic retired for new projects
		httpx.WriteErr(ctx, w, cerr)
		return
	}
	if p.Analyze.State != store.AnalyzeSucceeded || p.Scenes == nil {
		httpx.WriteErr(ctx, w, httpx.ErrConflict("profiling needs a completed analysis"))
		return
	}
	if p.PreviewURL == "" {
		httpx.WriteErr(ctx, w, httpx.ErrConflict("project has no preview proxy to profile"))
		return
	}
	if p.Profile != nil && p.Profile.State == "running" {
		httpx.WriteErr(ctx, w, httpx.ErrConflict("a profiling job is already running"))
		return
	}
	proxyKey, kerr := s.GCS.KeyFromPublicURL(p.PreviewURL)
	if kerr != nil || !s.GCS.InPrefix(proxyKey) {
		httpx.WriteErr(ctx, w, httpx.ErrConflict("preview proxy is not addressable for profiling"))
		return
	}
	cuts := p.Scenes.Cuts
	if cuts == nil {
		cuts = []int{}
	}
	ws, werr := s.projectWorkspace(p)
	if werr != nil {
		httpx.Log(ctx).Error("project workspace", "project_id", id, "err", werr)
		httpx.WriteErr(ctx, w, errWorkspaceUnavailable())
		return
	}
	resp, merr := ws.Modal.SubmitProfile(ctx, map[string]any{
		"input_path": proxyKey,
		"scene_cuts": cuts,
		"notify":     false,
	})
	if merr != nil {
		httpx.Log(ctx).Error("profile submit failed", "project_id", id, "err", merr)
		httpx.WriteErr(ctx, w, httpx.Err(http.StatusBadGateway, "upstream_error",
			"profiling could not be started; try again"))
		return
	}
	updated, uerr := s.Store.UpdateProject(ctx, id, func(pp *store.Project) error {
		pp.Profile = &store.ProfileJob{
			JobID:         resp.JobID,
			State:         "running",
			ScenesVersion: pp.Scenes.Version,
			UpdatedAt:     time.Now().UTC(),
		}
		return nil
	})
	if uerr != nil {
		httpx.WriteErr(ctx, w, uerr)
		return
	}
	httpx.Log(ctx).Info("profile started",
		"project_id", id, "uid", user.UID, "profile_job_id", resp.JobID)
	httpx.WriteOK(w, s.projectResponse(updated, nil))
}

// ------------------------------------------------------------- scene edits

// PATCH /v1/projects/{id}/scenes {cuts: [int], expect_version: int}
func (s *Service) HandleUpdateScenes(w http.ResponseWriter, r *http.Request, user *AuthedUser, id string) {
	ctx := r.Context()
	p, err := s.ownedProject(ctx, user, id)
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	if p.Sample {
		httpx.WriteErr(ctx, w, errSampleProject())
		return
	}
	var req struct {
		Cuts          []int `json:"cuts"`
		ExpectVersion *int  `json:"expect_version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Cuts == nil {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("body needs cuts: [int] (source-frame indices)"))
		return
	}
	if p.Probe == nil {
		httpx.WriteErr(ctx, w, httpx.ErrConflict("analysis has not completed yet"))
		return
	}
	for i, c := range req.Cuts {
		if c <= 0 || c >= p.Probe.NumFrames {
			httpx.WriteErr(ctx, w, httpx.ErrInvalid("cuts must be source-frame indices in (0, num_frames)"))
			return
		}
		if i > 0 && c <= req.Cuts[i-1] {
			httpx.WriteErr(ctx, w, httpx.ErrInvalid("cuts must be strictly increasing"))
			return
		}
	}
	expect := -1
	if req.ExpectVersion != nil {
		expect = *req.ExpectVersion
	}
	updated, err := s.Store.UpdateScenes(ctx, id, req.Cuts, expect)
	if errors.Is(err, store.ErrStateConflict) {
		httpx.WriteErr(ctx, w, httpx.ErrConflict("scene list changed since you loaded it — reload and retry"))
		return
	}
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	httpx.Log(ctx).Info("scenes updated",
		"project_id", id, "uid", user.UID, "version", updated.Scenes.Version, "cuts", len(req.Cuts))
	httpx.WriteOK(w, map[string]any{"scenes": updated.Scenes})
}

// ------------------------------------------------------------- depth upload

// HandleSetProjectDepthMap — POST /v1/projects/{id}/depth-map
// {gcs_key, name?}: register a USER-PROVIDED depth video on the project.
// The file arrives via the standard signed-PUT upload flow (POST
// /v1/uploads); here it is ownership-checked and ffprobe-validated to be
// frame-exact against the source (frames == probe.num_frames — required
// because the pipeline maps depth frame n to source frame n; Modal
// re-verifies against the actual preprocess). Conversions opt in with
// use_uploaded_depth; the depth stage is then skipped and its share
// discounted.
func (s *Service) HandleSetProjectDepthMap(w http.ResponseWriter, r *http.Request, user *AuthedUser, id string) {
	ctx := r.Context()
	p, err := s.ownedProject(ctx, user, id)
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	if err := requireFiles(p); err != nil { // S3D-24
		httpx.WriteErr(ctx, w, err)
		return
	}
	if cerr := s.requireProjectRunnable(ctx, p); cerr != nil { // the sample, and Classic retired for new projects
		httpx.WriteErr(ctx, w, cerr)
		return
	}
	if p.Probe == nil {
		httpx.WriteErr(ctx, w, httpx.ErrConflict(
			"analysis has not completed yet — the depth map is validated against the source frame count"))
		return
	}
	var req struct {
		GCSKey string `json:"gcs_key"`
		Name   string `json:"name"`
	}
	if derr := json.NewDecoder(r.Body).Decode(&req); derr != nil {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("malformed JSON body"))
		return
	}
	if req.GCSKey == "" {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("gcs_key is required (from POST /v1/uploads)"))
		return
	}
	if !s.GCS.InPrefix(req.GCSKey) || !strings.Contains(req.GCSKey, "/users/"+user.UID+"/") {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("gcs_key is not one of your uploads"))
		return
	}
	size, serr := s.GCS.Stat(ctx, req.GCSKey)
	if serr != nil {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("upload not found; PUT the file to the signed URL first"))
		return
	}
	probeURL, uerr := s.GCS.SignedGetURL(req.GCSKey, 10*time.Minute)
	if uerr != nil {
		httpx.WriteErr(ctx, w, uerr)
		return
	}
	media, perr := probe.Video(ctx, probeURL)
	if perr != nil {
		if errors.Is(perr, context.DeadlineExceeded) || errors.Is(perr, context.Canceled) {
			httpx.WriteErr(ctx, w, httpx.ErrServiceBusy())
			return
		}
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("the uploaded depth map is not a decodable video"))
		return
	}
	if media.Frames != p.Probe.NumFrames {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid(fmt.Sprintf(
			"depth map has %d frames but the source has %d — it must be frame-exact "+
				"(full length, source frame rate), like the Depth page's export",
			media.Frames, p.Probe.NumFrames)))
		return
	}
	name := strings.TrimSpace(req.Name)
	if len(name) > 120 {
		name = name[:120]
	}
	updated, err := s.Store.UpdateProject(ctx, id, func(p *store.Project) error {
		p.DepthUpload = &store.DepthUpload{
			GCSKey: req.GCSKey, Name: name,
			Frames: media.Frames, Width: media.Width, Height: media.Height,
			Bytes: size, CreatedAt: time.Now().UTC(),
		}
		return nil
	})
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	httpx.Log(ctx).Info("depth map registered", "project_id", id, "uid", user.UID,
		"gcs_key", req.GCSKey, "frames", media.Frames, "bytes", size)
	httpx.WriteOK(w, s.projectResponse(updated, nil))
}

// HandleDeleteProjectDepthMap — DELETE /v1/projects/{id}/depth-map: forget
// the registered upload (the object itself ages out with the uploads
// bucket lifecycle; nothing references it once unregistered).
func (s *Service) HandleDeleteProjectDepthMap(w http.ResponseWriter, r *http.Request, user *AuthedUser, id string) {
	ctx := r.Context()
	if _, err := s.ownedProject(ctx, user, id); err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	updated, err := s.Store.UpdateProject(ctx, id, func(p *store.Project) error {
		p.DepthUpload = nil
		return nil
	})
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	httpx.Log(ctx).Info("depth map unregistered", "project_id", id, "uid", user.UID)
	httpx.WriteOK(w, s.projectResponse(updated, nil))
}

// ------------------------------------------------------- quotes/conversions

type stepConvReq struct {
	Step           string             `json:"step"`
	Preset         string             `json:"preset"`
	Formats        []string           `json:"formats"`
	Displacement   float64            `json:"displacement"` // legacy knob — rejected on pro steps (use scene_overrides / depth_scale)
	TargetFPS      float64            `json:"target_fps"`
	QuickLook      bool               `json:"quick_look"` // ordered as a Quick look (shown with the run)
	FromFrame      int                `json:"from_frame"`
	ToFrame        int                `json:"to_frame"`
	DepthRes       int                `json:"depth_res"`   // depth inference resolution: multiple of 14 in [140, 2520]
	DepthScale     float64            `json:"depth_scale"` // global scale on the adaptive depth script: [0.3, 1.5]
	Inpaint        string             `json:"inpaint"`     // none | migan | propainter (stereo_preview + production)
	Warp           string             `json:"warp"`        // forward | backward (stereo_preview + production); backward forces inpaint none
	SceneOverrides []sceneOverrideReq `json:"scene_overrides"`
	FromScratch    bool               `json:"from_scratch"` // bypass content-addressed reuse
	// UseUploadedDepth runs against the project's registered depth-map
	// upload (POST .../depth-map) instead of computing depth. Mutually
	// exclusive with depth_res; stereo_preview + production only.
	UseUploadedDepth bool `json:"use_uploaded_depth"`
	// SplitMaxSeconds (production): output files of at most this long,
	// 60-3600 (the web sends 900 when "Split into parts" stays on).
	// Lifelike only until the classic pipeline implements splitting.
	SplitMaxSeconds int `json:"split_max_seconds"`
	// Lifelike only (S3D-49/50): original_eye "left" | "right" | null;
	// foveation "static" | null (behind foveation_enabled; absent = on
	// whenever the size is below the source, explicit null = off).
	OriginalEye *string   `json:"original_eye"`
	Foveation   optString `json:"foveation"`
	// Bitrate (S3D-56, both methods, every step): "auto" (default) |
	// "match_source" | 20 | 40 | 60 | 100 (Mbit/s).
	Bitrate bitrateReq `json:"bitrate"`
	// Express (add-on, pricing 2026-11, Lifelike): first in the GPU line.
	Express bool `json:"express"`
	// Commercial (add-on, owner 2026-11-09, Lifelike): Commercial use, no
	// brand intro.
	Commercial bool `json:"commercial"`
	// Stabilize (add-on, owner 2026-11-10, Lifelike): Smoother motion.
	Stabilize bool `json:"stabilize"`
	// Depth (owner 2026-11-10, Lifelike): "comfortable" | "standard"
	// (default) | "strong", the 3D strength; no price change.
	Depth string `json:"depth"`
	// Quality (web Lifelike, owner 2026-11-07): "standard" (free, the
	// default for web requests) | "high" (+30%) | "master" (+50%).
	Quality string `json:"quality"`
	// web: the request came from our web app (set by the handler).
	web bool
	// Method (quotes only, S3D-14): price the step as if the project used
	// this method, without changing the project — the chooser shows both
	// methods' price and ETA. On conversions it must match the project's.
	Method     string `json:"method"`
	AppVersion string `json:"app_version"`
	Platform   string `json:"platform"`
}

// sceneOverrideReq is a per-scene stereo tweak; `first` is the scene's first
// SOURCE frame (0 or a current scene_cuts value). At least one override key
// (displacement, shot_type, placement) is required.
type sceneOverrideReq struct {
	First        int       `json:"first"`
	Displacement float64   `json:"displacement"`
	ShotType     string    `json:"shot_type"`
	Placement    []float64 `json:"placement"`
	// Passthrough ships the scene as 2D (both eyes = untouched source, no
	// warp/inpaint) — end credits etc. Mutually exclusive with the depth
	// knobs above.
	Passthrough bool `json:"passthrough"`
}

var allowedShotTypes = []string{"close_up", "standard", "dynamic", "wide"}
var allowedInpaint = []string{"none", "migan", "propainter"}
var allowedWarp = []string{"forward", "backward"}

// depth_res rails mirror the Modal API contract exactly.
const (
	minDepthRes   = 140
	maxDepthRes   = 2520
	minDepthScale = 0.3
	maxDepthScale = 1.5
	maxPlacement  = 1.5
)

// depthB200MaxMP mirrors B200_MAX_MP in app/pipelines/video.py. Modal routes
// the depth GPU by WORKING MEGAPIXELS — depth_res² × elongation (elongation =
// long_side / short_side ≥ 1) — and FAILS FAST above the B200 (largest) tier.
// The flat [140, 2520] rail is only valid on near-square aspects; a wide source
// blows past this ceiling at a depth_res the rail otherwise allows (e.g. a
// 2.39:1 source at depth_res 2156 → 11.11 MP). We reject that here so the user
// gets an actionable 4xx instead of an opaque failure from Modal mid-job.
const depthB200MaxMP = 8.5

// depthWorkMP is the depth model's working megapixels for a given depth_res and
// source aspect: depth_res² × (long/short) / 1e6. Keep in lockstep with
// _route_depth_gpu in app/pipelines/video.py.
func depthWorkMP(depthRes, width, height int) float64 {
	long := max(width, height)
	short := max(min(width, height), 1)
	elongation := float64(long) / float64(short)
	return float64(depthRes) * float64(depthRes) * elongation / 1e6
}

// depthContentDims returns the dimensions the depth stage actually works on.
// Preprocess removes letterbox/pillarbox bars before depth runs, and Modal
// enforces the VRAM ceiling on that POST-CROP work file — so a 2.39:1 film
// delivered in a 16:9 container must be validated at 2.39:1, not at the
// container aspect (which passes values Modal then rejects mid-job). Analyze
// stores the detected crop on the project as "W:H:X:Y"; use its W×H when
// parseable, else fall back to the container probe. cropped reports whether
// the crop changed the dims (for the error message).
func depthContentDims(p *store.Project) (width, height int, cropped bool) {
	if p.Probe == nil || p.Probe.Width <= 0 || p.Probe.Height <= 0 {
		return 0, 0, false
	}
	if p.Crop != "" {
		var w, h, x, y int
		if n, err := fmt.Sscanf(p.Crop, "%d:%d:%d:%d", &w, &h, &x, &y); n == 4 && err == nil && w > 0 && h > 0 {
			return w, h, hasBars(p) // a rotated full-frame crop isn't bars
		}
	}
	return p.Probe.Width, p.Probe.Height, false
}

// resolveStepParams clamps the request into a step template. Only fields
// validated here reach Modal (via modalBody). All pro steps run the adaptive
// per-shot profiler upstream (modalBody sets adaptive=true); scene_overrides
// and depth_scale are the user's handles on it.
func resolveStepParams(req *stepConvReq, p *store.Project) (store.Params, *httpx.APIError) {
	if projectMethod(p) == store.MethodLifelike {
		return resolveLifelikeParams(req, p, pricing.DefaultLifelikeEnabled)
	}
	var params store.Params
	if (req.OriginalEye != nil && *req.OriginalEye != "") || req.Foveation.value() != "" {
		return params, httpx.ErrInvalid("original_eye and foveation apply to lifelike projects only")
	}
	if req.SplitMaxSeconds != 0 {
		// The classic pipeline has no split contract yet: refuse rather
		// than deliver one file the user asked to have in parts.
		return params, httpx.Err(http.StatusBadRequest, "split_unsupported",
			"split_max_seconds is not available for classic projects yet")
	}
	switch req.Step {
	case store.StepDepthPreview:
		// The Depth page: pick the FINAL depth resolution here — production
		// reuses the depth artifact when depth_res + fps match. Depth-only:
		// Modal stops after the depth stage (no stereo warp, no encodes) and
		// publishes depth + depth_vis; the UI centers depth_vis.
		params.Preset = "draft"
		params.DepthOnly = true
		params.Formats = []string{} // non-nil: serializes as [] (never null)
		params.Inpaint = "none"
		params.TargetFPS = halfSourceFPS(p)
	case store.StepStereoPreview:
		params.Preset = "1080p"
		params.Formats = []string{"sbs"} // industry-standard preview default
		params.Inpaint = "none"
		params.TargetFPS = halfSourceFPS(p)
	case store.StepProduction:
		params.Preset = "1080p"
		params.Formats = []string{"mvhevc", "half_sbs"}
		params.Inpaint = "propainter"
	default:
		if req.Step == store.StepLifelikePreview {
			return params, errStepForMethod(req.Step, store.MethodClassic)
		}
		return params, httpx.ErrInvalid("step must be depth_preview|stereo_preview|production")
	}
	if req.Preset == "4k" {
		// S3D-12: Classic pro steps stop at 3K (the mobile one-shot keeps
		// 4k for shipped apps).
		return params, httpx.Err(http.StatusBadRequest, "preset_unavailable",
			"4K isn't available for Classic; choose 3K or lower, or switch the project to Lifelike")
	}
	if req.Preset != "" && req.Step != store.StepDepthPreview {
		if !slices.Contains(pricing.ClassicPresets, req.Preset) {
			return params, httpx.ErrInvalid("preset must be one of " + strings.Join(pricing.ClassicPresets, "|"))
		}
		params.Preset = req.Preset
	}
	// An EXPLICIT empty list is a client bug, not "use the default": the
	// user deselected every format, and silently quoting/running the step
	// default would deliver outputs nobody picked. Absent (nil) still means
	// "step default" for API callers.
	if req.Formats != nil && len(req.Formats) == 0 && req.Step != store.StepDepthPreview {
		return params, httpx.ErrInvalid("formats cannot be empty: select at least one output format")
	}
	if len(req.Formats) > 0 && req.Step != store.StepDepthPreview {
		for _, f := range req.Formats {
			if !slices.Contains(allowedFormats, f) {
				return params, httpx.ErrInvalid("unsupported format " + f)
			}
		}
		params.Formats = req.Formats
	}
	// Global displacement is the legacy mobile knob; the pro pipeline's
	// equivalents are scene_overrides[].displacement and depth_scale.
	if req.Displacement != 0 {
		return params, httpx.ErrInvalid("displacement is not a pro-step parameter; use scene_overrides[].displacement or depth_scale")
	}
	if req.DepthRes != 0 {
		if req.DepthRes < minDepthRes || req.DepthRes > maxDepthRes || req.DepthRes%14 != 0 {
			return params, httpx.ErrInvalid(fmt.Sprintf(
				"depth_res %d invalid: must be a multiple of 14 in [%d, %d]", req.DepthRes, minDepthRes, maxDepthRes))
		}
		// Aspect-aware VRAM ceiling: mirror Modal's work_mp = depth_res² ×
		// elongation ≤ B200_MAX_MP. The flat rail above passes wide-aspect
		// values Modal cannot fit; reject them here with the largest depth_res
		// this source's aspect actually allows. Dims are POST-CROP (see
		// depthContentDims): Modal checks the ceiling on the bar-removed work
		// file, so a letterboxed wide film binds at its content aspect.
		if w, h, cropped := depthContentDims(p); w > 0 && h > 0 {
			if mp := depthWorkMP(req.DepthRes, w, h); mp > depthB200MaxMP {
				long := max(w, h)
				short := max(min(w, h), 1)
				elongation := float64(long) / float64(short)
				// max depth_res = floor(sqrt(ceiling / elongation)) rounded down to ×14
				maxRes := int(math.Sqrt(depthB200MaxMP*1e6/elongation)) / 14 * 14
				aspect := fmt.Sprintf("%.2f:1 aspect", elongation)
				if cropped {
					aspect += " after black-bar crop"
				}
				return params, httpx.ErrInvalid(fmt.Sprintf(
					"depth_res %d too high for this source: %.2f MP/frame (%s) exceeds the GPU VRAM ceiling (~%.1f MP). Lower depth_res to at most %d.",
					req.DepthRes, mp, aspect, depthB200MaxMP, maxRes))
			}
		}
		params.DepthRes = req.DepthRes
	}
	if req.Inpaint != "" {
		if !slices.Contains(allowedInpaint, req.Inpaint) {
			return params, httpx.ErrInvalid("inpaint must be none|migan|propainter")
		}
		if req.Step == store.StepDepthPreview && req.Inpaint != "none" {
			return params, httpx.ErrInvalid("inpaint is fixed to none for depth_preview")
		}
		params.Inpaint = req.Inpaint
	}
	if req.Warp != "" {
		if !slices.Contains(allowedWarp, req.Warp) {
			return params, httpx.ErrInvalid("warp must be forward|backward")
		}
		if req.Step == store.StepDepthPreview {
			return params, httpx.ErrInvalid("warp applies to stereo_preview and production only")
		}
		if req.Warp == "backward" {
			// A gather warp opens no disocclusion holes, so there is nothing
			// for an inpaint pass to fill (Modal rejects the pairing). An
			// EXPLICIT inpaint=propainter is a contradiction; an absent one
			// (or the step's propainter default) resolves to none.
			if req.Inpaint != "" && req.Inpaint != "none" {
				return params, httpx.ErrInvalid("warp backward cannot be combined with inpaint " + req.Inpaint + " (a gather warp has no gaps to fill; use inpaint none)")
			}
			params.Inpaint = "none"
		}
		params.Warp = req.Warp
	}
	if req.Warp == "" && req.Inpaint == "" &&
		(req.Step == store.StepStereoPreview || req.Step == store.StepProduction) {
		// S3D-29: Classic's default edge style is the backward warp
		// ("Stretched"); an explicit inpaint (propainter, migan, none)
		// keeps the forward warp it implies, as before.
		params.Warp, params.Inpaint = "backward", "none"
	}
	if req.DepthScale != 0 {
		if req.Step == store.StepDepthPreview {
			return params, httpx.ErrInvalid("depth_scale applies to stereo_preview and production only")
		}
		if req.DepthScale < minDepthScale || req.DepthScale > maxDepthScale {
			return params, httpx.ErrInvalid(fmt.Sprintf(
				"depth_scale %g invalid: must be in [%g, %g]", req.DepthScale, minDepthScale, maxDepthScale))
		}
		params.DepthScale = req.DepthScale
	}
	if len(req.SceneOverrides) > 0 {
		if p.Scenes == nil {
			return params, httpx.ErrInvalid("scene_overrides need a completed analysis (project has no scene list yet)")
		}
		overrides, oerr := validateSceneOverrides(req.SceneOverrides, p.Scenes.Cuts)
		if oerr != nil {
			return params, oerr
		}
		// depth_preview accepts PASSTHROUGH-ONLY overrides: a passthrough
		// scene ships as 2D, so Modal skips its AI depth pass and writes
		// black depth. The depth knobs (displacement/shot_type/placement)
		// style the stereo warp and are meaningless on the depth step.
		if req.Step == store.StepDepthPreview {
			for i, o := range overrides {
				if !o.Passthrough {
					return params, httpx.ErrInvalid(fmt.Sprintf(
						"scene_overrides[%d]: depth_preview accepts passthrough only; displacement/shot_type/placement apply to stereo_preview and production", i))
				}
			}
		}
		params.SceneOverrides = overrides
	}
	// 0.1% tolerance so a client sending "23.98" for a 23.976 source passes
	if req.TargetFPS < 0 || req.TargetFPS > maxTargetFPS(p)*1.001 {
		return params, httpx.ErrInvalid("target_fps cannot exceed the source frame rate")
	}
	if req.TargetFPS > 0 {
		params.TargetFPS = req.TargetFPS
	}
	if req.Step == store.StepProduction && req.TargetFPS == 0 {
		params.TargetFPS = 0 // full source fps
	}
	if req.FromFrame < 0 || req.ToFrame < 0 ||
		(req.ToFrame > 0 && req.ToFrame <= req.FromFrame) ||
		(p.Probe != nil && req.FromFrame >= p.Probe.NumFrames) {
		return params, httpx.ErrInvalid("invalid trim range: need 0 <= from_frame < to_frame <= num_frames")
	}
	params.FromFrame, params.ToFrame = req.FromFrame, req.ToFrame
	params.SkipReuse = req.FromScratch
	if p.Scenes != nil {
		params.SceneCuts = p.Scenes.Cuts
	}
	if berr := applyBitrate(&params, req.Bitrate, p); berr != nil {
		return params, berr
	}
	if req.UseUploadedDepth {
		if req.Step == store.StepDepthPreview {
			return params, httpx.ErrInvalid(
				"use_uploaded_depth applies to stereo_preview and production (depth_preview computes the depth map)")
		}
		if req.DepthRes != 0 {
			return params, httpx.ErrInvalid(
				"use_uploaded_depth and depth_res are mutually exclusive — the uploaded depth map replaces the depth pass")
		}
		if p.DepthUpload == nil {
			return params, httpx.ErrInvalid(
				"no uploaded depth map on this project; upload one via POST /v1/projects/{id}/depth-map first")
		}
		if params.FromFrame != 0 || params.ToFrame != 0 {
			return params, httpx.ErrInvalid(
				"use_uploaded_depth does not support trimming — the uploaded depth map is frame-exact against the full source")
		}
		// The upload was validated frame-exact against the FULL source frame
		// count, so the run must render every source frame: clear the preview
		// half-rate default (0 = no decimation, Modal runs at the source
		// rate). The quote prices the full rate via EffectiveFPS.
		params.TargetFPS = 0
		params.DepthSource = p.DepthUpload.GCSKey
	}
	return params, nil
}

// validateSceneOverrides checks each override against the project's CURRENT
// scene cuts. Error messages carry the failing index/value so a support
// ticket quoting the response is diagnosable without a repro.
func validateSceneOverrides(reqs []sceneOverrideReq, cuts []int) ([]store.SceneOverride, *httpx.APIError) {
	out := make([]store.SceneOverride, 0, len(reqs))
	prev := -1
	for i, o := range reqs {
		if o.First != 0 && !slices.Contains(cuts, o.First) {
			return nil, httpx.ErrInvalid(fmt.Sprintf(
				"scene_overrides[%d].first=%d is not a scene start: must be 0 or one of the project's current scene cuts", i, o.First))
		}
		if o.First <= prev {
			return nil, httpx.ErrInvalid(fmt.Sprintf(
				"scene_overrides[%d].first=%d: firsts must be strictly increasing", i, o.First))
		}
		prev = o.First
		so := store.SceneOverride{First: o.First}
		hasKey := false
		if o.Displacement != 0 {
			if o.Displacement < 0 || o.Displacement > maxDisplacement {
				return nil, httpx.ErrInvalid(fmt.Sprintf(
					"scene_overrides[%d].displacement=%g invalid: must be in (0, %g]", i, o.Displacement, maxDisplacement))
			}
			so.Displacement = o.Displacement
			hasKey = true
		}
		if o.ShotType != "" {
			if !slices.Contains(allowedShotTypes, o.ShotType) {
				return nil, httpx.ErrInvalid(fmt.Sprintf(
					"scene_overrides[%d].shot_type=%q invalid: must be %s", i, o.ShotType, strings.Join(allowedShotTypes, "|")))
			}
			so.ShotType = o.ShotType
			hasKey = true
		}
		if o.Placement != nil {
			if len(o.Placement) != 2 || o.Placement[0] >= o.Placement[1] ||
				o.Placement[0] < -maxPlacement || o.Placement[1] > maxPlacement {
				return nil, httpx.ErrInvalid(fmt.Sprintf(
					"scene_overrides[%d].placement invalid: need [far, near] with -%g <= far < near <= %g", i, maxPlacement, maxPlacement))
			}
			so.Placement = o.Placement
			hasKey = true
		}
		if o.Passthrough {
			if hasKey {
				return nil, httpx.ErrInvalid(fmt.Sprintf(
					"scene_overrides[%d]: passthrough cannot be combined with displacement, shot_type, or placement", i))
			}
			so.Passthrough = true
			hasKey = true
		}
		if !hasKey {
			return nil, httpx.ErrInvalid(fmt.Sprintf(
				"scene_overrides[%d] has no override keys: need at least one of displacement, shot_type, placement, passthrough", i))
		}
		out = append(out, so)
	}
	return out, nil
}

// quoteStep prices a step for a project, returning the quote plus which
// reuse discounts applied. peekCredit previews the analyze credit without
// consuming it (quote endpoint); creditCents applies an already-consumed
// amount (conversion create).
func (s *Service) quoteStep(ctx context.Context, p *store.Project, params store.Params,
	step string, creditCents int64) (*store.Quote, []string, *httpx.APIError) {
	if p.Probe == nil {
		return nil, nil, httpx.ErrConflict("analysis has not completed yet")
	}
	billable, berr := billableSeconds(p.Probe.NumFrames, p.Probe.FPS, params.FromFrame, params.ToFrame)
	if berr != nil {
		return nil, nil, berr
	}
	if projectMethod(p) == store.MethodLifelike {
		// Lifelike's own table at the quality's price row, no Classic
		// knobs, nothing reused (pricing.QuoteLifelike).
		in := s.stepQuoteInputs(p, params, step, billable)
		in.Preset = pricePreset(params)
		in.Foveated = params.Foveation != "" && params.Preset != foveationIncludedPreset // included at 1080p
		in.CreditCents = creditCents
		at, alt := quoteTierOverride(ctx)
		if !alt {
			at = s.accountTier(ctx, p.UID)
		}
		in.Pro, in.Tier = at.Tier != "", at.Tier
		in.Master, in.Express = params.Bitrate == bitrateMaster && params.OutputQuality == "", params.Express
		in.Quality = params.OutputQuality                              // high +30% / master +50%, one per run
		in.CommercialIncluded = at.Plan.CommercialIncluded(time.Now()) // grandfathered Business/Studio
		in.Commercial = params.Commercial || in.CommercialIncluded
		in.Stabilize = params.Stabilize
		in.Web, in.OutputPreset = params.Web, params.Preset // the launch offer: web only, by output preset
		if step == store.StepLifelikePreview {
			in.Units = s.Pricing.Rates(ctx).PreviewUnits(in.Preset, billable, in.SourceFPS, in.EffectiveFPS)
			// a Commercial use or Smoother motion preview is paid (owner
			// 2026-11-09/10), unless the plan still includes Commercial use
			paidAddOn := (in.Commercial && !in.CommercialIncluded) || in.Stabilize
			in.FreePreview = !alt && !paidAddOn && allowFree(ctx) && s.freePreviewStatus(ctx, p.UID, at, in.Units).Free
		}
		q, err := s.Pricing.QuoteLifelike(ctx, in)
		if err != nil {
			return nil, nil, httpx.ErrInvalid(err.Error())
		}
		return &store.Quote{
			AmountCents: q.AmountCents, Currency: q.Currency,
			RateVersion: q.RateVersion, Breakdown: q.Breakdown,
		}, []string{}, nil
	}
	// Reuse discount (production + stereo_preview, unless from-scratch): ask
	// Modal's content-addressed cache whether prior artifacts match these
	// params. Stereo previews reuse the Depth page's artifact exactly like
	// production does (the web sends the depth run's depth_res), so their
	// quotes discount it too — the pipeline genuinely skips that compute.
	// A USER-UPLOADED depth map (params.DepthSource) skips the depth stage
	// outright, so its depth discount is unconditional — no lookup needed.
	// Non-nil so reuse_stages serializes as [] (never null) in responses.
	reuseStages := []string{}
	if (step == store.StepProduction || step == store.StepStereoPreview) && !params.SkipReuse {
		if params.DepthSource != "" {
			reuseStages = append(reuseStages, "depth")
		}
		var lookup *modalapi.ReuseLookup
		ws, err := s.projectWorkspace(p)
		if err == nil {
			lookup, err = ws.Modal.LookupReuse(ctx, s.reuseLookupBody(p, params))
		}
		if err != nil {
			httpx.Log(ctx).Warn("reuse lookup failed (quoting full price)", "project_id", p.ID, "err", err)
		} else {
			if lookup.Depth.Cached && params.DepthSource == "" {
				reuseStages = append(reuseStages, "depth")
			}
			if lookup.Preprocess.Cached {
				reuseStages = append(reuseStages, "preprocess")
			}
		}
	}
	in := s.stepQuoteInputs(p, params, step, billable)
	in.ReuseStages = reuseStages
	in.CreditCents = creditCents
	at := s.accountTier(ctx, p.UID)
	in.Pro, in.Tier, in.Master = at.Tier != "", at.Tier, params.Bitrate == bitrateMaster
	q, err := s.Pricing.QuoteStep(ctx, in)
	if err != nil {
		return nil, nil, httpx.ErrInvalid(err.Error())
	}
	q.Breakdown["method"] = store.MethodClassic
	return &store.Quote{
		AmountCents: q.AmountCents, Currency: q.Currency,
		RateVersion: q.RateVersion, Breakdown: q.Breakdown,
	}, reuseStages, nil
}

// stepQuoteInputs assembles the shape-knobs QuoteStep/EstimateStepETA price
// on: POST-CROP content dims (the depth stage works on the bar-removed
// frame, so a letterboxed 2.39:1 film prices at 2.39:1 — same dims the VRAM
// rail validates) and the effective frame rate the job renders at
// (target_fps, else the source rate).
func (s *Service) stepQuoteInputs(p *store.Project, params store.Params, step string, billable float64) pricing.StepInputs {
	in := pricing.StepInputs{
		Step:      step,
		Preset:    params.Preset,
		BillableS: billable,
		DepthRes:  params.DepthRes,
		Inpaint:   params.Inpaint,
	}
	if params.DepthSource != "" {
		// user-uploaded depth: no depth inference runs, so no resolution
		// factor applies (the depth-share discount rides ReuseStages)
		in.DepthRes = 0
	} else if in.DepthRes == 0 {
		in.DepthRes = pricing.PresetInputSize[params.Preset] // 0 stays 0 for unknown presets
	}
	if w, h, _ := depthContentDims(p); w > 0 && h > 0 {
		in.ContentWidth, in.ContentHeight = w, h
	}
	if p.Probe != nil {
		in.SourceFPS = p.Probe.FPS // the rate billableSeconds counted at
	}
	in.EffectiveFPS = params.TargetFPS
	if in.EffectiveFPS <= 0 && p.Probe != nil {
		in.EffectiveFPS = p.Probe.PricingFPS() // VFR: the counted rate when higher
	}
	return in
}

// reuseLookupBody mirrors modalBody's key-affecting fields for /v1/reuse/lookup.
// depth_res + adaptive shape the depth artifact key (the whole point of the
// Depth page: production reuses the depth pass when depth_res/fps match).
func (s *Service) reuseLookupBody(p *store.Project, params store.Params) map[string]any {
	body := map[string]any{"input_path": p.Source.GCSKey, "preset": params.Preset, "adaptive": true}
	// scene_cuts is part of the depth reuse key ("user" cuts vs "auto"
	// detection are distinct artifacts) — the lookup must mirror the submit
	// body exactly or the depth discount never fires. Always sent, [] means
	// one scene; nil would marshal to null (= absent) and key as "auto".
	cuts := params.SceneCuts
	if cuts == nil {
		cuts = []int{}
	}
	body["scene_cuts"] = cuts
	// scene_overrides too: the passthrough subset is part of the depth key
	// (passthrough scenes carry BLACK depth — a different passthrough set
	// is a different artifact), so omitting it here would misprice the
	// depth discount whenever any scene is 2D.
	if len(params.SceneOverrides) > 0 {
		body["scene_overrides"] = encodeSceneOverrides(params.SceneOverrides)
	}
	if params.DepthRes > 0 {
		body["depth_res"] = params.DepthRes
	}
	if params.TargetFPS > 0 {
		body["target_fps"] = params.TargetFPS
	}
	if params.FromFrame > 0 {
		body["from_frame"] = params.FromFrame
	}
	if params.ToFrame > 0 {
		body["to_frame"] = params.ToFrame
	}
	return body
}

// POST /v1/projects/{id}/quotes — price a step without committing anything.
func (s *Service) HandleQuoteStep(w http.ResponseWriter, r *http.Request, user *AuthedUser, id string) {
	ctx := r.Context()
	p, err := s.ownedProject(ctx, user, id)
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	if err := requireFiles(p); err != nil { // S3D-24
		httpx.WriteErr(ctx, w, err)
		return
	}
	if cerr := s.requireProjectRunnable(ctx, p); cerr != nil { // the sample, and Classic retired for new projects
		httpx.WriteErr(ctx, w, cerr)
		return
	}
	var req stepConvReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("malformed JSON body"))
		return
	}
	req.web = s.webClient(r)
	if req.Method != "" && req.Method != projectMethod(p) {
		// What-if quote under the other method: validated and priced by
		// that method's rules on a copy; the project is not touched.
		if _, merr := s.resolveMethodFor(req.Method, s.lifelikeIn(p)); merr != nil {
			httpx.WriteErr(ctx, w, merr)
			return
		}
		whatIf := *p
		whatIf.Method = req.Method
		p = &whatIf
	}
	params, perr := s.resolveParams(ctx, &req, p)
	if perr != nil {
		httpx.WriteErr(ctx, w, perr)
		return
	}
	method := projectMethod(p)
	rates := s.Pricing.Rates(ctx)
	if serr := methodSourceError(rates, p, method); serr != nil {
		httpx.WriteErr(ctx, w, serr)
		return
	}
	// Preview the credit without consuming it.
	credit := int64(0)
	if p.Analyze.State == store.AnalyzeSucceeded && p.Analyze.CreditConsumedBy == "" {
		credit = p.Analyze.CreditCents
	}
	quote, reuseStages, qerr := s.quoteStep(ctx, p, params, req.Step, credit)
	if qerr != nil {
		httpx.WriteErr(ctx, w, qerr)
		return
	}
	if quote.Breakdown["commercial_included"] == true { // as the run will record it
		params.Commercial, params.CommercialIncluded = true, true
	}
	resp := map[string]any{
		"step":          req.Step,
		"method":        method,
		"params":        params,
		"quote":         quote,
		"reuse_stages":  reuseStages,
		"charge_timing": chargeTiming(rates, quote.AmountCents),
		"fps":           s.fpsInfo(ctx, p, params),
	}
	if qv := s.qualityView(ctx, params, billableOr0(p, params)); qv != nil {
		resp["quality"] = qv // {tier, mbps, max_mbps?, approx, bit_depth?, estimated_size_bytes, price_pct, label}
	}
	if fv := foveationView(p, params, method); fv != nil {
		resp["foveation"] = fv // {applied, included, reason?}: "Foveated Detail · included" at 1080p
	}
	if alt := s.altPrices(ctx, p, params, req.Step, credit); alt != nil {
		resp["alt_prices"] = alt // the same run at Pro, Business and Studio
	}
	// C1 for this account and amount (spec v6 F): after | precharge |
	// paynow | china, with why the sheet is needed; charge_timing follows.
	cust, _ := s.Store.GetCustomer(ctx, user.UID)
	flow, reason := decideFlow(cust, quote.AmountCents, rates.PrechargeThreshold(), chinaMode(r), rates.DeferredPaymentsEnabled)
	// v7 N5: the balance comes first when it covers the quote (or a
	// reload will); the block tells the UI whether to offer Add funds.
	if plan := s.planBalance(ctx, user.UID, cust, quote.AmountCents); plan.Exists {
		resp["balance"] = plan.quoteJSON()
		if plan.Use && (cust == nil || !cust.UnderReview) {
			flow, reason = store.FlowBalance, ""
		}
	}
	// Credit and balance first: the part they cover and the card's rest.
	if split := s.paySplit(ctx, user.UID, cust, quote.AmountCents, flow); split != nil {
		resp["pay_split"] = split
	}
	resp["payment_flow"] = flow
	if reason != "" {
		resp["pay_now_reason"] = reason
	}
	if flow == store.FlowPayNow { // BUX-20: the card's part, paid with one tap when allowed (null otherwise)
		card := quote.AmountCents
		if split, _ := resp["pay_split"].(map[string]any); split != nil {
			if c, ok := split["card_cents"].(int64); ok {
				card = c
			}
		}
		resp["one_tap"] = s.oneTapOffer(ctx, user.UID, cust, card, chinaMode(r))
	}
	if l := s.limitsFor(ctx, user.UID); l.Limited {
		resp["limits"] = l.JSON() // B14
	}
	// Pricing 2026-11: the tier the price is at, and free previews left.
	if rates.TierPricing {
		at := s.accountTier(ctx, user.UID)
		resp["tier"] = at.Tier
		if at.Tier != "" {
			resp["tier_label"] = tierLabel(at.Tier)
		}
		units := 0
		if req.Step == store.StepLifelikePreview {
			units = s.Pricing.Rates(ctx).PreviewUnits(pricePreset(params), billableOr0(p, params), probeFPS(p), effectiveFPS(p, params))
		}
		if rates.FreePreviewsEnabled {
			fp := s.freePreviewStatus(ctx, user.UID, at, units)
			if req.Step == store.StepLifelikePreview && quote.Breakdown["free_preview"] != true {
				fp.Free = false // a paid Commercial use / Smoother motion preview (owner 2026-11-09/10)
			}
			resp["free_previews"] = fp.JSON()
		}
		if d, ok := quote.Breakdown["discount"].(map[string]any); ok && d != nil {
			resp["discount"] = d // one line: {kind: tier|bulk, tier?, cents, pct}
		}
		if quote.AmountCents == 0 && quote.Breakdown["free_preview"] == true {
			resp["payment_flow"], resp["charge_timing"] = store.FlowFreePreview, "before"
			delete(resp, "pay_now_reason")
		}
	}
	if flow != store.FlowAfter {
		resp["charge_timing"] = "before"
	} else {
		resp["charge_timing"] = "after"
	}
	// S3D-67: whether the account holds SVS Pro, and the Pro line when
	// this step gets it (full runs, not previews).
	resp["pro"] = quote.Breakdown["pro"] == true
	if cents, _ := quote.Breakdown["pro_discount_cents"].(int64); cents > 0 {
		resp["pro_discount"] = map[string]any{"pct": quote.Breakdown["pro_discount_pct"], "cents": cents}
	}
	// Pre-run wall-clock estimate for the same knobs the quote priced, and
	// the output's length (Deliver offers "Split into parts" past 15 min).
	if billable, berr := billableSeconds(p.Probe.NumFrames, p.Probe.FPS, params.FromFrame, params.ToFrame); berr == nil {
		resp["eta_seconds"] = s.stepETA(ctx, p, params, req.Step, method, reuseStages)
		if method == store.MethodLifelike && req.Step != store.StepLifelikePreview {
			// Express on Lifelike: 8 GPUs and first in line. Planning (~40-70 s)
			// and the encode (~100 s) don't shrink, so it saves about a minute
			// on a 60 s clip and halves only clips of 3 min and more; an
			// Express job may still wait up to max_wait_seconds for a running
			// standard piece to finish.
			std, exp := params, params
			std.Express, exp.Express = false, true
			resp["express_eta"] = map[string]any{
				"eta_seconds":          s.stepETA(ctx, p, exp, req.Step, method, reuseStages),
				"standard_eta_seconds": s.stepETA(ctx, p, std, req.Step, method, reuseStages),
				"max_wait_seconds":     rates.ExpressMaxWaitS(),
			}
		}
		resp["output_seconds"] = math.Round(billable*100) / 100
		resp["split_suggested"] = req.Step == store.StepProduction && billable > splitSuggestSeconds
		if size := estimatedSizeBytes(params, billable); size > 0 {
			resp["estimated_size_bytes"] = size // per file, at the chosen bitrate
		}
	}
	if method == store.MethodLifelike {
		resp["output_short_side"] = outputShortSide(p, params)
		if w, h := outputDims(p, params); w > 0 {
			// per eye, displayed pixels: the picture inside the bars when
			// the run takes them off (BL-03)
			resp["output_width"], resp["output_height"] = w, h
			resp["remove_bars"] = params.RemoveBars
		}
		resp["original_eye_required"] = presetOutputHeight[params.Preset] > originalEyeAboveShortSide
		resp["qualities"] = lifelikeQualities(p, rates.EnabledLifelikePresets())
	}
	httpx.WriteOK(w, resp)
}

// POST /v1/projects/{id}/conversions — create a paid step conversion.
// Pay-as-you-go: billing is verified up front (402 with no_payment_method /
// billing_overdue otherwise), the job starts immediately, and the saved card
// is charged the quoted amount only when the conversion succeeds. There is
// no client-side payment confirmation step.
func (s *Service) HandleCreateStepConversion(w http.ResponseWriter, r *http.Request, user *AuthedUser, id string) {
	ctx := r.Context()
	p, err := s.ownedProject(ctx, user, id)
	if err != nil {
		httpx.WriteErr(ctx, w, err)
		return
	}
	if err := requireFiles(p); err != nil { // S3D-24
		httpx.WriteErr(ctx, w, err)
		return
	}
	if cerr := s.requireProjectRunnable(ctx, p); cerr != nil { // the sample, and Classic retired for new projects
		httpx.WriteErr(ctx, w, cerr)
		return
	}
	if eerr := requireEnhanceSettled(p); eerr != nil {
		httpx.WriteErr(ctx, w, eerr)
		return
	}
	p = s.noteProjectUse(ctx, p, false) // starting a run is a use (S3D-24)
	idemKey := r.Header.Get("Idempotency-Key")
	if idemKey != "" {
		prior, ferr := s.Store.FindByIdemKey(ctx, user.UID, idemKey)
		if ferr != nil && !errors.Is(ferr, store.ErrNotFound) {
			httpx.WriteErr(ctx, w, ferr)
			return
		}
		if ferr == nil {
			if s.replayPayFirst(ctx, w, user, prior, payContextOf(r)) {
				return
			}
			// Replays of a hold still awaiting 3DS re-serve the same billing
			// material (client_secret is stored on the record).
			httpx.WriteOK(w, s.conversionResponse(prior, nil))
			return
		}
		if prior, gerr := s.Store.GetConversion(ctx, s.idempotentConversionID(user.UID, idemKey)); gerr == nil && prior.UID == user.UID {
			if s.replayPayFirst(ctx, w, user, prior, payContextOf(r)) {
				return
			}
			httpx.WriteOK(w, s.conversionResponse(prior, nil)) // P3
			return
		}
	}

	var req stepConvReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteErr(ctx, w, httpx.ErrInvalid("malformed JSON body"))
		return
	}
	req.web = s.webClient(r)
	if req.Method != "" && req.Method != projectMethod(p) {
		httpx.WriteErr(ctx, w, httpx.Err(http.StatusConflict, "method_mismatch",
			"this project uses "+projectMethod(p)+"; switch the project's method first"))
		return
	}
	if ferr := s.requireFPSChoice(ctx, r, p, req.TargetFPS); ferr != nil {
		httpx.WriteErr(ctx, w, ferr)
		return
	}
	params, perr := s.resolveParams(ctx, &req, p)
	if perr != nil {
		httpx.WriteErr(ctx, w, perr)
		return
	}
	method := projectMethod(p)
	if method == store.MethodLifelike {
		// a grandfathered Business/Studio plan: every run is Commercial use,
		// at no charge (owner 2026-11-09)
		if at := s.accountTier(ctx, user.UID); at.Plan.CommercialIncluded(time.Now()) {
			params.Commercial, params.CommercialIncluded = true, true
		}
		s.applyIntro(ctx, r, user.UID, req.Step, &params) // BL-25, after pricing inputs are fixed
	}
	if method == store.MethodLifelike && !s.lifelikeIn(p) {
		httpx.WriteErr(ctx, w, errMethodUnavailable())
		return
	}
	if serr := methodSourceError(s.Pricing.Rates(ctx), p, method); serr != nil {
		httpx.WriteErr(ctx, w, serr)
		return
	}
	// Billing gate BEFORE any commitment: a saved card and no outstanding
	// failed charge, or the step never starts.
	cust, berr := s.requireRunnable(ctx, user)
	if berr != nil {
		httpx.WriteErr(ctx, w, berr)
		return
	}
	rates := s.Pricing.Rates(ctx)
	if n, cerr := s.Store.CountActiveForUser(ctx, user.UID); cerr != nil {
		httpx.WriteErr(ctx, w, cerr)
		return
	} else if limit := s.maxActiveFor(ctx, user.UID, rates.MaxActivePerUser); n >= limit {
		httpx.WriteErr(ctx, w, httpx.ErrTooManyActive(limit))
		return
	}

	convID := s.idempotentConversionID(user.UID, idemKey) // P3: one run per key, even racing
	// Consume the analyze credit atomically for THIS conversion; every
	// failure path from here restores it.
	credit, cerr := s.Store.ConsumeAnalyzeCredit(ctx, p.ID, convID)
	if cerr != nil {
		httpx.WriteErr(ctx, w, cerr)
		return
	}
	conv := &store.Conversion{
		ID: convID, UID: user.UID, Env: s.Cfg.Env, Kind: "video",
		ProjectID: p.ID, Step: req.Step, Method: method,
		Workspace: s.workspaceID(p.Workspace), // S3D-40: runs where the project lives
		Client:    store.Client{AppVersion: req.AppVersion, Platform: req.Platform},
		Source: store.Source{
			GCSKey: p.Source.GCSKey, Bytes: p.Source.Bytes,
			DurationS: probeDuration(p), Frames: probeFrames(p),
			FPS: probeFPS(p), Width: probeWidth(p), Height: probeHeight(p),
			PricingFPS: p.Probe.PricingFPS(),
		},
		Params:  params,
		IdemKey: idemKey,
	}
	stampScenes(conv, p)
	quote, reuseStages, qerr := s.quoteStep(ctx, p, params, req.Step, credit)
	if qerr != nil {
		s.restoreCredit(ctx, conv)
		httpx.WriteErr(ctx, w, qerr)
		return
	}
	conv.Quote = *quote
	// The same pre-run estimate the quote showed; overdue runs are judged
	// against it.
	conv.Support.ExpectedSeconds = s.stepETA(ctx, p, params, req.Step, method, reuseStages)

	// Pricing 2026-11: a preview quoted free takes its free previews now;
	// if they ran out meanwhile, it is priced like any run.
	if conv.Quote.Breakdown["free_preview"] == true {
		if s.consumeFreePreview(ctx, conv) {
			conv.State, conv.PaymentFlow = store.StatePaid, store.FlowFreePreview
			conv.Stripe = store.Stripe{CustomerID: cust.StripeCustomerID, Mode: store.BillingModeFreePreview}
			s.createAndSubmit(ctx, w, user, conv, func() {
				s.Store.GiveBackFreePreview(ctx, conv.UID, conv.FreePreview)
				s.restoreCredit(ctx, conv)
			})
			return
		}
		requote, _, qerr := s.quoteStep(withoutFree(ctx), p, params, req.Step, credit)
		if qerr != nil {
			s.restoreCredit(ctx, conv)
			httpx.WriteErr(ctx, w, qerr)
			return
		}
		conv.Quote = *requote
	}

	s.finalizeStepBilled(ctx, w, user, cust, conv, func() { s.restoreCredit(ctx, conv) }, payContextOf(r))
}

// finalizeAutoBilled bills the MOBILE one-shot flow's paid conversions
// (pro steps use finalizeStepBilled's pre-charge since 2026-11-03): the
// threshold hybrid — an off-session hold (with its 3DS/decline branches)
// for quotes at or above holdThreshold (lifted by the account's tier),
// plain charge-on-success mode below — then the record write and the
// inline Modal submit. Writes the HTTP response on every path. “restore“
// undoes any resource consumed before billing (a no-op for this flow).
func (s *Service) finalizeAutoBilled(ctx context.Context, w http.ResponseWriter,
	user *AuthedUser, cust *store.Customer, conv *store.Conversion, restore func()) {
	// Threshold hybrid: expensive runs get an off-session hold up front (the
	// bank re-approves the money BEFORE GPU spend; capture on success), cheap
	// runs skip the hold and charge the saved card on success.
	if conv.Quote.AmountCents >= s.holdThreshold(ctx, cust, conv.ProjectID != "") {
		conv.Stripe = store.Stripe{CustomerID: cust.StripeCustomerID, Mode: store.BillingModeAutoHold}
		pi, herr := s.Stripe.CreateOffSessionHold(cust.StripeCustomerID, cust.DefaultPaymentMethod,
			conv.Quote.AmountCents, conv.Quote.Currency, stripex.Job{
				Web:          conv.ProjectID != "",
				ConversionID: conv.ID,
				UID:          user.UID,
				Description:  piDescription(conv),
				Metadata:     s.jobMetadata(ctx, conv),
				ReceiptEmail: user.Email,
			})
		if herr != nil {
			fail := stripex.ClassifyChargeError(herr)
			if fail.NeedsAction && fail.PaymentIntentID != "" {
				// Bank wants 3DS. Persist the record at "created" carrying the
				// PI; the client confirms with the saved card and the
				// amount_capturable_updated webhook flips it to paid.
				conv.State = store.StateCreated
				conv.Stripe.PaymentIntentID = fail.PaymentIntentID
				if got, gerr := s.Stripe.GetPaymentIntent(fail.PaymentIntentID); gerr == nil {
					conv.Stripe.ClientSecret = got.ClientSecret
				}
				if err := s.Store.CreateConversion(ctx, conv); err != nil {
					if errors.Is(err, store.ErrAlreadyExists) {
						// P3: the racing twin owns this keyed hold — keep it.
						s.replayConversion(ctx, w, user, conv.ID)
						return
					}
					_ = s.Stripe.CancelHold(fail.PaymentIntentID)
					restore()
					httpx.WriteErr(ctx, w, err)
					return
				}
				httpx.Log(ctx).Info("hold requires authentication",
					"conversion_id", conv.ID, "uid", user.UID, "payment_intent", fail.PaymentIntentID)
				httpx.WriteOK(w, s.conversionResponse(conv, nil))
				return
			}
			restore()
			if fail.Transient {
				httpx.Log(ctx).Error("stripe hold failed", "conversion_id", conv.ID, "err", herr)
				httpx.WriteErr(ctx, w, httpx.Err(http.StatusBadGateway, "payment_error",
					"could not reserve the payment; try again"))
				return
			}
			httpx.Log(ctx).Info("hold declined",
				"conversion_id", conv.ID, "uid", user.UID, "code", fail.Code)
			httpx.WriteErr(ctx, w, httpx.Err(http.StatusPaymentRequired, "card_declined",
				"your payment method declined the payment hold — update your payment method and retry"))
			return
		}
		if pi.Status == stripe.PaymentIntentStatusRequiresAction ||
			pi.Status == stripe.PaymentIntentStatusRequiresConfirmation {
			// Defensive: some flows return the PI in requires_action without
			// raising authentication_required.
			conv.State = store.StateCreated
			conv.Stripe.PaymentIntentID = pi.ID
			conv.Stripe.ClientSecret = pi.ClientSecret
		} else {
			conv.State = store.StatePaid
			conv.Stripe.PaymentIntentID = pi.ID
			conv.Stripe.PIStatus = string(pi.Status)
		}
	} else {
		// Enters at "paid": billing verified, cleared for submission (no
		// client payment confirmation step in auto mode).
		conv.State = store.StatePaid
		conv.Stripe = store.Stripe{CustomerID: cust.StripeCustomerID, Mode: store.BillingModeAuto}
	}
	s.createAndSubmit(ctx, w, user, conv, func() {
		if conv.Stripe.PaymentIntentID != "" {
			_ = s.Stripe.CancelHold(conv.Stripe.PaymentIntentID)
		}
		restore()
	})
}

// createAndSubmit writes the billed conversion record and submits it
// inline, answering the HTTP request. undo releases whatever billing
// placed before a failed write.
func (s *Service) createAndSubmit(ctx context.Context, w http.ResponseWriter,
	user *AuthedUser, conv *store.Conversion, undo func()) {
	if err := s.createRunRecord(ctx, conv); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			// A racing request with the same Idempotency-Key won (P3). Its
			// record holds the analyze credit and any shared, keyed
			// PaymentIntent, so undo() must not run; only a hold of our
			// own (an unkeyed create) is released.
			if winner, gerr := s.Store.GetConversion(ctx, conv.ID); gerr == nil &&
				conv.Stripe.PaymentIntentID != "" && conv.Stripe.PaymentIntentID != winner.Stripe.PaymentIntentID {
				_ = s.Stripe.CancelHold(conv.Stripe.PaymentIntentID)
			}
			s.replayConversion(ctx, w, user, conv.ID)
			return
		}
		undo()
		httpx.WriteErr(ctx, w, err)
		return
	}
	httpx.Log(ctx).Info("conversion created",
		"conversion_id", conv.ID, "uid", user.UID, "kind", conv.Kind,
		"step", conv.Step, "method", conv.Method, "project_id", conv.ProjectID, "billing_mode", conv.Stripe.Mode,
		"amount_cents", conv.Quote.AmountCents, "payment_intent", conv.Stripe.PaymentIntentID)
	// Submit inline for latency; on failure the reconciler re-drives paid
	// conversions until paidTTL.
	if serr := s.submitInline(ctx, conv.ID); serr != nil {
		var rej *submitRejected
		if errors.As(serr, &rej) {
			// Refused outright (failed, money on its way back): a 400 the
			// client can act on, with the run for reference.
			e := httpx.Err(http.StatusBadRequest, rej.Code, rej.Message)
			e.Details = map[string]any{"conversion_id": conv.ID}
			httpx.WriteErr(ctx, w, e)
			return
		}
		httpx.Log(ctx).Warn("inline submit failed; reconciler will retry",
			"conversion_id", conv.ID, "err", serr)
	} else if fresh, gerr := s.Store.GetConversion(ctx, conv.ID); gerr == nil {
		conv = fresh // reflect processing state in the response
	}
	httpx.WriteOK(w, s.conversionResponse(conv, nil))
}

// ---------------------------------------------------------------- helpers

// stampScenes snapshots the scene-list version the conversion's params
// (scene_cuts AND scene_overrides firsts) were validated against, so a later
// cut edit is detectable on any past run.
func stampScenes(conv *store.Conversion, p *store.Project) {
	if p.Scenes != nil {
		conv.ScenesVer = p.Scenes.Version
	}
}

func (s *Service) ownedProject(ctx context.Context, user *AuthedUser, id string) (*store.Project, error) {
	p, err := s.Store.GetProject(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, httpx.ErrNotFound("project")
	}
	if err != nil {
		return nil, err
	}
	if p.UID != user.UID || p.Deleted {
		return nil, httpx.ErrNotFound("project") // 404, don't confirm existence
	}
	s.markBarsRemoval(ctx, p)
	useEnhanced(p)
	return p, nil
}

func analyzeResponse(a *store.Analyze) map[string]any {
	resp := map[string]any{
		"state":            a.State,
		"error":            a.Error,
		"credit_cents":     a.CreditCents,
		"credit_available": a.State == store.AnalyzeSucceeded && a.CreditConsumedBy == "",
	}
	if a.State == store.AnalyzeRunning {
		resp["progress"] = a.Progress
		resp["stage"] = a.Stage
		if a.ETASeconds > 0 {
			resp["eta_seconds"] = a.ETASeconds
		}
	}
	return resp
}

func (s *Service) projectResponse(p *store.Project, conversions []map[string]any) map[string]any {
	details := sourceDetailsJSON(uploadOf(p), s.hdrOn(context.Background())) // the upload's own
	if cp := *p; p.EnhancedFrom == nil {
		p = &cp
		useEnhanced(p) // sizes and qualities are the copy's while it's used
	}
	resp := map[string]any{
		"project_id":   p.ID,
		"name":         p.Name,
		"method":       projectMethod(p),
		"source_bytes": p.Source.Bytes,
		"analyze":      analyzeResponse(&p.Analyze),
		"archived":     p.Archived,
		"pinned":       p.Pinned,
		"created_at":   p.CreatedAt.Format(time.RFC3339),
		"updated_at":   p.UpdatedAt.Format(time.RFC3339),
	}
	if p.Sample {
		resp["sample"] = true // onboarding: read-only, never billed
	}
	if p.Probe != nil {
		resp["probe"] = p.Probe
	}
	resp["source_details"] = details
	if e := s.enhanceJSON(p); e != nil {
		resp["enhance"] = e
	}
	if projectMethod(p) == store.MethodLifelike {
		resp["qualities"] = lifelikeQualities(p, s.enabledLifelikePresets()) // S3D-04: what this source offers
	}
	if p.Scenes != nil {
		resp["scenes"] = p.Scenes
	}
	if p.SceneProfile != nil {
		resp["scene_profile"] = p.SceneProfile
	}
	if p.DepthUpload != nil {
		resp["depth_upload"] = p.DepthUpload
	}
	if p.Profile != nil {
		resp["profile"] = p.Profile
	}
	if p.Crop != "" {
		resp["crop"] = p.Crop
	}
	// BL-03: bars found, whether runs take them off (the user's choice,
	// on by default), and whether the gateway can yet.
	resp["has_bars"] = hasBars(p)
	resp["remove_bars"] = hasBars(p) && (p.RemoveBars == nil || *p.RemoveBars)
	// HDR output (owner 2026-11-05): the source's range and whether a run
	// may ask for HDR, only while the switch is on.
	if hdrOn := s.hdrOn(context.Background()); hdrOn && p.Probe != nil && p.Probe.DynamicRange != "" {
		resp["dynamic_range"], resp["hdr_source"] = p.Probe.DynamicRange, hdrSource(p)
		resp["hdr_available"] = projectMethod(p) == store.MethodLifelike && hdrSource(p)
	} else {
		resp["hdr_available"] = false
	}
	// hdr_output: this project's Lifelike runs come out in HDR (automatic,
	// owner 2026-11-05), so the web can say "Your 3D will be in HDR".
	resp["hdr_output"] = resp["hdr_available"]
	resp["bars_removal_available"] = projectMethod(p) == store.MethodLifelike && s.sourceCropOn(context.Background())
	if p.PreviewURL != "" {
		resp["preview_url"] = p.PreviewURL
	}
	if len(p.StripThumbs) > 0 {
		resp["strip_thumbs"] = p.StripThumbs
		resp["scene_thumbs"] = p.SceneThumbs
	}
	if poster := projectPoster(p); poster != nil {
		resp["poster"] = poster
	}
	// S3D-24: files_delete_at only once a deletion is scheduled;
	// files_deleted_at once they're gone.
	if at := s.filesDeleteAtFor(p); at != nil {
		resp["files_delete_at"] = at.Format(time.RFC3339)
	}
	if p.FilesDeletedAt != nil {
		resp["files_deleted_at"] = p.FilesDeletedAt.Format(time.RFC3339)
	}
	if conversions != nil {
		resp["conversions"] = conversions
	}
	return resp
}

func probeDuration(p *store.Project) float64 {
	if p.Probe == nil {
		return 0
	}
	return p.Probe.DurationS
}
func probeFrames(p *store.Project) int {
	if p.Probe == nil {
		return 0
	}
	return p.Probe.NumFrames
}
func probeFPS(p *store.Project) float64 {
	if p.Probe == nil {
		return 0
	}
	return p.Probe.FPS
}
func probeWidth(p *store.Project) int {
	if p.Probe == nil {
		return 0
	}
	return p.Probe.Width
}
func probeHeight(p *store.Project) int {
	if p.Probe == nil {
		return 0
	}
	return p.Probe.Height
}

// projectPoster is the project's picture {frame, url}: analyze's
// non-black frame, else (projects analyzed before 2026-11-05) the first
// scene's keyframe as before; nil without thumbnails.
func projectPoster(p *store.Project) *store.Thumb {
	switch {
	case p.Poster != nil && p.Poster.URL != "":
		return p.Poster
	case len(p.SceneThumbs) > 0:
		return &p.SceneThumbs[0]
	case len(p.StripThumbs) > 0:
		return &p.StripThumbs[0]
	}
	return nil
}
