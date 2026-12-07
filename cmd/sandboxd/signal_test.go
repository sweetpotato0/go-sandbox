package main

import (
	"encoding/json"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	sandbox "github.com/sweetpotato0/go-sandbox"
)

func TestHTTPSignalExecutionAndRestart(t *testing.T) {
	requireNative(t)
	cfg := opts()
	cfg.Workspaces["demo"] = t.TempDir()
	cfg.StateFile = filepath.Join(t.TempDir(), "jobs.json")
	signalCommand := "kill -KILL $$"
	if runtime.GOOS == "linux" {
		// 内核以 SIGKILL 终止超出硬 CPU 时限的 PID 命名空间 init。
		signalCommand = "ulimit -t 1 || exit 99; while :; do :; done"
	}
	cfg.Profiles = map[string]sandbox.Profile{
		"term": {Program: "/bin/sh", Args: []string{"-c", signalCommand}},
		"exit": {Program: "/bin/sh", Args: []string{"-c", "exit 137"}},
	}
	r, err := sandbox.New(sandbox.Config{Profiles: cfg.Profiles})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s, err := newService(cfg, "key", r)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	s.sessions, err = sandbox.NewManager(r, sandbox.ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	h := s.handler()
	session := invoke(h, "POST", "/v1/sessions", "", "key").Header().Get("Location")
	check := func(data []byte, term bool) {
		t.Helper()
		var result struct {
			Signal   *int `json:"signal"`
			ExitCode *int `json:"exit_code"`
		}
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		if result.ExitCode == nil {
			t.Fatalf("missing exit code: %s", data)
		}
		if term {
			if result.Signal == nil || *result.Signal != int(syscall.SIGKILL) {
				t.Fatalf("missing signal: %s", data)
			}
		} else if result.Signal != nil || *result.ExitCode != 137 {
			t.Fatalf("normal exit misclassified: %s", data)
		}
	}
	for _, profile := range []string{"term", "exit"} {
		term := profile == "term"
		got := invoke(h, "POST", session+"/exec", `{"profile":"`+profile+`"}`, "key")
		check(got.Body.Bytes(), term)
		req := strings.Replace(body, `"check"`, `"`+profile+`"`, 1)
		res := invoke(h, "POST", "/v1/jobs", req, "key")
		if res.Code != 202 {
			t.Fatal(res)
		}
		s.done.Wait()
		reopened, err := newService(cfg, "key", nil)
		if err != nil {
			t.Fatal(err)
		}
		result := invoke(reopened.handler(), "GET", res.Header().Get("Location"), "", "key")
		check(result.Body.Bytes(), term)
	}
}
