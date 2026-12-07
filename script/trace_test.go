package script_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

func TestRunTraceShowsExecutionAndActualRemoval(t *testing.T) {
	e := sessionExecutor(t, script.Config{BaseDir: t.TempDir()})
	var trace, stdout, stderr bytes.Buffer
	r, err := e.RunWithTrace(t.Context(), "shell", "printf result; printf diagnostic >&2; exit 7",
		sandbox.Streams{Stdout: &stdout, Stderr: &stderr}, &trace)
	if err != nil || r.ExitCode != 7 || stdout.String() != "result" || stderr.String() != "diagnostic" {
		t.Fatal(r, err, stdout.String(), stderr.String())
	}
	path := tracePath(t, trace.String())
	traceOrder(t, trace.String(), "[sandbox] 工作区 ", "[sandbox] 执行 shell", "[sandbox] 脚本退出码 7", "[sandbox] 已删除工作区 "+path)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("已结束的工作区 %q：%v", path, err)
	}
}

func tracePath(t *testing.T, trace string) string {
	t.Helper()
	first, _, _ := strings.Cut(trace, "\n")
	path, ok := strings.CutPrefix(first, "[sandbox] 工作区 ")
	if !ok || !filepath.IsAbs(path) {
		t.Fatalf("缺少宿主绝对路径：%q", first)
	}
	return path
}

func traceOrder(t *testing.T, trace string, phases ...string) {
	t.Helper()
	for _, phase := range phases {
		_, tail, ok := strings.Cut(trace, phase)
		if !ok {
			t.Fatalf("日志未记录阶段 %q：%s", phase, trace)
		}
		trace = tail
	}
}

type traceWriter func([]byte) (int, error)

func (f traceWriter) Write(p []byte) (int, error) { return f(p) }

func failTraceAt(phase string) io.Writer {
	return traceWriter(func(p []byte) (int, error) {
		if strings.HasPrefix(string(p), phase) {
			return 0, io.ErrClosedPipe
		}
		return len(p), nil
	})
}

func TestTraceFailureReleasesWorkspaceAndKeepsStreamsSeparate(t *testing.T) {
	e := sessionExecutor(t, script.Config{BaseDir: t.TempDir(), MaxSessions: 1})
	for _, phase := range []string{"[sandbox] 工作区", "[sandbox] 执行", "[sandbox] 已删除工作区"} {
		var trace, output bytes.Buffer
		_, err := e.RunWithTrace(t.Context(), "shell", "printf result", sandbox.Streams{Stdout: &output},
			io.MultiWriter(&trace, failTraceAt(phase)))
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatal(phase, err)
		}
		if phase == "[sandbox] 已删除工作区" && output.String() != "result" {
			t.Fatal("脚本应已执行", output.String())
		}
		if phase != "[sandbox] 已删除工作区" && output.Len() != 0 {
			t.Fatal("跟踪提前失败后执行了脚本", output.String())
		}
		if _, err := os.Stat(tracePath(t, trace.String())); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(phase, err)
		}
	}
}

func TestTraceShowsInstalledFilesAndSameSessionReuse(t *testing.T) {
	e, _ := projectExecutor(t, script.Config{})
	s := openSession(t, e)
	const source = "import demo_greeter\nprint(demo_greeter.message)"
	var stdout, first, second bytes.Buffer
	streams := sandbox.Streams{Stdout: &stdout}
	_, err := s.RunWithTrace(t.Context(), "python-project", source, streams, failTraceAt("[pip] 安装目录"))
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	result, err := s.RunWithTrace(t.Context(), "python-project", source, streams, &first)
	if err != nil || result.ExitCode != 0 || stdout.String() != "from local wheel\n" {
		t.Fatal(result, err, stdout.String(), first.String())
	}
	work := tracePath(t, first.String())
	deps := filepath.Join(work, "deps")
	traceOrder(t, first.String(), "[pip] 安装目录 "+deps, "demo_greeter", "[sandbox] 执行 python-project", "[sandbox] 脚本退出码 0")
	if _, err := os.Stat(filepath.Join(deps, "demo_greeter.py")); err != nil {
		t.Fatal(err)
	}
	_, err = s.RunWithTrace(t.Context(), "python-project", source, streams, failTraceAt("[pip] 复用依赖"))
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	result, err = s.RunWithTrace(t.Context(), "python-project", source, streams, &second)
	if err != nil || result.ExitCode != 0 || stdout.String() != "from local wheel\nfrom local wheel\n" {
		t.Fatal(result, err, stdout.String())
	}
	traceOrder(t, second.String(), "[sandbox] 工作区 "+work, "[pip] 复用依赖 "+deps, "[sandbox] 执行 python-project")
	if strings.Contains(second.String(), "[pip] 安装目录") || strings.Contains(second.String(), "已删除工作区") {
		t.Fatal(second.String())
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(deps); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("关闭会话后依赖仍存在", err)
	}
}

func TestTraceReportsFailedCleanup(t *testing.T) {
	e := sessionExecutor(t, script.Config{BaseDir: t.TempDir()})
	var trace bytes.Buffer
	var parent string
	invalidate := traceWriter(func(p []byte) (int, error) {
		if strings.HasPrefix(string(p), "[sandbox] 脚本退出码") {
			parent = filepath.Dir(tracePath(t, trace.String()))
			backup := parent + ".backup"
			if err := os.Rename(parent, backup); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Remove(parent); err != nil {
					t.Error(err)
				}
				if err := os.Rename(backup, parent); err != nil {
					t.Error(err)
				}
			})
			// 令清理时的路径查找明确报告 ELOOP，包括 root 身份的 Linux CI。
			if err := os.Symlink(parent, parent); err != nil {
				t.Fatal(err)
			}
		}
		return len(p), nil
	})
	_, err := e.RunWithTrace(t.Context(), "shell", "exit 0", sandbox.Streams{}, io.MultiWriter(&trace, invalidate))
	if err == nil || len(e.PendingCleanup()) != 1 || strings.Contains(trace.String(), "已删除工作区") {
		t.Fatal(err, trace.String())
	}
	traceOrder(t, trace.String(), "[sandbox] 脚本退出码 0", "[sandbox] 工作区清理失败 "+tracePath(t, trace.String()))
}

func TestSessionExecutionErrorPreservesCauseWithAndWithoutTrace(t *testing.T) {
	e := sessionExecutor(t, script.Config{})
	s := openSession(t, e)
	for _, traced := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		var trace bytes.Buffer
		streams := sandbox.Streams{Stdout: traceWriter(func(p []byte) (int, error) {
			cancel()
			return len(p), nil
		})}
		var err error
		if traced {
			_, err = s.RunWithTrace(ctx, "shell", "printf ready; exec /bin/sleep 10", streams, &trace)
			traceOrder(t, trace.String(), "[sandbox] 执行 shell", "[sandbox] 执行失败")
		} else {
			_, err = s.Run(ctx, "shell", "printf ready; exec /bin/sleep 10", streams)
		}
		cancel()
		if err != context.Canceled {
			t.Fatalf("收到 %T %v，期望原始 context.Canceled", err, err)
		}
	}
}

func TestInstallFailureSkipsScriptAndReportsTraceWriterFailure(t *testing.T) {
	e, house := projectExecutor(t, script.Config{})
	lock := "demo-greeter==1.0.0 --hash=sha256:" + strings.Repeat("0", 64)
	if err := os.WriteFile(filepath.Join(house, "requirements.txt"), []byte(lock), 0600); err != nil {
		t.Fatal(err)
	}
	var trace, stdout bytes.Buffer
	r, err := e.RunWithTrace(t.Context(), "python-project", "print(123)", sandbox.Streams{Stdout: &stdout},
		io.MultiWriter(&trace, failTraceAt("[pip] 安装失败")))
	if !errors.Is(err, io.ErrClosedPipe) || !strings.Contains(err.Error(), "pip") || r.ExitCode != -1 || stdout.Len() != 0 {
		t.Fatal(r, err, stdout.String())
	}
	path := tracePath(t, trace.String())
	traceOrder(t, trace.String(), "[pip] 安装目录", "[pip] 安装失败", "[sandbox] 已删除工作区 "+path)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) || strings.Contains(trace.String(), "[sandbox] 执行 ") {
		t.Fatal(err, trace.String())
	}
}
