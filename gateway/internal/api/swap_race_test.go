package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"spatial-ai-labs/stereo3d-gateway/internal/modalapi"
	"spatial-ai-labs/stereo3d-gateway/internal/store"
)

// expiredEvent delivers checkout.session.expired for a session.
func expiredEvent(t *testing.T, s *Service, id string, meta map[string]string) {
	t.Helper()
	m := map[string]string{"env": s.Cfg.Env, "product": "svs-web"}
	for k, v := range meta {
		m[k] = v
	}
	raw, _ := json.Marshal(map[string]any{"id": id, "status": "expired", "payment_status": "unpaid", "metadata": m})
	if err := s.handleCheckoutEvent(context.Background(), "checkout.session.expired", raw); err != nil {
		t.Errorf("expired event: %v", err)
	}
}

// One tap closes the sheet's session; Stripe's expired event arrives
// before the new payment is recorded. The run is still paid (prod, 2026-12:
// 13 of the first 15 taps expired the run instead).
func TestOneTapRunPaysWhenExpiredEventComesFirst(t *testing.T) {
	s, f := offService(t)
	ctx := context.Background()
	uid, cus := oneTapCustomer(t, s, f, "pm_1", "")
	run := payFirstRun(t, s, uid, cus, 1500)
	f.onExpire = func(id string) {
		expiredEvent(t, s, id, map[string]string{"kind": "run", "conversion_id": run.ID})
	}
	code, out := tapRun(t, s, uid, run.ID, 1500)
	if code != 200 || out["one_tap_state"] != "succeeded" {
		t.Fatalf("%d %v", code, out)
	}
	got, _ := s.Store.GetConversion(ctx, run.ID)
	if got.State != store.StatePaid || got.PaymentSwap != nil || f.succeeded() != 1 {
		t.Fatalf("state %s swap %v payments %d", got.State, got.PaymentSwap, f.succeeded())
	}
}

// A session that ends on its own still expires its run, and so does one
// whose replacement was abandoned long ago.
func TestExpiredEventStillEndsAnUnpaidRun(t *testing.T) {
	s, f := offService(t)
	ctx := context.Background()
	uid, cus := oneTapCustomer(t, s, f, "pm_1", "")
	for name, swap := range map[string]*store.PaymentSwap{"none": nil, "lapsed": {Until: time.Now().Add(-time.Second)}} {
		run := payFirstRun(t, s, uid, cus, 1500)
		if swap != nil {
			swap.ID = run.CurrentPayment.ID
			if _, err := s.Store.Transition(ctx, run.ID, []string{store.StateCreated}, func(c *store.Conversion) error { c.PaymentSwap = swap; return nil }); err != nil {
				t.Fatal(err)
			}
		}
		expiredEvent(t, s, run.CurrentPayment.ID, map[string]string{"kind": "run", "conversion_id": run.ID})
		if got, _ := s.Store.GetConversion(ctx, run.ID); got.State != store.StateExpired {
			t.Errorf("%s: state %s", name, got.State)
		}
	}
}

// The same for what an account owes: one tap on a settle whose sheet is open.
func TestOneTapSettlePaysWhenExpiredEventComesFirst(t *testing.T) {
	s, f := offService(t)
	ctx := context.Background()
	uid, _ := oneTapCustomer(t, s, f, "pm_1", "")
	owedConversion(t, s, uid, 1500)
	rec := httptest.NewRecorder()
	s.HandleSettle2(rec, httptest.NewRequest(http.MethodPost, "/v1/billing/settle", strings.NewReader(`{"ui":"elements"}`)), &AuthedUser{UID: uid})
	var sheet map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &sheet)
	sid, _ := sheet["settle_id"].(string)
	if sid == "" {
		t.Fatalf("sheet %v", sheet)
	}
	f.onExpire = func(id string) {
		expiredEvent(t, s, id, map[string]string{"kind": "settle", "settle_id": sid})
	}
	code, out := tapSettle(t, s, uid, 1500)
	if code != 200 || out["one_tap_state"] != "succeeded" || f.succeeded() != 1 || s.owedCents(ctx, uid) != 0 {
		t.Fatalf("%d %v payments %d owed %d", code, out, f.succeeded(), s.owedCents(ctx, uid))
	}
}

// Two submitters of one run get the same job from Modal (client_ref). The
// one that loses the race must leave it running; a job whose run was
// canceled meanwhile is still stopped.
func TestLostSubmitRaceKeepsTheSharedJob(t *testing.T) {
	for _, tc := range []struct {
		name, state, job string
		canceled         bool
	}{
		{"same job, processing", store.StateProcessing, "job_1", false},
		{"another job won", store.StateProcessing, "job_0", true},
		{"run canceled", store.StateCanceled, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := offService(t)
			ctx := context.Background()
			uid, cus := oneTapCustomer(t, s, f, "pm_1", "")
			run := payFirstRun(t, s, uid, cus, 0)
			if _, err := s.Store.Transition(ctx, run.ID, []string{store.StateCreated}, func(c *store.Conversion) error { c.State = store.StatePaid; return nil }); err != nil {
				t.Fatal(err)
			}
			var deleted []string
			modal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deleted = append(deleted, r.URL.Path)
					return
				}
				if _, err := s.Store.Transition(ctx, run.ID, []string{store.StatePaid}, func(c *store.Conversion) error {
					c.State, c.Modal.JobID = tc.state, tc.job
					return nil
				}); err != nil {
					t.Error(err)
				}
				fmt.Fprint(w, `{"job_id":"job_1","status":"pending"}`)
			}))
			defer modal.Close()
			s.Modal = modalapi.New(modal.URL, "", "")
			if err := s.submitToModal(ctx, run.ID); err != nil {
				t.Fatal(err)
			}
			if (len(deleted) > 0) != tc.canceled {
				t.Fatalf("deleted %v", deleted)
			}
		})
	}
}
