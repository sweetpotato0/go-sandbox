package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/sweetpotato0/go-sandbox"
)

func requireBackend(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("nsjail"); err != nil {
			t.Skip("运行脚本需要 nsjail")
		}
	} else if runtime.GOOS != "darwin" {
		t.Skip("运行脚本需要 macOS 或 Linux")
	}
}

func TestRawSourceAndStreams(t *testing.T) {
	requireBackend(t)
	t.Setenv("SANDBOX_TRACE", "")
	t.Setenv("SANDBOX_PYTHON", filepath.Join(t.TempDir(), "missing"))
	const source = "printf '%s\\n' '{\"值\": \"$HOME\"}'\nprintf 'diagnostic' >&2\nexit 7"
	name := filepath.Join(t.TempDir(), "source.sh")
	if err := os.WriteFile(name, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var out, stderr bytes.Buffer
	code, err := run(t.Context(), []string{"shell"}, file, &out, &stderr)
	if err != nil || code != 7 || out.String() != "{\"值\": \"$HOME\"}\n" || stderr.String() != "diagnostic" {
		t.Fatalf("exit=%d stdout=%q stderr=%q error=%v", code, out.String(), stderr.String(), err)
	}
}

func TestInvalidModePrecedesStdin(t *testing.T) {
	for _, args := range [][]string{nil, {"bogus"}, {"python", "extra"}} {
		code, err := run(t.Context(), args, iotest.ErrReader(errors.New("unexpected read")), io.Discard, io.Discard)
		if code != 2 || err == nil || !strings.Contains(err.Error(), "python-project") {
			t.Fatalf("args=%v code=%d err=%v", args, code, err)
		}
	}
}

func TestBoundedAndBrokenInput(t *testing.T) {
	requireBackend(t)
	for _, n := range []int{sourceLimit, sourceLimit + 1} {
		in := "#" + strings.Repeat("x", n-1)
		code, err := run(t.Context(), []string{"shell"}, strings.NewReader(in), io.Discard, io.Discard)
		if n == sourceLimit {
			if err != nil || code != 0 {
				t.Fatalf("边界输入 %d %v", code, err)
			}
		} else if code != 1 || !errors.Is(err, sandbox.ErrFileTooLarge) {
			t.Fatalf("过大输入 %d %v", code, err)
		}
	}
	src, send := io.Pipe()
	defer src.Close()
	readErr := errors.New("上游输入中断")
	done := make(chan error, 1)
	go func() { _, err := run(t.Context(), []string{"shell"}, src, io.Discard, io.Discard); done <- err }()
	if _, err := io.WriteString(send, "printf unfinished"); err != nil {
		t.Fatal(err)
	}
	send.CloseWithError(readErr)
	select {
	case err := <-done:
		if !errors.Is(err, readErr) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("输入中断后仍在等待")
	}
}

func TestCancelBlockedStdin(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	src, send := io.Pipe()
	defer send.Close()
	done := make(chan error, 1)
	// 写端保持打开，模拟无法用 Close 打断系统调用的标准输入。
	blocked := struct{ io.Reader }{src}
	go func() { _, err := run(ctx, []string{"shell"}, blocked, io.Discard, io.Discard); done <- err }()
	if _, err := io.WriteString(send, "#"); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("取消后仍在等待标准输入")
	}
}

func TestDeploymentEnvironment(t *testing.T) {
	t.Setenv("SANDBOX_PYTHON", "/tools/python")
	t.Setenv("SANDBOX_PYTHON_READONLY", strings.Join([]string{"/tools/a", "/tools/b"}, string(os.PathListSeparator)))
	t.Setenv("SANDBOX_PYTHON_PACKAGES", "/packages")
	t.Setenv("SANDBOX_WHEELHOUSE", "/wheels")
	t.Setenv("SANDBOX_PIP_LIBRARY", "/pip")
	cfg, err := configFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Python
	if p.Program != "/tools/python" || !slices.Equal(p.ReadOnly, []string{"/tools/a", "/tools/b"}) || p.PackagesDir != "/packages" || p.Wheelhouse != "/wheels" || p.PipLibrary != "/pip" {
		t.Fatalf("配置没有按环境透传：%+v", p)
	}
}

func TestBundledPythonCLI(t *testing.T) {
	requireBackend(t)
	t.Setenv("SANDBOX_PYTHON_BUILTINS", "1")
	var out, diag bytes.Buffer
	code, err := run(t.Context(), []string{"python"}, strings.NewReader("import jmespath\nprint(jmespath.search('v', {'v': 19}))"), &out, &diag)
	if err != nil || code != 0 || out.String() != "19\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q error=%v", code, &out, &diag, err)
	}
}

func TestResultTruncation(t *testing.T) {
	var diag bytes.Buffer
	code, err := report(sandbox.Result{ExitCode: 7, Truncated: true}, &diag)
	if code != 7 || err != nil || !strings.Contains(diag.String(), "截断") {
		t.Fatalf("exit=%d err=%v diag=%q", code, err, diag.String())
	}
	code, err = report(sandbox.Result{ExitCode: -1}, io.Discard)
	if code != 1 || err == nil {
		t.Fatalf("没有退出状态时返回 %d %v", code, err)
	}
}

type failingOutput struct{}

func (failingOutput) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestScriptInfrastructureFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := readSource(ctx, strings.NewReader("")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := report(sandbox.Result{Truncated: true}, failingOutput{}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	t.Setenv("SANDBOX_PYTHON", "/missing/python")
	if code, err := run(t.Context(), []string{"python"}, strings.NewReader("print(1)"), io.Discard, io.Discard); code != 1 || err == nil {
		t.Fatal(code, err)
	}
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	if code, err := run(t.Context(), []string{"shell"}, strings.NewReader("true"), io.Discard, io.Discard); code != 1 || err == nil {
		t.Fatal(code, err)
	}
}

// 模拟执行期间挂载点消失，验证工作流退出后保留清理错误。
type lostVolume struct {
	mount string
}

func (v lostVolume) Write(p []byte) (int, error) {
	if err := os.Rename(v.mount, v.mount+".detached"); err != nil {
		return 0, err
	}
	if err := os.WriteFile(v.mount, nil, 0600); err != nil {
		return 0, err
	}
	return len(p), nil
}

func TestLostWorkspaceAtShutdown(t *testing.T) {
	requireBackend(t)
	mount := filepath.Join(t.TempDir(), "volume")
	if err := os.Mkdir(mount, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", mount)
	code, err := run(t.Context(), []string{"shell"}, strings.NewReader("printf ok"), lostVolume{mount}, io.Discard)
	if code != 1 || !errors.Is(err, syscall.ENOTDIR) {
		t.Fatal(code, err)
	}
}

func TestTerminationSignalCLI(t *testing.T) {
	requireBackend(t)
	termination := "kill -KILL $$"
	if runtime.GOOS == "linux" {
		termination = "ulimit -t 1 || exit 99; while :; do :; done"
	}
	for _, source := range []string{"exit 137", termination} {
		code, err := run(t.Context(), []string{"shell"}, strings.NewReader(source), io.Discard, io.Discard)
		if err != nil || code != 137 {
			t.Fatalf("%s: %d, %v", source, code, err)
		}
	}
}

func TestOnlinePackageDeployment(t *testing.T) {
	t.Setenv("SANDBOX_PIP_REQUIREMENTS", "/tmp/requirements.txt")
	t.Setenv("SANDBOX_PIP_INDEX_URL", "https://packages.example/simple")
	t.Setenv("SANDBOX_PIP_ALLOW", "*")
	t.Setenv("SANDBOX_SCRIPT_ALLOW", "*")
	t.Setenv("SANDBOX_MAX_DURATION", "3m")
	cfg, err := configFromEnvironment()
	if err != nil || cfg.Python.Index == nil || !cfg.Python.Index.Network.AllowAll || !cfg.Network["python-project"].AllowAll || cfg.MaxDuration != 3*time.Minute {
		t.Fatal(cfg, err)
	}
	t.Setenv("SANDBOX_SCRIPT_ALLOW", "")
	t.Setenv("SANDBOX_PIP_ALLOW", "a.example:443, b.example:443")
	cfg, err = configFromEnvironment()
	if err != nil || cfg.Network["python-project"].AllowAll || !slices.Equal(cfg.Python.Index.Network.Allow, []string{"a.example:443", "b.example:443"}) {
		t.Fatal(cfg, err)
	}
	t.Setenv("SANDBOX_MAX_DURATION", "oops")
	if code, err := run(t.Context(), []string{"python-project"}, strings.NewReader(""), io.Discard, io.Discard); code != 1 || err == nil {
		t.Fatal(code, err)
	}
}

func TestTraceCLIInstallsWheelAndCleansWorkspace(t *testing.T) {
	requireBackend(t)
	library := os.Getenv("GO_SANDBOX_TEST_PIP_LIBRARY")
	if library == "" {
		if err := exec.Command("python3", "-I", "-m", "pip", "--version").Run(); err != nil {
			t.Skipf("离线安装示例需要 pip：%v", err)
		}
	}
	const wheel = "jmespath-1.1.0-py3-none-any.whl"
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "script", "builtinwheels", wheel))
	if err != nil {
		t.Fatal(err)
	}
	house := t.TempDir()
	if err := os.WriteFile(filepath.Join(house, wheel), data, 0644); err != nil {
		t.Fatal(err)
	}
	lock := fmt.Sprintf("jmespath==1.1.0 --hash=sha256:%x\n", sha256.Sum256(data))
	if err := os.WriteFile(filepath.Join(house, "requirements.txt"), []byte(lock), 0644); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	t.Setenv("TMPDIR", work)
	t.Setenv("SANDBOX_TRACE", "1")
	t.Setenv("SANDBOX_WHEELHOUSE", house)
	t.Setenv("SANDBOX_PIP_LIBRARY", library)
	const source = `from pathlib import Path
import jmespath
assert Path(jmespath.__file__).is_relative_to(Path.cwd() / "deps")
print(jmespath.search("total", {"total": 41}))
`
	var out, stderr bytes.Buffer
	code, err := run(t.Context(), []string{"python-project"}, strings.NewReader(source), &out, &stderr)
	if err != nil || code != 0 || out.String() != "41\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q error=%v", code, out.String(), stderr.String(), err)
	}
	for _, want := range []string{work, "deps", "jmespath", "python-project"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("跟踪日志缺少 %q：%q", want, stderr.String())
		}
	}
	entries, err := os.ReadDir(work)
	if err != nil || len(entries) != 0 {
		t.Fatalf("调用结束后的工作卷：%v，错误 %v", entries, err)
	}
}
