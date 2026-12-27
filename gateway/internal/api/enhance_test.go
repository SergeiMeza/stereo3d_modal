package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage"

	"spatial-ai-labs/stereo3d-gateway/internal/gcsx"
	"spatial-ai-labs/stereo3d-gateway/internal/modalapi"
	"spatial-ai-labs/stereo3d-gateway/internal/pricing"
	"spatial-ai-labs/stereo3d-gateway/internal/probe"
	"spatial-ai-labs/stereo3d-gateway/internal/store"
)

type enhanceWorker struct {
	mu       sync.Mutex
	submits  int
	input    string
	short    int
	status   string // of the copy
	frames   int
	w, h     int // of the upload
	canceled int
}

// enhanceFixture: uploads analyze as a 20 s 720p video; the worker makes
// copies that end as told.
func enhanceFixture(t *testing.T) (*Service, string, *enhanceWorker, func() *store.Project) {
	t.Helper()
	s, uid, _, upload := autoPreviewFixture(t)
	fw := &enhanceWorker{status: "processing", frames: 480, w: 1280, h: 720}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fw.mu.Lock()
		defer fw.mu.Unlock()
		out := map[string]any{}
		switch {
		case r.URL.Path == "/v1/upscale":
			var b struct {
				Input string `json:"input_path"`
				Short int    `json:"short_side"`
			}
			json.NewDecoder(r.Body).Decode(&b)
			fw.submits, fw.input, fw.short = fw.submits+1, b.Input, b.Short
			out = map[string]any{"job_id": "e1e1e1e1e1e1", "status": "pending"}
		case r.Method == http.MethodDelete:
			fw.canceled++
			out = map[string]any{"job_id": "e1e1e1e1e1e1", "status": "canceled"}
		case strings.HasSuffix(r.URL.Path, "/e1e1e1e1e1e1"):
			out = map[string]any{"job_id": "e1e1e1e1e1e1", "status": fw.status, "progress": 0.4, "error": "gpu fell over"}
			if fw.status == "completed" {
				out["error"] = ""
				out["outputs"] = map[string]any{"enhanced": "https://storage.googleapis.com/b/stereo3d/test/outputs/e1e1e1e1e1e1/enhanced_1080.mov"}
				out["metadata"] = map[string]any{"enhanced": map[string]any{"width": 1920, "height": 1080, "frames": fw.frames, "bytes": 9 << 20}}
			}
		default:
			out = map[string]any{"job_id": "j1", "status": "completed", "metadata": map[string]any{
				"probe":      map[string]any{"width": fw.w, "height": fw.h, "fps": 24, "fps_rational": "24/1", "duration": 20, "num_frames": 480},
				"crop":       "1280:534:0:93",
				"scene_cuts": []int{240},
				"thumbnails": map[string]any{"poster": map[string]any{"frame": 96, "url": "https://cdn/poster.jpg"}}}}
		}
		json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	s.Modal = modalapi.New(srv.URL, "", "")
	s.GCS = gcsx.NewWithSigner("b", "stereo3d/test/", func(string, *storage.SignedURLOptions) (string, error) { return "", errors.New("no signer") }, nil)
	return s, uid, fw, upload
}

func enhanceCall(t *testing.T, s *Service, uid, id, choice string, short ...int) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"choice": choice, "short_side": append(short, 0)[0]})
	w := httptest.NewRecorder()
	s.HandleEnhance(w, httptest.NewRequest("POST", "/", bytes.NewReader(raw)), &AuthedUser{UID: uid}, id)
	var body map[string]any
	json.Unmarshal(w.Body.Bytes(), &body)
	if d, ok := body["data"].(map[string]any); ok {
		body = d
	}
	return w.Code, body
}

func reload(t *testing.T, s *Service, id string) *store.Project {
	t.Helper()
	p, err := s.Store.GetProject(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// The first preview waits for the answer; yes makes one copy, and the
// preview then runs from it at 1080p.
func TestEnhanceThenPreview(t *testing.T) {
	s, uid, fw, upload := enhanceFixture(t)
	ctx := context.Background()
	p := upload()
	if _, err := s.refreshAnalyze(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := reload(t, s, p.ID); got.Enhance == nil || got.Enhance.State != store.EnhanceAsked {
		t.Fatalf("enhance %+v", got.Enhance)
	}
	if n := len(projectRuns(t, s, p.ID)); n != 0 {
		t.Fatalf("%d runs before the answer", n)
	}
	code, body := enhanceCall(t, s, uid, p.ID, "enhance")
	if code != 200 || body["enhance"].(map[string]any)["state"] != "running" {
		t.Fatalf("%d %v", code, body["enhance"])
	}
	if code, _ = enhanceCall(t, s, uid, p.ID, "enhance"); code != 200 || fw.submits != 1 || fw.input != p.Source.GCSKey {
		t.Fatalf("second tap: %d, submits %d of %s", code, fw.submits, fw.input)
	}
	if err := requireEnhanceSettled(reload(t, s, p.ID)); err == nil {
		t.Fatal("a run may start while the copy is being made")
	}
	fw.status = "completed"
	var wg sync.WaitGroup // the page, the live feed and the sweep together
	running := reload(t, s, p.ID)
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); s.refreshEnhance(ctx, running) }()
	}
	wg.Wait()
	runs := projectRuns(t, s, p.ID)
	if len(runs) != 1 {
		t.Fatalf("runs %d, want 1", len(runs))
	}
	c := runs[0]
	if !strings.HasSuffix(c.Source.GCSKey, "/e1e1e1e1e1e1/enhanced_1080.mov") || c.Source.Width != 1920 || c.Source.Height != 1080 || c.Source.Frames != 480 ||
		c.Params.FromFrame != 96 || c.Quote.AmountCents != 0 {
		t.Fatalf("source %+v params %+v", c.Source, c.Params)
	}

	// what is stored is still the upload; the page reads the copy
	got := reload(t, s, p.ID)
	if got.Source.GCSKey != p.Source.GCSKey || got.Probe.Width != 1280 {
		t.Fatalf("stored %+v %+v", got.Source, got.Probe)
	}
	resp := s.projectResponse(got, nil)
	if resp["probe"].(*store.Probe).Height != 1080 || resp["crop"] != "1920:801:0:139" || resp["enhance"].(map[string]any)["in_use"] != true {
		t.Fatalf("%+v %v %v", resp["probe"], resp["crop"], resp["enhance"])
	}
	// back to the upload, and to the copy again without making another
	enhanceCall(t, s, uid, p.ID, "original")
	if o, _ := s.ownedProject(ctx, &AuthedUser{UID: uid}, p.ID); o.Source.GCSKey != p.Source.GCSKey || o.Probe.Height != 720 {
		t.Fatalf("original: %+v", o.Source)
	}
	enhanceCall(t, s, uid, p.ID, "enhance")
	if o, _ := s.ownedProject(ctx, &AuthedUser{UID: uid}, p.ID); o.EnhancedFrom == nil || o.Probe.Height != 1080 || fw.submits != 1 {
		t.Fatalf("back to the copy: %+v, submits %d", o.Source, fw.submits)
	}
	// another size replaces the copy, from the upload; one that isn't
	// offered is refused
	if code, _ := enhanceCall(t, s, uid, p.ID, "enhance", 2160); code != 400 || fw.submits != 1 {
		t.Fatalf("4K of a 720p upload: %d, submits %d", code, fw.submits)
	}
	fw.status = "processing"
	if code, body := enhanceCall(t, s, uid, p.ID, "enhance", 1440); code != 200 || fw.submits != 2 || fw.short != 1440 || fw.input != p.Source.GCSKey ||
		body["enhance"].(map[string]any)["in_use"] != false {
		t.Fatalf("1440p: %d, submits %d, %d of %s", code, fw.submits, fw.short, fw.input)
	}
	got = reload(t, s, p.ID)
	if got.Enhance.ShortSide != 1440 || len(got.Enhance.OldJobs) != 1 {
		t.Fatalf("%+v", got.Enhance)
	}
	// its files go with the project's
	_, folders := projectFileTargets(got, nil, "stereo3d/test/", func(string) (string, error) { return "", nil })
	if !strings.Contains(strings.Join(folders, " "), "outputs/e1e1e1e1e1e1/") {
		t.Fatalf("folders %v", folders)
	}
}

// No, silence and a failed copy all end with the preview of the upload.
func TestEnhanceFallsBackToTheUpload(t *testing.T) {
	for _, tc := range []string{"no", "silence", "failed", "wrong frames"} {
		t.Run(tc, func(t *testing.T) {
			s, uid, fw, upload := enhanceFixture(t)
			ctx := context.Background()
			p := upload()
			s.refreshAnalyze(ctx, p)
			switch tc {
			case "no":
				enhanceCall(t, s, uid, p.ID, "original")
			case "silence":
				s.sweepEnhance(ctx, map[string]int{})
				if n := len(projectRuns(t, s, p.ID)); n != 0 {
					t.Fatal("didn't wait for the answer")
				}
				old := time.Now().Add(-enhanceAnswerWait - time.Second)
				s.Store.UpdateProject(ctx, p.ID, func(pp *store.Project) error { pp.Enhance.AskedAt = &old; return nil })
				s.sweepEnhance(ctx, map[string]int{})
			default:
				enhanceCall(t, s, uid, p.ID, "enhance")
				fw.status = "failed"
				if tc == "wrong frames" {
					fw.status, fw.frames = "completed", 479
				}
				s.sweepEnhance(ctx, map[string]int{})
				if e := reload(t, s, p.ID).Enhance; e.State != store.EnhanceFailed || e.Error == "" {
					t.Fatalf("%+v", e)
				}
			}
			runs := projectRuns(t, s, p.ID)
			if len(runs) != 1 || runs[0].Source.GCSKey != p.Source.GCSKey || runs[0].Source.Height != 720 {
				t.Fatalf("runs %d %+v", len(runs), runs)
			}
			// the offer stays open
			if e := s.enhanceJSON(reload(t, s, p.ID)); e == nil || e["available"] != true || e["in_use"] != false {
				t.Fatalf("%v", e)
			}
		})
	}
}

// Yes while the video is still being checked: the copy starts by itself.
func TestEnhanceAnsweredEarly(t *testing.T) {
	s, uid, fw, upload := enhanceFixture(t)
	ctx := context.Background()
	p := upload()
	if code, _ := enhanceCall(t, s, uid, p.ID, "enhance", 1440); code != 200 || fw.submits != 0 {
		t.Fatalf("%d, submits %d", code, fw.submits)
	}
	s.refreshAnalyze(ctx, p)
	if got := reload(t, s, p.ID); got.Enhance.State != store.EnhanceRunning || fw.submits != 1 || fw.short != 1440 || len(projectRuns(t, s, p.ID)) != 0 {
		t.Fatalf("%+v submits %d", got.Enhance, fw.submits)
	}
}

func TestEnhanceable(t *testing.T) {
	on := pricing.DefaultsFor("test")
	if pricing.DefaultsFor("prod").EnhanceEnabled {
		t.Fatal("on in prod by default")
	}
	mk := func(w, h int, edit func(*store.Project)) *store.Project {
		p := &store.Project{Method: store.MethodLifelike, Probe: &store.Probe{Width: w, Height: h, DurationS: 60, FPS: 30, NumFrames: 1800}}
		if edit != nil {
			edit(p)
		}
		return p
	}
	for _, tc := range []struct {
		p    *store.Project
		want string
	}{
		{mk(1280, 720, nil), ""},
		{mk(720, 1280, nil), ""},
		{mk(640, 480, nil), ""},
		{mk(1920, 1080, nil), ""},
		{mk(1920, 1080, func(p *store.Project) { p.Probe.DurationS = 301 }), "too_long"},
		{mk(2560, 1440, nil), "large_enough"},
		{mk(320, 240, nil), "too_small"},
		{mk(1280, 720, func(p *store.Project) { p.Probe.DurationS = 601 }), "too_long"},
		{mk(1280, 720, func(p *store.Project) { p.Probe.VFR = true }), "uneven_frame_rate"},
		{mk(1280, 720, func(p *store.Project) { p.Probe.DynamicRange = probe.RangeHLG }), "hdr"},
		{mk(1280, 720, func(p *store.Project) { p.Method = store.MethodClassic }), "project"},
		{mk(1280, 720, func(p *store.Project) { p.Sample = true }), "project"},
	} {
		if ok, why := enhanceable(on, tc.p); why != tc.want || ok != (tc.want == "") {
			t.Errorf("%dx%d: %v %q, want %q", tc.p.Probe.Width, tc.p.Probe.Height, ok, why, tc.want)
		}
	}
	small := pricing.DefaultsFor("test")
	small.EnhanceLargeEnabled = false
	if ok, why := enhanceable(small, mk(1920, 1080, nil)); ok || why != "large_enough" {
		t.Errorf("1080p with large copies off: %v %s", ok, why)
	}
	for _, tc := range []struct {
		w, h  int
		large bool
		want  []int
	}{
		{640, 360, true, []int{1080}}, {720, 1280, true, []int{1080, 1440}}, {1280, 720, false, []int{1080}},
		{1080, 1920, true, []int{1440, 2160}}, {1920, 1080, false, nil},
	} {
		r := on
		if !tc.large {
			r = small
		}
		if got := enhanceSizes(r, mk(tc.w, tc.h, nil)); !slices.Equal(got, tc.want) {
			t.Errorf("%dx%d: %v, want %v", tc.w, tc.h, got, tc.want)
		}
	}
	// a phone video stored sideways: the copy is upright, the crop follows
	p := mk(1280, 720, func(p *store.Project) {
		p.Crop = "720:1280:0:0"
		p.Enhance = &store.Enhance{Choice: store.EnhanceChoiceFree, State: store.EnhanceSucceeded, GCSKey: "k", Width: 1080, Height: 1920}
	})
	useEnhanced(p)
	useEnhanced(p)
	if p.Crop != "1080:1920:0:0" || p.Probe.Width != 1080 || p.EnhancedFrom.Width != 1280 {
		t.Fatalf("%s %+v", p.Crop, p.Probe)
	}
}
