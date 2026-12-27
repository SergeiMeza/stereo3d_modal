package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func sink(t *testing.T) (*Slack, *[]string) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		got = append(got, b["text"])
	}))
	t.Cleanup(srv.Close)
	s := NewSlack(srv.URL, "prod")
	s.AdminURL = "https://admin.example"
	return s, &got
}

func TestMessageSaysWhatToDoAndLinksTheAccount(t *testing.T) {
	s, got := sink(t)
	uid := strings.Repeat("aB3d", 7)
	s.Alert(context.Background(), "rc_grant_failed", "not granted for `"+uid+"`")
	want := ":red_circle: *A paid plan didn't unlock Pro in the app*\nnot granted for `" + uid + "`\n→ "
	if len(*got) != 1 || !strings.HasPrefix((*got)[0], want) ||
		!strings.Contains((*got)[0], "<https://admin.example/accounts/"+uid+"|Open the account>") ||
		!strings.HasSuffix((*got)[0], "`rc_grant_failed`") {
		t.Fatalf("got %q", *got)
	}
}

func TestTheSameWordsArePostedOnce(t *testing.T) {
	s, got := sink(t)
	for i := 0; i < 60; i++ {
		s.Alert(context.Background(), "refund", "Refund $3.00 · c1")
	}
	s.Alert(context.Background(), "refund", "Refund $3.00 · c2")
	if len(*got) != 2 {
		t.Fatalf("%d messages, want 2", len(*got))
	}
	now := time.Now()
	if s.repeated("x", now) || !s.repeated("x", now.Add(repeatAfter-time.Minute)) || s.repeated("x", now.Add(repeatAfter)) {
		t.Error("a message may come back after repeatAfter, not sooner")
	}
}

// Every kind in the code has a title and says what to do.
func TestEveryKindIsInTheGuide(t *testing.T) {
	call := regexp.MustCompile(`(?:Alert|noticeOwner|remind)\((?:ctx, )?(?:cs, )?"([A-Za-z0-9_.]+)"`)
	n := 0
	files, _ := filepath.Glob("../api/*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range call.FindAllStringSubmatch(string(src), -1) {
			n++
			if _, ok := guide[m[1]]; !ok {
				t.Errorf("%s posts %q, which guide.go doesn't have", filepath.Base(f), m[1])
			}
		}
	}
	if n < 45 {
		t.Errorf("found only %d calls: the pattern no longer matches the code", n)
	}
	for kind, g := range guide {
		if g.title == "" || (g.level == needsYou && g.do == "") {
			t.Errorf("%s needs a title, and what to do", kind)
		}
	}
}
