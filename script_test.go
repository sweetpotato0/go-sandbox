package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestRunScriptWritesLiteralSourceAndClosesSession(t *testing.T) {
	const code = "printf '%s\\n' \"$HOME\"\nexit 7\n"
	var firstWorkspace string
	cfg := testConfig()
	cfg.Profiles["task"] = Profile{Program: "/bin/sh", Args: []string{ScriptFile}}
	r := testRunner(t, cfg, func(_ context.Context, in invocation, stdout, stderr io.Writer) (int, error) {
		data, err := os.ReadFile(filepath.Join(in.Workspace, ScriptFile))
		if err != nil || string(data) != code || len(in.Profile.Args) != 1 || in.Profile.Args[0] != ScriptFile {
			t.Fatalf("unexpected script, arguments or read error: %q %q %v", data, in.Profile.Args, err)
		}
		if in.Workspace == firstWorkspace {
			t.Fatal("two requests shared a workspace")
		}
		firstWorkspace = in.Workspace
		io.WriteString(stdout, "out")
		io.WriteString(stderr, "err")
		return 7, nil
	})
	manager, err := NewManager(r, ManagerOptions{MaxSessions: 1, MaxFileBytes: int64(len(code))})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	for range 2 {
		var out, diag bytes.Buffer
		got, err := manager.RunScript(t.Context(), "task", code, Streams{&out, &diag})
		if err != nil || got.ExitCode != 7 || got.Truncated || out.String() != "out" || diag.String() != "err" {
			t.Fatalf("got %+v %v %q %q", got, err, &out, &diag)
		}
		if _, err := os.Stat(firstWorkspace); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("workspace cleanup: %v", err)
		}
	}
}

func TestRunScriptFailureAndLimits(t *testing.T) {
	calls := 0
	r := testRunner(t, testConfig(), func(ctx context.Context, in invocation, _, _ io.Writer) (int, error) {
		calls++
		return -1, io.ErrUnexpectedEOF
	})
	manager, err := NewManager(r, ManagerOptions{MaxFileBytes: 3, MaxSessions: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	if res, err := manager.RunScript(t.Context(), "task", "你好", Streams{}); !errors.Is(err, ErrFileTooLarge) || res.ExitCode != -1 {
		t.Fatalf("size check: %+v %v", res, err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := manager.RunScript(canceled, "task", "1", Streams{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := manager.RunScript(t.Context(), "unknown", "1", Streams{}); err == nil {
		t.Fatal("unknown profile accepted")
	}
	if calls != 0 {
		t.Fatal("invalid request started a command")
	}
	if res, err := manager.RunScript(t.Context(), "task", "123", Streams{}); res.ExitCode != -1 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("start failure: %+v %v", res, err)
	}
	if len(manager.sessions) != 0 {
		t.Fatal("failed script retained a session")
	}
}

func TestWriteScriptPreservesPreviousSourceOnLimit(t *testing.T) {
	session := fileSession(t, 4)
	if err := session.WriteScript(t.Context(), "prev"); err != nil {
		t.Fatal(err)
	}
	if err := session.WriteScript(t.Context(), "oversize"); !errors.Is(err, ErrFileTooLarge) {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := session.ReadFile(t.Context(), ScriptFile, &out); err != nil || out.String() != "prev" {
		t.Fatal(err, &out)
	}
}
