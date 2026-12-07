package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sandbox "github.com/sweetpotato0/go-sandbox"
)

type executorFunc func(context.Context, sandbox.Request, sandbox.Streams) (sandbox.Result, error)

func (f executorFunc) Run(ctx context.Context, r sandbox.Request, s sandbox.Streams) (sandbox.Result, error) {
	return f(ctx, r, s)
}

func opts() settings {
	return settings{MaxConcurrent: 1, MaxQueued: 0, Retain: 1, MaxOutputBytes: 64, Workspaces: map[string]string{"demo": "/work"}, Profiles: map[string]sandbox.Profile{"check": {}}}
}

func invoke(h http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

const body = `{"workspace":"demo","profile":"check"}`

func TestSubmitStatusCancelBackpressure(t *testing.T) {
	started := make(chan sandbox.Request, 1)
	fn := executorFunc(func(ctx context.Context, r sandbox.Request, streams sandbox.Streams) (sandbox.Result, error) {
		started <- r
		_, _ = io.WriteString(streams.Stdout, "partial")
		<-ctx.Done()
		return sandbox.Result{}, ctx.Err()
	})
	s, err := newService(opts(), "secret", fn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	h := s.handler()
	for _, tt := range []struct {
		token, body string
		status      int
	}{
		{"", body, 401}, {"wrong", body, 401}, {"secret", `{"profile":"check","workspace":"/work"}`, 400},
		{"secret", `{"workspace":"demo","profile":"arbitrary"}`, 400},
		{"secret", `{"workspace":"demo","profile":"check","args":["-x"]}`, 400},
		{"secret", body + " {}", 400}, {"secret", strings.Repeat("x", 5000), 400},
	} {
		if got := invoke(h, "POST", "/v1/jobs", tt.body, tt.token); got.Code != tt.status {
			t.Fatalf("bad status %d for %q", got.Code, tt.token)
		}
	}
	accepted := invoke(h, "POST", "/v1/jobs", body, "secret")
	var j job
	if err := json.Unmarshal(accepted.Body.Bytes(), &j); err != nil {
		t.Fatal(err)
	}
	path := accepted.Header().Get("Location")
	if accepted.Code != 202 || j.ID == "" || path != "/v1/jobs/"+j.ID {
		t.Fatal(accepted)
	}
	select {
	case r := <-started:
		if r.Workspace != "/work" || r.Profile != "check" {
			t.Fatal(r)
		}
	case <-time.After(time.Second):
		t.Fatal("job did not start")
	}
	if got := invoke(h, "POST", "/v1/jobs", body, "secret"); got.Code != 429 {
		t.Fatal(got)
	}
	if got := invoke(h, "DELETE", path, "", "wrong"); got.Code != 401 {
		t.Fatal(got)
	}
	if got := invoke(h, "DELETE", path, "", "secret"); got.Code != 204 {
		t.Fatal(got)
	}
	s.done.Wait()
	got := invoke(h, "GET", path, "", "secret")
	if err := json.Unmarshal(got.Body.Bytes(), &j); err != nil {
		t.Fatal(err)
	}
	if got.Code != 200 || j.State != "canceled" || string(j.Stdout) != "partial" {
		t.Fatal(j)
	}
	if got := invoke(h, "DELETE", path, "", "secret"); got.Code != 204 {
		t.Fatal(got)
	}
	if got := invoke(h, "GET", "/v1/jobs/missing", "", "secret"); got.Code != 404 {
		t.Fatal(got)
	}
	if got := invoke(h, "DELETE", "/v1/jobs/missing", "", "secret"); got.Code != 404 {
		t.Fatal(got)
	}
	s.close()
	if got := invoke(h, "POST", "/v1/jobs", body, "secret"); got.Code != 503 {
		t.Fatal(got)
	}
}

func TestRetainRestartAndNoReplay(t *testing.T) {
	cfg := opts()
	cfg.StateFile = filepath.Join(t.TempDir(), "jobs.json")
	fn := executorFunc(func(ctx context.Context, r sandbox.Request, streams sandbox.Streams) (sandbox.Result, error) {
		_, _ = streams.Stderr.Write([]byte{0xff, 0x01})
		return sandbox.Result{ExitCode: 7, Truncated: true}, nil
	})
	s, err := newService(cfg, "key", fn)
	if err != nil {
		t.Fatal(err)
	}
	h := s.handler()
	first := invoke(h, "POST", "/v1/jobs", body, "key").Header().Get("Location")
	s.done.Wait()
	second := invoke(h, "POST", "/v1/jobs", body, "key").Header().Get("Location")
	s.done.Wait()
	if got := invoke(h, "GET", first, "", "key"); got.Code != 404 {
		t.Fatal(got)
	}
	restored, err := newService(cfg, "key", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := invoke(restored.handler(), "GET", second, "", "key")
	var j job
	if err := json.Unmarshal(got.Body.Bytes(), &j); err != nil {
		t.Fatal(err)
	}
	if got.Code != 200 || j.State != "exited" || j.ExitCode == nil || *j.ExitCode != 7 || !j.Truncated || string(j.Stderr) != string([]byte{0xff, 1}) {
		t.Fatal(j)
	}
	prev := job{ID: "previous", State: "accepted", Accepted: time.Now().UTC()}
	s.jobs[prev.ID] = storedJob{job: prev}
	if err := saveSnapshot(s.cfg.StateFile, s.jobs); err != nil {
		t.Fatal(err)
	}
	restored, err = newService(cfg, "key", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored.jobs) != 1 || restored.jobs[prev.ID].State != "interrupted" {
		t.Fatal(restored.jobs)
	}
	info, err := os.Stat(cfg.StateFile)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(info, err)
	}
}

func TestLoadAndLock(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "config.json")
	b, err := json.Marshal(map[string]any{"workspaces": map[string]string{"work": dir}, "profiles": map[string]sandbox.Profile{"noop": {Program: "/bin/echo"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, b, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, rc, err := load(file)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:8090" || rc.MaxDuration != 2*time.Minute || rc.Profiles["noop"].Program != "/bin/echo" || rc.MaxConcurrent != 1 || rc.MaxQueued != 4 {
		t.Fatal(cfg, rc)
	}
	if _, err := newService(cfg, "", nil); err == nil {
		t.Fatal("missing token accepted")
	}
	path := filepath.Join(dir, "snapshot")
	unlock, err := lockState(path)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := lockState(path); err == nil {
		other()
		t.Fatal("two writers locked the snapshot")
	}
	unlock()
	unlock, err = lockState(path)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

func TestRunnerFailuresAndAdmissionPersistence(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want string
	}{{context.DeadlineExceeded, "timed_out"}, {sandbox.ErrClosed, "canceled"}, {errors.New("backend unavailable"), "failed"}} {
		fn := executorFunc(func(context.Context, sandbox.Request, sandbox.Streams) (sandbox.Result, error) {
			return sandbox.Result{}, tt.err
		})
		s, err := newService(opts(), "key", fn)
		if err != nil {
			t.Fatal(err)
		}
		path := invoke(s.handler(), "POST", "/v1/jobs", body, "key").Header().Get("Location")
		s.done.Wait()
		var j job
		if err := json.Unmarshal(invoke(s.handler(), "GET", path, "", "key").Body.Bytes(), &j); err != nil || j.State != tt.want {
			t.Fatal(j, err)
		}
	}
	s, err := newService(opts(), "key", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.cfg.StateFile = filepath.Join(t.TempDir(), "missing", "state")
	if got := invoke(s.handler(), "POST", "/v1/jobs", body, "key"); got.Code != 503 || len(s.jobs) != 0 {
		t.Fatal(got, s.jobs)
	}
}

func TestIdempotency(t *testing.T) {
	cfg := opts()
	cfg.Profiles["check"] = sandbox.Profile{AllowArgs: true}
	cfg.StateFile = filepath.Join(t.TempDir(), "jobs")
	runs := make(chan sandbox.Request, 8)
	goOn := make(chan struct{})
	fn := executorFunc(func(ctx context.Context, r sandbox.Request, _ sandbox.Streams) (sandbox.Result, error) {
		runs <- r
		<-goOn
		return sandbox.Result{}, nil
	})
	s, err := newService(cfg, "key", fn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { close(goOn); s.close() }()
	submit := func(svc *service, key, b string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/v1/jobs", strings.NewReader(b))
		r.Header.Set("Authorization", "Bearer key")
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		svc.handler().ServeHTTP(w, r)
		return w
	}
	const input = `{"workspace":"demo","profile":"check","args":["filename"]}`
	if got := submit(s, strings.Repeat("x", 257), input); got.Code != 400 {
		t.Fatal(got)
	}
	if got := submit(s, "a", `{"workspace":"demo","profile":"check","args":["a\u0000b"]}`); got.Code != 400 {
		t.Fatal(got)
	}
	original := submit(s, "a", input)
	if original.Code != 202 {
		t.Fatal(original)
	}
	if got := submit(s, "a", input); got.Code != 200 || got.Header().Get("Location") != original.Header().Get("Location") {
		t.Fatal(got)
	}
	for _, conflict := range []string{body, `{"workspace":"other","profile":"check"}`, `{"workspace":"demo","profile":"other"}`} {
		if got := submit(s, "a", conflict); got.Code != 409 {
			t.Fatal(got)
		}
	}
	if r := <-runs; len(r.Args) != 1 || r.Args[0] != "filename" {
		t.Fatal(r)
	}
	restored, err := newService(cfg, "key", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := submit(restored, "a", input)
	if got.Code != 200 || got.Header().Get("Location") != original.Header().Get("Location") || !strings.Contains(got.Body.String(), "interrupted") {
		t.Fatal(got)
	}
	if got := submit(restored, "a", body); got.Code != 409 {
		t.Fatal(got)
	}
}

func TestRejectUnusableConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if _, _, err := load(path); err == nil {
		t.Fatal("missing configuration accepted")
	}
	for _, patch := range []map[string]any{
		{"profiles": map[string]sandbox.Profile{}}, {"workspaces": map[string]string{"relative": "dir"}},
		{"workspaces": map[string]string{"root": "/"}}, {"workspaces": map[string]string{"missing": filepath.Join(dir, "missing")}},
		{"max_duration": "0s"}, {"max_queued": -1}, {"max_concurrent": int(^uint(0) >> 1)},
		{"max_output_bytes": 0}, {"workspaces": map[string]string{"file": path}}, {"unknown": 123},
	} {
		base := map[string]any{"workspaces": map[string]string{"demo": dir}, "profiles": map[string]sandbox.Profile{"cat": {Program: "/bin/cat"}}}
		for k, v := range patch {
			base[k] = v
		}
		b, err := json.Marshal(base)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := load(path); err == nil {
			t.Fatalf("unexpectedly accepted %s", b)
		}
	}
}

func TestRestoreValidatesSnapshotAndCurrentBudget(t *testing.T) {
	cfg := opts()
	cfg.StateFile = filepath.Join(t.TempDir(), "jobs")
	for _, invalid := range []string{"broken", "null", `{"wrong":{"id":"other"}}`} {
		if err := os.WriteFile(cfg.StateFile, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := newService(cfg, "key", nil); err == nil {
			t.Fatalf("restored invalid snapshot %s", invalid)
		}
	}
	j := storedJob{job: job{ID: "old", State: "exited", Ended: time.Now().UTC(), Stdout: []byte("abcdef"), Stderr: []byte("ghijk")}}
	b, err := json.Marshal(map[string]storedJob{"old": j})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.StateFile, b, 0600); err != nil {
		t.Fatal(err)
	}
	cfg.MaxOutputBytes = 7
	s, err := newService(cfg, "key", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.jobs["old"]; string(got.Stdout) != "abcdef" || string(got.Stderr) != "g" || !got.Truncated {
		t.Fatal(got)
	}
}
