package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sandbox "github.com/sweetpotato0/go-sandbox"
)

func TestTerminalWriteFailureRetriesWithoutReexecution(t *testing.T) {
	cfg := opts()
	dir := t.TempDir()
	cfg.StateFile = filepath.Join(dir, "snapshot")
	finish, ran := make(chan struct{}), make(chan struct{}, 2)
	s, err := newService(cfg, "key", executorFunc(func(ctx context.Context, _ sandbox.Request, _ sandbox.Streams) (sandbox.Result, error) {
		ran <- struct{}{}
		<-finish
		return sandbox.Result{ExitCode: 7}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	h := s.handler()
	r := invoke(h, "POST", "/v1/jobs", body, "key")
	if r.Code != 202 {
		t.Fatal(r)
	}
	<-ran
	if err := os.Rename(dir, dir+"-away"); err != nil {
		t.Fatal(err)
	}
	defer os.Rename(dir+"-away", dir)
	close(finish)
	path := r.Header().Get("Location")
	until := time.Now().Add(time.Second * 2)
	for {
		got := invoke(h, "GET", path, "", "key")
		if got.Code == 503 && strings.Contains(got.Body.String(), "state_unavailable") {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("expected recoverable persistence error: %d %s", got.Code, got.Body.String())
		}
		time.Sleep(time.Millisecond * 10)
	}
	if err := os.Rename(dir+"-away", dir); err != nil {
		t.Fatal(err)
	}
	s.done.Wait()
	restarted, err := newService(cfg, "key", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := invoke(restarted.handler(), "GET", path, "", "key")
	if got.Code != 200 || !strings.Contains(got.Body.String(), `"exit_code":7`) {
		t.Fatal(got.Body.String())
	}
	select {
	case <-ran:
		t.Fatal("user program repeated")
	default:
	}
}

type slowHTTPWriter struct {
	*httptest.ResponseRecorder
	writing chan struct{}
	resume  chan struct{}
}

func (w *slowHTTPWriter) Write(p []byte) (int, error) {
	close(w.writing)
	<-w.resume
	return w.ResponseRecorder.Write(p)
}

func TestSlowSessionReplyReleasesRunner(t *testing.T) {
	requireNative(t)
	cfg := opts()
	cfg.Profiles = map[string]sandbox.Profile{"check": {Program: "/bin/echo", Args: []string{"result"}}}
	cfg.Workspaces["demo"] = t.TempDir()
	runner, err := sandbox.New(sandbox.Config{Profiles: cfg.Profiles})
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()
	s, err := newService(cfg, "key", runner)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	s.sessions, err = sandbox.NewManager(runner, sandbox.ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	h := s.handler()
	path := invoke(h, "POST", "/v1/sessions", "", "key").Header().Get("Location")
	req := httptest.NewRequest("POST", path+"/exec", strings.NewReader(`{"profile":"check"}`))
	req.Header.Set("Authorization", "Bearer key")
	slow := &slowHTTPWriter{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(slow, req) }()
	defer func() { close(slow.resume); <-done }()
	select {
	case <-slow.writing:
	case <-time.After(2 * time.Second):
		t.Fatal("no result arrived")
	}
	got := invoke(h, "POST", "/v1/jobs", body, "key")
	if got.Code != http.StatusAccepted {
		t.Fatalf("completed session still occupies execution slot: %d", got.Code)
	}
}

func TestSlowCommitKeepsPublishedIndexAvailable(t *testing.T) {
	cfg := opts()
	cfg.MaxConcurrent = 3
	pause := make(chan struct{})
	started := make(chan struct{})
	resume := make(chan struct{})
	cfg.StateFile = filepath.Join(t.TempDir(), "snapshot")
	s, err := newService(cfg, "key", executorFunc(func(ctx context.Context, req sandbox.Request, _ sandbox.Streams) (sandbox.Result, error) {
		select {
		case <-pause:
		case <-ctx.Done():
			return sandbox.Result{}, ctx.Err()
		}
		return sandbox.Result{}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	h := s.handler()
	writes := 0
	s.writeSnapshot = func(path string, jobs map[string]storedJob) error {
		writes++
		if writes == 2 {
			close(started)
			<-resume
		}
		return saveSnapshot(path, jobs)
	}
	first := invoke(h, "POST", "/v1/jobs", body, "key").Header().Get("Location")
	reply := make(chan *httptest.ResponseRecorder, 1)
	go func() { reply <- invoke(h, "POST", "/v1/jobs", body, "key") }()
	<-started
	finished := make(chan [2]int, 1)
	go func() {
		finished <- [2]int{invoke(h, "GET", first, "", "key").Code, invoke(h, "DELETE", first, "", "key").Code}
	}()
	select {
	case codes := <-finished:
		if codes != [2]int{200, 204} {
			t.Error(codes)
		}
	case <-time.After(time.Second):
		t.Error("snapshot blocks reading or canceling previously admitted jobs")
	}
	select {
	case r := <-reply:
		t.Errorf("accept acknowledged before durable write: %v", r.Code)
	default:
	}
	close(resume)
	if r := <-reply; r.Code != 202 {
		t.Error(r)
	}
	close(pause)
}

func TestFailedTerminalBlocksAdmissionsAndReportsShutdown(t *testing.T) {
	s, err := newService(opts(), "key", executorFunc(func(context.Context, sandbox.Request, sandbox.Streams) (sandbox.Result, error) {
		return sandbox.Result{}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	fail := errors.New("durability unavailable")
	s.writeSnapshot = func(_ string, jobs map[string]storedJob) error {
		for _, j := range jobs {
			if !j.Ended.IsZero() {
				return fail
			}
		}
		return nil
	}
	submit := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/jobs", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer key")
		req.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		s.handler().ServeHTTP(w, req)
		return w
	}
	r := submit("repeat")
	if r.Code != 202 {
		t.Fatal(r)
	}
	limit := time.Now().Add(2 * time.Second)
	for invoke(s.handler(), "GET", r.Header().Get("Location"), "", "key").Code != 503 {
		if time.Now().After(limit) {
			t.Fatal("storage fault invisible")
		}
		time.Sleep(time.Millisecond)
	}
	for _, key := range []string{"repeat", "next"} {
		got := submit(key)
		if got.Code != 503 || !strings.Contains(got.Body.String(), "state_unavailable") {
			t.Error(got)
		}
	}
	if err := s.close(); !errors.Is(err, fail) {
		t.Fatal(err)
	}
}

func TestLimitedAdmissionWhileWriterBlocked(t *testing.T) {
	s, err := newService(opts(), "key", executorFunc(func(context.Context, sandbox.Request, sandbox.Streams) (sandbox.Result, error) {
		return sandbox.Result{}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	entered, release := make(chan struct{}), make(chan struct{})
	once := true
	s.writeSnapshot = func(string, map[string]storedJob) error {
		if once {
			once = false
			close(entered)
			<-release
		}
		return nil
	}
	written := make(chan *httptest.ResponseRecorder, 1)
	go func() { written <- invoke(s.handler(), "POST", "/v1/jobs", body, "key") }()
	<-entered
	w := invoke(s.handler(), "POST", "/v1/jobs", body, "key")
	close(release)
	if w.Code != 429 || !strings.Contains(w.Body.String(), "admission_busy") {
		t.Fatal(w)
	}
	if w := <-written; w.Code != 202 {
		t.Fatal(w)
	}
}

func TestTrimEqualEndTimes(t *testing.T) {
	now := time.Now()
	jobs := map[string]storedJob{"A": {job: job{ID: "A", Ended: now}}, "B": {job: job{ID: "B", Ended: now}}}
	trim(jobs, 1)
	if len(jobs) != 1 || jobs["B"].ID != "B" {
		t.Fatal(jobs)
	}
}
