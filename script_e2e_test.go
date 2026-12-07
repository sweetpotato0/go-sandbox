//go:build darwin || linux

package sandbox_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"testing"
	"time"

	sandbox "github.com/sweetpotato0/go-sandbox"
)

func newScriptTestManager(t *testing.T, outputLimit int64) (*sandbox.Manager, string) {
	t.Helper()
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("nsjail"); err != nil {
			t.Skip("requires nsjail on PATH")
		}
	}
	runner, err := sandbox.New(sandbox.Config{
		Profiles:       map[string]sandbox.Profile{"shell": {Program: "/bin/sh", Args: []string{sandbox.ScriptFile}}},
		MaxOutputBytes: outputLimit,
		MaxDuration:    15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runner.Close)
	base := t.TempDir()
	if err := os.Chmod(base, 0700); err != nil {
		t.Fatal(err)
	}
	manager, err := sandbox.NewManager(runner, sandbox.ManagerOptions{BaseDir: base, MaxSessions: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Error(err)
		}
	})
	return manager, base
}

func TestRunScriptNativeExitAndPrivateWorkspace(t *testing.T) {
	manager, base := newScriptTestManager(t, 64)
	var stdout, stderr bytes.Buffer
	result, err := manager.RunScript(t.Context(), "shell", `printf 'for this call' > artifact
printf 'script output'
printf 'script diagnostic' >&2
exit 17
`, sandbox.Streams{Stdout: &stdout, Stderr: &stderr})
	if err != nil || result.ExitCode != 17 || result.Truncated || stdout.String() != "script output" || stderr.String() != "script diagnostic" {
		t.Fatalf("first script: result=%+v error=%v stdout=%q stderr=%q", result, err, &stdout, &stderr)
	}
	requireManagedFileCount(t, base, "artifact", 0)
	requireManagedFileCount(t, base, sandbox.ScriptFile, 0)
	stdout.Reset()
	result, err = manager.RunScript(t.Context(), "shell", `test ! -e artifact && printf 'fresh workspace'`, sandbox.Streams{Stdout: &stdout})
	if err != nil || result.ExitCode != 0 || result.Truncated || stdout.String() != "fresh workspace" {
		t.Fatalf("second script: result=%+v error=%v stdout=%q", result, err, &stdout)
	}
}

func TestRunScriptNativeOutputLimit(t *testing.T) {
	const limit = 12
	manager, _ := newScriptTestManager(t, limit)
	var stdout, stderr bytes.Buffer
	result, err := manager.RunScript(t.Context(), "shell", "printf 1234567890; printf ABCDEFGHIJ >&2", sandbox.Streams{Stdout: &stdout, Stderr: &stderr})
	// Whichever stream the OS delivers first uses the shared budget first.
	if err != nil || result.ExitCode != 0 || !result.Truncated || stdout.Len()+stderr.Len() != limit || stdout.Len() == 0 || stderr.Len() == 0 {
		t.Fatalf("result=%+v error=%v stdout=%q stderr=%q", result, err, &stdout, &stderr)
	}
}

type scriptStarted struct {
	once  sync.Once
	ready chan struct{}
}

func (s *scriptStarted) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.ready) })
	return len(p), nil
}

func TestRunScriptNativeCancelReclaimsSession(t *testing.T) {
	manager, base := newScriptTestManager(t, 64)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	signal := &scriptStarted{ready: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := manager.RunScript(ctx, "shell", "printf data > artifact\nprintf ready\nexec /bin/sleep 30", sandbox.Streams{Stdout: signal})
		done <- err
	}()
	select {
	case <-signal.ready:
	case err := <-done:
		t.Fatalf("script exited before cancellation: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("script did not start")
	}
	requireManagedFileCount(t, base, "artifact", 1)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled script: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("script cancellation did not complete")
	}
	requireManagedFileCount(t, base, sandbox.ScriptFile, 0)
	requireManagedFileCount(t, base, "artifact", 0)
	result, err := manager.RunScript(t.Context(), "shell", "exit 0", sandbox.Streams{})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("sole session slot was not reusable: %+v %v", result, err)
	}
}
