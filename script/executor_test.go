package script_test

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

func requireBackend(t *testing.T) {
	t.Helper()
	switch runtime.GOOS {
	case "darwin":
	case "linux":
		if _, err := exec.LookPath("nsjail"); err != nil {
			t.Skip("需要 nsjail")
		}
	default:
		t.Skip("需要 macOS 或 Linux")
	}
}

func TestExecuteRawSource(t *testing.T) {
	requireBackend(t)
	e, err := script.New(script.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	})
	var out, diag bytes.Buffer
	source := "printf '%s' '{\"code\":1}'; printf 'err' >&2\nexit 9\n"
	result, err := e.Run(t.Context(), "shell", source, sandbox.Streams{Stdout: &out, Stderr: &diag})
	if err != nil || result.ExitCode != 9 || result.Truncated || out.String() != `{"code":1}` || diag.String() != "err" {
		t.Fatalf("脚本结果 %+v，输出 %q %q，错误 %v", result, &out, &diag, err)
	}
	if _, err := e.Run(t.Context(), "unknown", "", sandbox.Streams{}); err == nil {
		t.Fatal("接受了未知运行配置")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(t.Context(), "shell", "", sandbox.Streams{}); !errors.Is(err, sandbox.ErrClosed) {
		t.Fatalf("已关闭执行器：%v", err)
	}
}

func TestUnavailablePythonKeepsShellUsable(t *testing.T) {
	requireBackend(t)
	e, err := script.New(script.Config{Python: script.PythonConfig{Program: "/missing/python3"}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for _, profile := range []string{"python", "python-project"} {
		if result, err := e.Run(t.Context(), profile, "print(0)", sandbox.Streams{}); err == nil || result.ExitCode != -1 {
			t.Fatalf("无效解释器 %s: %+v %v", profile, result, err)
		}
	}
	result, err := e.Run(t.Context(), "shell", "exit 0", sandbox.Streams{})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("Shell %+v %v", result, err)
	}
}

func TestScriptBudgets(t *testing.T) {
	requireBackend(t)
	e, err := script.New(script.Config{MaxOutputBytes: 4, MaxSourceBytes: 128, MaxDuration: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	var out bytes.Buffer
	result, err := e.Run(t.Context(), "shell", "printf 0123456789", sandbox.Streams{Stdout: &out})
	if err != nil || result.ExitCode != 0 || !result.Truncated || out.String() != "0123" {
		t.Fatalf("输出限制 %+v %v %q", result, err, &out)
	}
	if _, err := e.Run(t.Context(), "shell", strings.Repeat("#", 129), sandbox.Streams{}); !errors.Is(err, sandbox.ErrFileTooLarge) {
		t.Fatalf("源码限制 %v", err)
	}
	if _, err := e.Run(t.Context(), "shell", "exec /bin/sleep 5", sandbox.Streams{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("执行超时 %v", err)
	}
}
