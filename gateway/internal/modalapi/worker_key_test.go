package modalapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWorkerKeySentOnlyWhenSet(t *testing.T) {
	got := "unset"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Worker-Key")
		w.Write([]byte(`{"job_id":"a","status":"pending"}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "", "")
	for _, want := range []string{"", "k1"} {
		t.Setenv("WORKER_KEY", want)
		if _, err := c.GetJob(context.Background(), "a"); err != nil || got != want {
			t.Fatalf("%q, %v; want %q", got, err, want)
		}
	}
}
