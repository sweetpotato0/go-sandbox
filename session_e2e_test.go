//go:build darwin || linux

package sandbox_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	sandbox "github.com/sweetpotato0/go-sandbox"
)

// Exercise the same API and native runtime an embedding service uses.
func TestManagedSessionNativeLifecycle(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("nsjail"); err != nil {
			t.Skip("requires nsjail on PATH")
		}
	}
	runner, err := sandbox.New(sandbox.Config{Profiles: map[string]sandbox.Profile{
		"prepare": {Program: "/bin/sh", Args: []string{"-c", "cat input.txt > output.txt && printf '%s' ' world' >> output.txt"}},
		"read":    {Program: "/bin/cat", Args: []string{"output.txt"}},
		"empty":   {Program: "/bin/sh", Args: []string{"-c", "test ! -e input.txt && test ! -e output.txt"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runner.Close)
	base := t.TempDir()
	if err := os.Chmod(base, 0700); err != nil {
		t.Fatal(err)
	}
	manager, err := sandbox.NewManager(runner, sandbox.ManagerOptions{BaseDir: base})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx := t.Context()
	first, err := manager.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID() == "" || first.ID() == second.ID() || !first.ExpiresAt().After(time.Now()) {
		t.Fatalf("unexpected session metadata: %q, %q, %s", first.ID(), second.ID(), first.ExpiresAt())
	}
	reopened, err := manager.Lookup(first.ID())
	if err != nil {
		t.Fatal(err)
	}
	if n, err := reopened.WriteFile(ctx, "input.txt", strings.NewReader("hello")); err != nil || n != 5 {
		t.Fatalf("upload: %d bytes, %v", n, err)
	}
	run := func(session *sandbox.Session, profile string) string {
		t.Helper()
		var out, diag bytes.Buffer
		r, err := session.Run(ctx, profile, nil, sandbox.Streams{Stdout: &out, Stderr: &diag})
		if err != nil || r.ExitCode != 0 || r.Truncated {
			t.Fatalf("run %s: %+v, %v, stderr=%q", profile, r, err, &diag)
		}
		return out.String()
	}
	run(first, "prepare")
	if got := run(reopened, "read"); got != "hello world" {
		t.Fatalf("second command read %q", got)
	}
	var data bytes.Buffer
	if n, err := first.ReadFile(ctx, "output.txt", &data); err != nil || n != 11 || data.String() != "hello world" {
		t.Fatalf("download: %d bytes, %q, %v", n, &data, err)
	}
	run(second, "empty")
	requireManagedFileCount(t, base, "output.txt", 1)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	requireManagedFileCount(t, base, "output.txt", 0)
	if _, err := manager.Lookup(first.ID()); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("lookup after close: %v", err)
	}
	if _, err := first.Run(ctx, "empty", nil, sandbox.Streams{}); !errors.Is(err, sandbox.ErrClosed) {
		t.Fatalf("run after close: %v", err)
	}
	run(second, "empty")
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "output.txt"), []byte("caller-owned"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	r, err := runner.Run(ctx, sandbox.Request{Workspace: work, Profile: "read"}, sandbox.Streams{Stdout: &out})
	if err != nil || r.ExitCode != 0 || out.String() != "caller-owned" {
		t.Fatalf("existing Runner after manager close: %+v, %q, %v", r, &out, err)
	}
}

func requireManagedFileCount(t *testing.T, base, name string, want int) {
	t.Helper()
	var count int
	err := filepath.WalkDir(base, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Name() == name {
			count++
		}
		return err
	})
	if err != nil || count != want {
		t.Fatalf("managed file %s: count %d, want %d, err %v", name, count, want, err)
	}
}
