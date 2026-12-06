package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sandbox "example.com/go-sandbox"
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
