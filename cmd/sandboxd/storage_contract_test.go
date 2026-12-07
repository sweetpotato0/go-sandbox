package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sandbox "github.com/sweetpotato0/go-sandbox"
)

func TestSnapshotIOFailuresPreserveGeneration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "record")
	before := map[string]storedJob{"old": {job: job{ID: "old", State: "accepted"}}}
	if err := saveSnapshot(path, before); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	bad := map[string]storedJob{"new": {job: job{Accepted: time.Date(12000, 1, 1, 0, 0, 0, 0, time.UTC)}}}
	if err := saveSnapshot(path, bad); err == nil {
		t.Error("invalid timestamp published")
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(data) {
		t.Fatal(err, string(after))
	}
	// A file as the snapshot parent and a directory as the destination exercise
	// staging and publishing failures on both Linux and macOS, even as root.
	if err := saveSnapshot(filepath.Join(path, "nested"), before); err == nil {
		t.Fatal("staged in a regular file")
	}
	if err := saveSnapshot(dir, before); err == nil {
		t.Fatal("replaced directory")
	}
	if err := os.Symlink("loop", filepath.Join(dir, "loop")); err != nil {
		t.Fatal(err)
	}
	cfg := opts()
	cfg.StateFile = filepath.Join(dir, "loop")
	if _, err := newService(cfg, "token", nil); err == nil {
		t.Fatal("unreadable snapshot accepted")
	}
}

type listenerFailure struct {
	net.Listener
	cause error
}

func (l listenerFailure) Accept() (net.Conn, error) { return nil, l.cause }

func TestStartupFailureClosesResources(t *testing.T) {
	requireNative(t)
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "settings")
	token := "key"
	save := func(patch func(*settings)) {
		cfg := opts()
		cfg.Listen = "127.0.0.1:0"
		cfg.MaxDuration = "10s"
		cfg.Workspaces = nil
		cfg.Profiles = map[string]sandbox.Profile{"noop": {Program: "/bin/echo"}}
		cfg.StateFile = filepath.Join(dir, "state")
		if patch != nil {
			patch(&cfg)
		}
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgFile, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	failed := errors.New("listener unavailable")
	for _, tc := range []struct {
		name   string
		config func(*settings)
		token  string
		want   string
	}{
		{"missing configuration", nil, token, "no such file"},
		{"invalid program", func(c *settings) { c.Profiles["bad"] = sandbox.Profile{Program: "relative"} }, token, "profile"},
		{"lock parent missing", func(c *settings) { c.StateFile = filepath.Join(dir, "absent", "snapshot") }, token, "no such file"},
		{"token missing", func(c *settings) {}, "", "SANDBOXD_TOKEN"},
		{"bad session policy", func(c *settings) { c.Sessions.MaxLifetime = "never" }, token, "max_lifetime"},
		{"session parent missing", func(c *settings) { c.Sessions.BaseDir = filepath.Join(dir, "missing") }, token, "no such file"},
		{"listen failed", func(c *settings) {}, token, failed.Error()},
		{"accept failed", func(c *settings) {}, token, failed.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SANDBOXD_TOKEN", tc.token)
			if tc.config != nil {
				save(tc.config)
			}
			err := serve(t.Context(), cfgFile, func(network, addr string) (net.Listener, error) {
				if tc.name == "accept failed" {
					l, err := net.Listen(network, addr)
					if err != nil {
						return nil, err
					}
					return listenerFailure{l, failed}, nil
				}
				return nil, failed
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}
	unlock, err := lockState(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

func TestSessionErrorsWhileRunnerOrClientsBusy(t *testing.T) {
	requireNative(t)
	cfg := opts()
	cfg.Profiles = map[string]sandbox.Profile{"broken": {Program: "/no/such/program"}, "check": {Program: "/bin/echo"}}
	runner, err := sandbox.New(sandbox.Config{Profiles: cfg.Profiles})
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()
	s, err := newService(cfg, "key", executorFunc(func(ctx context.Context, _ sandbox.Request, _ sandbox.Streams) (sandbox.Result, error) {
		<-ctx.Done()
		return sandbox.Result{}, ctx.Err()
	}))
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
	session := invoke(h, "POST", "/v1/sessions", "", "key").Header().Get("Location")
	exec := func(mode string) (int, string) {
		w := invoke(h, "POST", session+"/exec", fmt.Sprintf(`{"profile":%q}`, mode), "key")
		return w.Code, w.Body.String()
	}
	if got, _ := exec("broken"); got != 500 {
		t.Fatal(got)
	}
	request := invoke(h, "POST", "/v1/jobs", body, "key")
	if got, _ := exec("check"); got != 429 {
		t.Fatal(got)
	}
	path := request.Header().Get("Location")
	invoke(h, "DELETE", path, "", "key")
	s.done.Wait()
	resume := make(chan struct{})
	defer close(resume)
	for range cap(s.responses) {
		entered := make(chan struct{})
		w := &slowHTTPWriter{httptest.NewRecorder(), entered, resume}
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer key")
		go h.ServeHTTP(w, r)
		<-entered
	}
	if got, msg := exec("check"); got != 429 || !strings.Contains(msg, "response_busy") {
		t.Fatal(got, msg)
	}
	if w := invoke(h, "GET", path, "", "key"); w.Code != 429 || !strings.Contains(w.Body.String(), "response_busy") {
		t.Fatal(w)
	}
	s.close()
	if got, _ := exec("check"); got != 410 {
		t.Fatal(got)
	}
}

func TestWorkspaceCleanupFaultAndTransferDeadlines(t *testing.T) {
	requireNative(t)
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	cfg := opts()
	cfg.Profiles = map[string]sandbox.Profile{"check": {Program: "/bin/echo"}}
	runner, err := sandbox.New(sandbox.Config{Profiles: cfg.Profiles})
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()
	s, err := newService(cfg, "key", runner)
	if err != nil {
		t.Fatal(err)
	}
	m, err := sandbox.NewManager(runner, sandbox.ManagerOptions{MaxLifetime: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	s.sessions = m
	session, err := m.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var deadline time.Time
	stop := transferDeadline(t.Context(), session, time.Hour, func(d time.Time) error { deadline = d; return errors.New("unavailable") })
	stop()
	if deadline != session.ExpiresAt() {
		t.Fatal("transfer deadline exceeded session lifetime")
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 {
		t.Fatalf("manager private directory: %v %v", entries, err)
	}
	path := filepath.Join(root, entries[0].Name())
	if err := os.Rename(path, path+"-saved"); err != nil {
		t.Fatal(err)
	}
	defer os.Rename(path+"-saved", path)
	if err := os.Symlink(filepath.Base(path), path); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	w := invoke(s.handler(), "DELETE", "/v1/sessions/"+session.ID(), "", "key")
	if w.Code != 500 {
		t.Fatalf("cleanup error reported as %d", w.Code)
	}
}
