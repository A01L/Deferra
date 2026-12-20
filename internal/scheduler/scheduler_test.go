package scheduler

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/A01L/Deferra/internal/config"
	"github.com/A01L/Deferra/internal/job"
	"github.com/A01L/Deferra/internal/store"
)

func TestDeliverRetryCancel(t *testing.T) {
	var mu sync.Mutex
	got := map[string][]string{}
	fails := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got[r.URL.Path] = append(got[r.URL.Path], r.Method+" "+r.URL.RawQuery+" "+string(b))
		if r.URL.Path == "/flaky" && fails < 2 {
			fails++
			mu.Unlock()
			w.WriteHeader(503)
			return
		}
		mu.Unlock()
		w.WriteHeader(204)
	}))
	defer srv.Close()

	cfg := config.Defaults()
	cfg.RetryBackoff = 50 * time.Millisecond
	cfg.RetryMaxBackoff = 100 * time.Millisecond
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := New(cfg, st, log, "test")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = s.Start(ctx); close(done) }()
	time.Sleep(20 * time.Millisecond)

	str := func(v string) *string { return &v }
	tr := true
	mk := func(path, method, payload, delay string, retry bool) *job.Job {
		sp := &job.Spec{URL: str(srv.URL + path), Method: str(method), Delay: str(delay), Payload: json.RawMessage(payload)}
		if retry {
			sp.RetryOn5xx = &tr
		}
		j, _, err := s.Create(sp)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	a := mk("/a", "POST", `{"x":1}`, "0s", false)
	g := mk("/g", "GET", `{"q":"hi"}`, "0s", false)
	f := mk("/flaky", "PUT", `{}`, "0s", true)
	c := mk("/c", "POST", `{}`, "1h", false)
	if _, err := s.Cancel(c.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	cancel()
	<-done

	check := func(id, want string) *job.Job {
		j, _ := st.Get(id)
		if j.Status != want {
			t.Errorf("%s: status %s want %s (%s)", id, j.Status, want, j.LastError)
		}
		return j
	}
	check(a.ID, job.StatusDone)
	check(g.ID, job.StatusDone)
	if fj := check(f.ID, job.StatusDone); fj.Attempt != 3 {
		t.Errorf("flaky: attempts %d want 3", fj.Attempt)
	}
	check(c.ID, job.StatusCancelled)
	mu.Lock()
	defer mu.Unlock()
	if len(got["/a"]) != 1 || got["/a"][0] != `POST  {"x":1}` {
		t.Errorf("/a got %q", got["/a"])
	}
	if len(got["/g"]) != 1 || got["/g"][0] != "GET q=hi " {
		t.Errorf("/g got %q", got["/g"])
	}
	if len(got["/c"]) != 0 {
		t.Errorf("cancelled job was delivered")
	}
}
