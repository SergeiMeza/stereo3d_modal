package api

import (
	"context"
	"crypto/subtle"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"spatial-ai-labs/stereo3d-gateway/internal/httpx"
	"spatial-ai-labs/stereo3d-gateway/internal/store"
)

// POST /internal/reconcile — Cloud Scheduler, every 60s. This is what makes
// the system settle server-side: jobs and money reach terminal states even
// if the app never polls and webhooks get lost.
//
//  1. processing → poll Modal, settle terminal states (capture/cancel).
//  2. paid with no Modal job (lost webhook / crashed submit) → submit.
//  3. created older than createTTL → cancel hold, expire.
func (s *Service) HandleReconcile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.Cfg.ReconcileToken == "" ||
		subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Reconcile-Token")), []byte(s.Cfg.ReconcileToken)) != 1 {
		httpx.WriteErr(ctx, w, httpx.ErrUnauthorized())
		return
	}
	// Not cancelled when the scheduler stops waiting (its deadline is 30
	// min): the sweep finishes its work, bounded by the hour.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 55*time.Minute)
	defer cancel()
	log := httpx.Log(ctx)
	stats := map[string]int{}
	var mu sync.Mutex

	// Money first: expiries, captures, charges, batches and releases never
	// wait on Modal, so a slow Modal cannot hold up billing (audit,
	// 2026-10-03). Every write here is conditional on the status it found,
	// so sweeps overlapping on two instances settle each item once.
	// created older than createTTL: claim expired FIRST, then release —
	// canceling before claiming could release a hold that a racing payment
	// webhook just authorized.
	created, err := s.Store.ListByState(ctx, store.StateCreated, 200)
	if err == nil {
		for _, conv := range created {
			if time.Since(conv.CreatedAt) < createTTL {
				continue
			}
			if conv.Stripe.PIStatus == store.PICharging || conv.Stripe.PIStatus == store.PIProcessing || conv.ExpiresAt != nil {
				continue // resolved from Stripe first: redrivePrecharges / sweepProcessing / resolveRunClocks (E0-3)
			}
			expired, terr := s.Store.Transition(ctx, conv.ID, []string{store.StateCreated}, func(c *store.Conversion) error {
				c.State = store.StateExpired
				c.Stripe.PIStatus = store.PICancelPending
				return nil
			})
			if terr == nil {
				_, _ = s.releaseHold(ctx, expired)
				stats["expired"]++
			}
		}
	}

	// Pre-charges recorded but never answered (P8a) and async payments in
	// flight (P2): resolved from Stripe, never guessed.
	if n := s.redrivePrecharges(ctx); n > 0 {
		stats["precharge_redriven"] = n
	}
	if n := s.sweepProcessing(ctx); n > 0 {
		stats["processing_resolved"] = n
	}
	if n := s.resolveRunClocks(ctx); n > 0 {
		stats["run_clocks_resolved"] = n // E0-3
	}
	if released, retried := s.settleSweep(ctx); released+retried > 0 {
		stats["settles_released"], stats["soft_retries"] = released, retried // C11, C5
	}
	for k, v := range s.balanceSweep(ctx) { // v7 N: holds (R3), reloads, top-ups, expiry
		stats[k] = v
	}
	for k, v := range s.emailSyncSweep(ctx) { // main email switches still to reach Firebase/Stripe (design 2)
		stats[k] = v
	}
	for k, v := range s.casesSweep(ctx) { // C8 replays, C12 reclassify, N8 withdrawals, M9 reminders
		stats[k] = v
	}
	if n := s.invoiceSweep(ctx); n > 0 {
		stats["invoices_done"] = n // C6
	}
	if n := s.deferredMailSweep(ctx, time.Now().UTC()); n > 0 {
		stats["deferred_mails"] = n // E1 waiting for its currency, "3D video ready"
	}
	if n := s.syncRCAttributes(ctx); n > 0 {
		stats["rc_attributes"] = n // debounced web_* attributes
	}

	// Settle sweeps: money actions committed (capture_pending/cancel_pending)
	// whose Stripe call didn't land (crash, transient Stripe error).
	if pending, err := s.Store.ListByPIStatus(ctx, store.PICapturePending, 100); err == nil {
		for _, conv := range pending {
			if _, cerr := s.captureHold(ctx, conv); cerr != nil {
				log.Warn("capture sweep failed", "conversion_id", conv.ID, "err", cerr)
			} else {
				stats["capture_swept"]++
			}
		}
	}
	// Auto-billing charge sweep: committed charges whose Stripe call didn't
	// land (crash, transient Stripe/network error). Card declines flip to
	// charge_failed inside chargeConversion and leave this sweep.
	if pending, err := s.Store.ListByPIStatus(ctx, store.PIChargePending, 100); err == nil {
		for _, conv := range pending {
			if _, cerr := s.settleAutoCharge(ctx, conv); cerr != nil {
				log.Warn("charge sweep failed", "conversion_id", conv.ID, "err", cerr)
			} else {
				stats["charge_swept"]++
			}
		}
	}
	// Batched billing: close batches whose window elapsed, then collect
	// every batch committed to charging whose Stripe call didn't land.
	if open, err := s.Store.ListBatchesByState(ctx, store.BatchOpen, 200); err == nil {
		now := time.Now().UTC()
		for _, b := range open {
			if b.DueAt.After(now) {
				continue
			}
			if s.belowChargeMinimum(ctx, b) {
				// A few paid stills only: too small for a card charge.
				// Roll the tab over; it collects with the next window.
				cust, _ := s.Store.GetCustomer(ctx, b.UID)
				if _, xerr := s.Store.ExtendBatchDue(ctx, b.ID, s.batchTier(ctx, cust, webBatch(b)).Window()); xerr != nil {
					log.Warn("batch rollover failed", "batch_id", b.ID, "err", xerr)
				} else {
					stats["batch_rolled_over"]++
				}
				continue
			}
			if _, cerr := s.closeAndCharge(ctx, b.ID, store.BatchCloseWindow); cerr != nil {
				log.Warn("batch window close failed", "batch_id", b.ID, "err", cerr)
			} else {
				stats["batch_window_closed"]++
			}
		}
	}
	if charging, err := s.Store.ListBatchesByState(ctx, store.BatchCharging, 100); err == nil {
		for _, b := range charging {
			if _, cerr := s.chargeBatch(ctx, b); cerr != nil {
				log.Warn("batch charge sweep failed", "batch_id", b.ID, "err", cerr)
			} else {
				stats["batch_charge_swept"]++
			}
		}
	}
	if pending, err := s.Store.ListByPIStatus(ctx, store.PICancelPending, 100); err == nil {
		for _, conv := range pending {
			if store.IsTerminal(conv.State) {
				if _, cerr := s.releaseHold(ctx, conv); cerr != nil {
					log.Warn("cancel sweep failed", "conversion_id", conv.ID, "err", cerr)
				} else {
					stats["cancel_swept"]++
				}
			}
		}
	}

	// Then Modal: polls and submits, each call bounded, one Modal pass per
	// instance. With Modal calls allowed an hour, a slow pass would
	// otherwise be joined by a new one every minute, each polling the same
	// jobs and adding to the load that made it slow.
	if !s.reconciling.CompareAndSwap(false, true) {
		stats["modal_pass_skipped"]++
	} else {
		s.reconcileModal(ctx, log, stats, &mu)
		if n := s.pollAllRepacks(ctx); n > 0 { // ADR 0137: "Get another format"
			mu.Lock()
			stats["repacks_polled"] += n
			mu.Unlock()
		}
		s.checkGPULine(ctx)     // after the polls refreshed waiting_for_gpu
		s.fileKeepingSweep(ctx) // hourly (S3D-24)
		s.reconciling.Store(false)
	}
	s.maybeNightly(ctx) // M3, once a day

	if len(stats) > 0 {
		log.Info("reconcile sweep", "stats", stats)
	}
	httpx.WriteOK(w, stats)
}

// modalCallTimeout bounds each Modal call a sweep makes, so one slow job
// cannot hold the pass for the hour the client allows.
const modalCallTimeout = 2 * time.Minute

// reconcileModal polls processing conversions, submits paid ones and folds
// analyze results: everything in a sweep that waits on Modal.
func (s *Service) reconcileModal(ctx context.Context, log *slog.Logger, stats map[string]int, mu *sync.Mutex) {
	processing, err := s.Store.ListByState(ctx, store.StateProcessing, 200)
	if err != nil {
		log.Warn("reconcile list processing failed", "err", err)
	}
	// Bounded fan-out: sequential 30s Modal polls would blow the request
	// timeout with a handful of active jobs.
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, conv := range processing {
		wg.Add(1)
		go func(conv *store.Conversion) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			before := conv.State
			callCtx, cancel := context.WithTimeout(ctx, modalCallTimeout)
			defer cancel()
			updated, err := s.refreshFromModal(callCtx, conv)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				log.Warn("reconcile refresh failed", "conversion_id", conv.ID, "err", err)
			} else if updated != nil && updated.State != before {
				stats["settled_"+updated.State]++
			} else {
				stats["still_processing"]++
			}
		}(conv)
	}
	wg.Wait()

	// paid: submit (lost webhook / crashed submit); after paidTTL of failed
	// submits, fail the conversion and release the hold — a hold must never
	// ride out Stripe's 7-day auth on a job that will never start.
	paid, err := s.Store.ListByState(ctx, store.StatePaid, 50)
	if err == nil {
		// The gateway's own queue: Express runs are submitted first, then
		// the oldest.
		sort.SliceStable(paid, func(i, j int) bool {
			if ei, ej := paid[i].Params.Express, paid[j].Params.Express; ei != ej {
				return ei
			}
			return paid[i].CreatedAt.Before(paid[j].CreatedAt)
		})
		var pwg sync.WaitGroup
		psem := make(chan struct{}, 8)
		for _, conv := range paid {
			if time.Since(conv.UpdatedAt) > paidTTL {
				failed, terr := s.Store.Transition(ctx, conv.ID, []string{store.StatePaid}, func(c *store.Conversion) error {
					c.State = store.StateFailed
					c.Stripe.PIStatus = store.PICancelPending
					c.Error = &store.Error{
						Code:            "submit_failed",
						UserMessage:     "Processing could not be started and " + notChargedPhrase(c) + ". Quote this ID to support: " + c.ID,
						InternalMessage: "modal submit failing since " + conv.UpdatedAt.Format(time.RFC3339),
					}
					return nil
				})
				if terr == nil {
					s.Slack.ConversionFailed(ctx, conv.ID, conv.UID, "submit", "modal submit failing past paidTTL")
					_, _ = s.releaseHold(ctx, failed)
					mu.Lock()
					stats["submit_expired"]++
					mu.Unlock()
				}
				continue
			}
			pwg.Add(1)
			go func(id string) {
				defer pwg.Done()
				psem <- struct{}{}
				defer func() { <-psem }()
				callCtx, cancel := context.WithTimeout(ctx, modalCallTimeout)
				defer cancel()
				err := s.submitToModal(callCtx, id)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					stats["submit_retry_failed"]++
				} else {
					stats["submitted"]++
				}
			}(conv.ID)
		}
		pwg.Wait()
	}

	// Free analyze jobs (projects): fold results server-side so a project
	// finishes analyzing even if the user closes the tab.
	if analyzing, err := s.Store.ListProjectsAnalyzing(ctx, 100); err == nil {
		for _, p := range analyzing {
			callCtx, cancel := context.WithTimeout(ctx, modalCallTimeout)
			_, aerr := s.refreshAnalyze(callCtx, p)
			cancel()
			if aerr != nil {
				log.Warn("analyze sweep failed", "project_id", p.ID, "err", aerr)
			} else {
				stats["analyze_polled"]++
			}
		}
	}
	s.sweepEnhance(ctx, stats)

}
