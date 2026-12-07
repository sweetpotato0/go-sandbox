package script_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

func sessionExecutor(t *testing.T, cfg script.Config) *script.Executor {
	t.Helper()
	requireBackend(t)
	e, err := script.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	})
	return e
}

func openSession(t *testing.T, e *script.Executor) *script.Session {
	t.Helper()
	s, err := e.NewSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func runSession(t *testing.T, s *script.Session, profile, source string) string {
	t.Helper()
	var out, diag bytes.Buffer
	result, err := s.Run(t.Context(), profile, source, sandbox.Streams{Stdout: &out, Stderr: &diag})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("执行 %s：%+v，%v，诊断 %s", profile, result, err, &diag)
	}
	return out.String()
}

func TestSessionSharesFilesAcrossProcesses(t *testing.T) {
	e := sessionExecutor(t, script.Config{MaxSourceBytes: 160, MaxFileBytes: 4, MaxSessions: 2})
	s := openSession(t, e)
	if n, err := s.WriteFile(t.Context(), "input", strings.NewReader("yes")); n != 3 || err != nil {
		t.Fatal(n, err)
	}
	if n, err := s.WriteFile(t.Context(), "input", strings.NewReader("12345")); n != 0 || !errors.Is(err, sandbox.ErrFileTooLarge) {
		t.Fatal(n, err)
	}
	runSession(t, s, "shell", "cat input > output\nprintf 12345 > large")
	got := runSession(t, s, "python", "from pathlib import Path\np = Path('output')\np.write_text(p.read_text().upper())\nprint(p.read_text())")
	if got != "YES\n" {
		t.Fatalf("Python 输出 %q", got)
	}
	var out bytes.Buffer
	if _, err := s.ReadFile(t.Context(), "large", &out); !errors.Is(err, sandbox.ErrFileTooLarge) || out.Len() != 0 {
		t.Fatal(err, &out)
	}
	if n, err := s.ReadFile(t.Context(), "output", &out); err != nil || n != 3 || out.String() != "YES" {
		t.Fatal(n, err, &out)
	}
	if _, err := s.Run(t.Context(), "shell", strings.Repeat("#", 161), sandbox.Streams{}); !errors.Is(err, sandbox.ErrFileTooLarge) {
		t.Fatal(err)
	}
	if _, err := s.Run(t.Context(), "typo", "", sandbox.Streams{}); err == nil {
		t.Fatal("接受了未知模式")
	}
	if _, err := s.WriteFile(t.Context(), "../input", strings.NewReader("")); !errors.Is(err, sandbox.ErrInvalidPath) {
		t.Fatal(err)
	}
	separate := openSession(t, e)
	runSession(t, separate, "shell", "test ! -e output")
	if _, err := e.NewSession(t.Context()); !errors.Is(err, sandbox.ErrSessionCapacity) || !errors.Is(err, sandbox.ErrBusy) {
		t.Fatal(err)
	}
	if _, err := e.Run(t.Context(), "shell", "exit 0", sandbox.Streams{}); !errors.Is(err, sandbox.ErrSessionCapacity) {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(t.Context(), "shell", "exit 0", sandbox.Streams{}); !errors.Is(err, sandbox.ErrClosed) {
		t.Fatal(err)
	}
	runSession(t, openSession(t, e), "shell", "test ! -e output")
}

type sessionSignal chan struct{}

func (w sessionSignal) Write(p []byte) (int, error) {
	select {
	case w <- struct{}{}:
	default:
	}
	return len(p), nil
}

func TestSessionRefusesOverlapsAndCloseInterruptsRun(t *testing.T) {
	e := sessionExecutor(t, script.Config{})
	s := openSession(t, e)
	started := make(sessionSignal, 1)
	ended := make(chan error, 1)
	go func() {
		_, err := s.Run(t.Context(), "shell", "printf ready; exec /bin/sleep 20", sandbox.Streams{Stdout: started})
		ended <- err
	}()
	select {
	case <-started:
	case err := <-ended:
		t.Fatalf("脚本未启动：%v", err)
	case <-time.After(8 * time.Second):
		t.Fatal("等待启动超时")
	}
	if _, err := s.WriteFile(t.Context(), "x", strings.NewReader("x")); !errors.Is(err, sandbox.ErrSessionBusy) {
		t.Fatal(err)
	}
	if _, err := s.ReadFile(t.Context(), "script", io.Discard); !errors.Is(err, sandbox.ErrBusy) {
		t.Fatal(err)
	}
	if _, err := s.Run(t.Context(), "shell", "exit 0", sandbox.Streams{}); !errors.Is(err, sandbox.ErrBusy) {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-ended; !errors.Is(err, sandbox.ErrClosed) {
		t.Fatal(err)
	}
}

func TestSessionExpiryReleasesCapacity(t *testing.T) {
	e := sessionExecutor(t, script.Config{MaxLifetime: 30 * time.Millisecond, MaxSessions: 1})
	s := openSession(t, e)
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("会话未到期")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteFile(t.Context(), "x", strings.NewReader("x")); !errors.Is(err, sandbox.ErrClosed) {
		t.Fatal(err)
	}
	run := openSession(t, e)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := run.ReadFile(t.Context(), "x", io.Discard); !errors.Is(err, sandbox.ErrClosed) {
		t.Fatal(err)
	}
	if _, err := e.NewSession(context.Background()); !errors.Is(err, sandbox.ErrClosed) {
		t.Fatal(err)
	}
}

func projectExecutor(t *testing.T, cfg script.Config) (*script.Executor, string) {
	t.Helper()
	requireBackend(t)
	pipLibrary := os.Getenv("GO_SANDBOX_TEST_PIP_LIBRARY")
	if pipLibrary == "" {
		if err := exec.Command("python3", "-I", "-m", "pip", "--version").Run(); err != nil {
			t.Skipf("离线安装测试需要 pip：%v", err)
		}
	}
	house := t.TempDir()
	localWheel(t, house)
	cfg.Python = script.PythonConfig{Wheelhouse: house, PipLibrary: pipLibrary}
	return sessionExecutor(t, cfg), house
}

func TestSessionInstallsLockedPackagesOnlyOnce(t *testing.T) {
	e, house := projectExecutor(t, script.Config{})
	s := openSession(t, e)
	const source = "import demo_greeter\nprint(demo_greeter.message)"
	if out := runSession(t, s, "python-project", source); out != "from local wheel\n" {
		t.Fatal(out)
	}
	lock := filepath.Join(house, "requirements.txt")
	valid, err := os.ReadFile(lock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, []byte("demo-greeter==1.0.0 --hash=sha256:"+strings.Repeat("0", 64)), 0600); err != nil {
		t.Fatal(err)
	}
	if out := runSession(t, s, "python-project", source); out != "from local wheel\n" {
		t.Fatal(out)
	}
	other := openSession(t, e)
	if result, err := other.Run(t.Context(), "python-project", source, sandbox.Streams{}); err == nil || result.ExitCode != -1 {
		t.Fatal(result, err)
	}
	if err := os.WriteFile(lock, valid, 0600); err != nil {
		t.Fatal(err)
	}
	if result, err := other.Run(t.Context(), "python-project", source, sandbox.Streams{}); err == nil || result.ExitCode != -1 {
		t.Fatal(result, err)
	}
	runSession(t, other, "shell", "printf ready > artifact")
	var artifact bytes.Buffer
	if _, err := other.ReadFile(t.Context(), "artifact", &artifact); err != nil || artifact.String() != "ready" {
		t.Fatal(err, &artifact)
	}
	if out := runSession(t, openSession(t, e), "python-project", source); out != "from local wheel\n" {
		t.Fatal(out)
	}
}

func TestSessionPackageSetupRejectsOccupiedDirectory(t *testing.T) {
	e, _ := projectExecutor(t, script.Config{})
	s := openSession(t, e)
	if _, err := s.WriteFile(t.Context(), "deps/demo_greeter.py", strings.NewReader("message = 'old'")); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	result, err := s.Run(t.Context(), "python-project", "import demo_greeter\nprint(demo_greeter.message)", sandbox.Streams{Stdout: &out})
	if err == nil || result.ExitCode != -1 || out.Len() != 0 {
		t.Fatal(result, err, &out)
	}
}

func TestSessionCanInstallAfterQueueFull(t *testing.T) {
	checkInstallRetry(t, -1, sandbox.ErrQueueFull)
}

func TestSessionCanInstallAfterQueueTimeout(t *testing.T) {
	checkInstallRetry(t, 1, context.DeadlineExceeded)
}

func checkInstallRetry(t *testing.T, maxQueued int, want error) {
	t.Helper()
	e, _ := projectExecutor(t, script.Config{MaxConcurrent: 1, MaxQueued: maxQueued, MaxSessions: 2})
	first := openSession(t, e)
	s := openSession(t, e)
	started := make(sessionSignal, 1)
	ended := make(chan error, 1)
	go func() {
		_, err := first.Run(t.Context(), "shell", "printf ready; exec /bin/sleep 20", sandbox.Streams{Stdout: started})
		ended <- err
	}()
	select {
	case <-started:
	case err := <-ended:
		t.Fatalf("脚本未启动：%v", err)
	case <-time.After(8 * time.Second):
		t.Fatal("等待启动超时")
	}
	const source = "import demo_greeter\nprint(demo_greeter.message)"
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	result, err := s.Run(ctx, "python-project", source, sandbox.Streams{})
	if want == context.DeadlineExceeded && result.QueueDuration <= 0 {
		t.Fatal("未记录安装阶段排队时间", result)
	}
	if !errors.Is(err, want) {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-ended; !errors.Is(err, sandbox.ErrClosed) {
		t.Fatal(err)
	}
	if out := runSession(t, s, "python-project", source); out != "from local wheel\n" {
		t.Fatal(out)
	}
}
