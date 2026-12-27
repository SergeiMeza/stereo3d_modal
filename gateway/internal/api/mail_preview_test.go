package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"spatial-ai-labs/stereo3d-gateway/internal/pricing"
	"spatial-ai-labs/stereo3d-gateway/internal/store"
)

// PR: one mail per account, after the wait, only for an automatic preview
// nobody opened.
func TestPreviewReadyMail(t *testing.T) {
	s, _ := e0Service(t)
	s.Pricing = pricing.NewStatic(pricing.DefaultsFor("test"))
	sent := mailCapture(t, s)
	ctx := context.Background()
	later := time.Now().UTC().Add(previewMailWait + time.Minute)
	account := func(c store.Customer) (string, *store.Conversion) {
		uid := "u" + store.NewID()
		c.Email = uid + "@example.com"
		if err := s.Store.PutCustomer(ctx, uid, &c); err != nil {
			t.Fatal(err)
		}
		r := webRun(t, s, uid, "Beach", true, store.StateSucceeded)
		r.Step, r.AutoStarted = store.StepLifelikePreview, true
		if err := s.Store.Update(ctx, r); err != nil {
			t.Fatal(err)
		}
		return uid, r
	}

	uid, r := account(store.Customer{})
	s.queuePreviewMail(ctx, r)
	if s.deferredMailSweep(ctx, time.Now().UTC()); len(sent()) != 0 {
		t.Fatal("sent before the wait")
	}
	s.deferredMailSweep(ctx, later)
	s.queuePreviewMail(ctx, r) // a settle replayed
	s.deferredMailSweep(ctx, later.Add(time.Hour))
	got := sent()
	if len(got) != 1 || got[0].To != uid+"@example.com" || got[0].Subject != "Your free 3D preview is ready · Spatial Video Studio" ||
		!strings.Contains(got[0].Text, "Beach") || !strings.Contains(got[0].Text, "/projects/"+r.ProjectID+"#tab=preview") {
		t.Fatalf("%+v", got)
	}

	// no mail: opened, a full video made, the setting off, started by hand
	_, opened := account(store.Customer{})
	s.queuePreviewMail(ctx, opened)
	plays := s.Store.NewDownloadLog(time.Hour)
	plays.Log(store.DownloadRow{ConversionID: opened.ID, UID: opened.UID, File: "sbs", Kind: store.DownloadPreview, At: time.Now().UTC()})
	plays.Flush(ctx)
	fullUID, preview := account(store.Customer{})
	s.queuePreviewMail(ctx, preview)
	full := webRun(t, s, fullUID, "Beach", true, store.StateProcessing)
	full.ProjectID, full.Step = preview.ProjectID, store.StepProduction
	s.Store.Update(ctx, full)
	_, off := account(store.Customer{NotifyReadyOff: true})
	s.queuePreviewMail(ctx, off)
	_, manual := account(store.Customer{})
	manual.AutoStarted = false
	s.queuePreviewMail(ctx, manual)
	s.deferredMailSweep(ctx, later.Add(2*time.Hour))
	if n := len(sent()); n != 1 {
		t.Fatalf("%d mails, want 1: %+v", n, sent()[1:])
	}

	// switched off (prod until the owner says): nothing is queued
	if pricing.DefaultsFor("prod").PreviewReadyMailEnabled {
		t.Fatal("on by default in prod")
	}
	r2 := pricing.DefaultsFor("test")
	r2.PreviewReadyMailEnabled = false
	s.Pricing = pricing.NewStatic(r2)
	_, quiet := account(store.Customer{})
	s.queuePreviewMail(ctx, quiet)
	if s.Store.MailDeferred(ctx, "PR_"+quiet.UID) {
		t.Fatal("queued while off")
	}
}
