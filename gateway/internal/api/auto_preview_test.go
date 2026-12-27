package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"spatial-ai-labs/stereo3d-gateway/internal/modalapi"
	"spatial-ai-labs/stereo3d-gateway/internal/pricing"
	"spatial-ai-labs/stereo3d-gateway/internal/probe"
	"spatial-ai-labs/stereo3d-gateway/internal/store"
)

// autoPreviewFixture: an account whose uploads analyze as a 20 s 1080p
// video with its first non-black frame at 96, and the Lifelike service
// that counts the jobs it gets.
func autoPreviewFixture(t *testing.T) (s *Service, uid string, submits *atomic.Int32, upload func() *store.Project) {
	t.Helper()
	s, _, uid = splitFixture(t, 0)
	ctx := context.Background()
	analyze := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"job_id": "j1", "status": "completed", "metadata": map[string]any{
			"probe":      map[string]any{"width": 1920, "height": 1080, "fps": 24, "fps_rational": "24/1", "duration": 20, "num_frames": 480},
			"scene_cuts": []int{240},
			"thumbnails": map[string]any{"poster": map[string]any{"frame": 96, "url": "https://cdn/poster.jpg"}}}})
	}))
	t.Cleanup(analyze.Close)
	s.Modal = modalapi.New(analyze.URL, "", "")
	submits = &atomic.Int32{}
	life := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			submits.Add(1)
		}
		json.NewEncoder(w).Encode(map[string]any{"job_id": "ll1", "status": "pending"})
	}))
	t.Cleanup(life.Close)
	s.Lifelike = modalapi.New(life.URL, "", "")
	prev := countSource
	countSource = func(context.Context, *Service, *store.Project) (*probe.Counted, error) { return nil, nil }
	t.Cleanup(func() { countSource = prev })
	upload = func() *store.Project {
		p := &store.Project{ID: store.NewID(), UID: uid, Method: store.MethodLifelike,
			Source:  store.Source{GCSKey: "stereo3d/test/uploads/x.mp4", Bytes: 1 << 20},
			Analyze: store.Analyze{State: store.AnalyzeRunning, JobID: "j1"}}
		if err := s.Store.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return s, uid, submits, upload
}

func projectRuns(t *testing.T, s *Service, id string) []*store.Conversion {
	t.Helper()
	runs, err := s.Store.ListProjectConversions(context.Background(), id, 10)
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

// Owner 2026-12-27: the first upload's free preview starts by itself, once,
// at no charge, from a moment that isn't black.
func TestAutoPreviewFirstUpload(t *testing.T) {
	s, uid, submits, upload := autoPreviewFixture(t)
	noOffer := pricing.DefaultsFor("test")
	noOffer.EnhanceEnabled = false // the offer to enhance would hold it (enhance_test.go)
	s.Pricing = pricing.NewStatic(noOffer)
	ctx := context.Background()
	// the sample every new account has doesn't count
	if err := s.Store.CreateProject(ctx, &store.Project{ID: sampleProjectID(uid), UID: uid, Sample: true, Method: store.MethodLifelike}); err != nil {
		t.Fatal(err)
	}
	first := upload()
	// the page, the live feed and the sweep read the finished job together
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); s.refreshAnalyze(ctx, first) }()
	}
	wg.Wait()
	runs := projectRuns(t, s, first.ID)
	if len(runs) != 1 {
		t.Fatalf("runs %d, want 1", len(runs))
	}
	c := runs[0]
	if c.Step != store.StepLifelikePreview || !c.AutoStarted || c.Quote.AmountCents != 0 ||
		c.Stripe.Mode != store.BillingModeFreePreview || c.FreePreview == nil || c.Stripe.PaymentIntentID != "" {
		t.Fatalf("run %+v", c)
	}
	if c.Params.FromFrame != 96 || c.Params.ToFrame != 216 || c.Params.Preset != "1080p" {
		t.Fatalf("params %d-%d %s", c.Params.FromFrame, c.Params.ToFrame, c.Params.Preset)
	}
	if c.State != store.StateProcessing || submits.Load() != 1 {
		t.Fatalf("state %s, submits %d", c.State, submits.Load())
	}
	// a second upload starts nothing: the free preview is used
	second := upload()
	if _, err := s.refreshAnalyze(ctx, second); err != nil {
		t.Fatal(err)
	}
	if n := len(projectRuns(t, s, second.ID)); n != 0 {
		t.Fatalf("second upload started %d runs", n)
	}
	// deleting both and uploading again wins no second one
	for _, id := range []string{first.ID, second.ID} {
		s.Store.UpdateProject(ctx, id, func(p *store.Project) error { p.Deleted = true; return nil })
	}
	third := upload()
	s.refreshAnalyze(ctx, third)
	if n := len(projectRuns(t, s, third.ID)); n != 0 {
		t.Fatalf("re-upload started %d runs", n)
	}
}

func TestAutoPreviewOff(t *testing.T) {
	s, uid, submits, upload := autoPreviewFixture(t)
	ctx := context.Background()
	if pricing.DefaultsFor("prod").AutoPreviewEnabled {
		t.Fatal("on by default in prod")
	}
	off := pricing.DefaultsFor("test")
	off.AutoPreviewEnabled = false
	s.Pricing = pricing.NewStatic(off)
	p := upload()
	got, err := s.refreshAnalyze(ctx, p)
	if err != nil || got.Analyze.State != store.AnalyzeSucceeded || len(projectRuns(t, s, p.ID)) != 0 {
		t.Fatalf("switch off: %v %v", got, err)
	}
	// a blocked account: the analysis still lands, nothing starts and the
	// free preview is kept
	s.Pricing = pricing.NewStatic(pricing.DefaultsFor("test"))
	s.Store.UpdateProject(ctx, p.ID, func(p *store.Project) error { p.Deleted = true; return nil })
	if _, err := s.Store.UpdateCustomer(ctx, uid, func(c *store.Customer) error { c.Blocked = true; return nil }); err != nil {
		t.Fatal(err)
	}
	q := upload()
	got, err = s.refreshAnalyze(ctx, q)
	if err != nil || got.Analyze.State != store.AnalyzeSucceeded || len(projectRuns(t, s, q.ID)) != 0 || submits.Load() != 0 {
		t.Fatalf("blocked: err %v, state %s, runs %d, submits %d", err, got.Analyze.State, len(projectRuns(t, s, q.ID)), submits.Load())
	}
	if fp := s.freePreviewStatus(ctx, uid, accountTier{}, 1); !fp.Free {
		t.Fatalf("free preview spent: %+v", fp)
	}
}

func TestAutoPreviewRange(t *testing.T) {
	proj := func(frames int, poster int, cuts ...int) *store.Project {
		return &store.Project{Probe: &store.Probe{FPS: 24, NumFrames: frames}, Poster: &store.Thumb{Frame: poster}, Scenes: &store.Scenes{Cuts: cuts}}
	}
	for _, tc := range []struct {
		name     string
		p        *store.Project
		from, to int
	}{
		{"from the poster", proj(480, 96), 96, 216},
		{"kept inside a long scene", proj(480, 200, 240), 120, 240},
		{"a short scene: from its start", proj(480, 110, 100, 150), 100, 220},
		{"the end of the video", proj(480, 470), 360, 480},
		{"shorter than a preview", proj(60, 30), 0, 60},
		{"no poster", &store.Project{Probe: &store.Probe{FPS: 24, NumFrames: 480}}, 0, 120},
	} {
		if from, to := autoPreviewRange(tc.p, 5); from != tc.from || to != tc.to {
			t.Errorf("%s: %d-%d, want %d-%d", tc.name, from, to, tc.from, tc.to)
		}
	}
}
