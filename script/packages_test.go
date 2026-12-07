package script

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sweetpotato0/go-sandbox"
)

func TestInstallProfilePinsOfflineArguments(t *testing.T) {
	house := t.TempDir()
	if err := os.WriteFile(filepath.Join(house, "requirements.txt"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	library := t.TempDir()
	if err := os.Mkdir(filepath.Join(library, "pip"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(library, "pip", "__main__.py"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	realHouse, err := filepath.EvalSymlinks(house)
	if err != nil {
		t.Fatal(err)
	}
	base := sandbox.Profile{Program: "/bin/sh", Args: []string{"script"}, ReadOnly: []string{"/runtime"}, AllowArgs: true, Network: sandbox.NetworkPolicy{Allow: []string{"example.org:443"}}}
	fixed := []string{"--isolated", "--disable-pip-version-check", "install", "--no-index", "--no-cache-dir", "--only-binary=:all:", "--require-hashes", "--no-compile", "--find-links", realHouse, "--target", "deps", "-r", filepath.Join(realHouse, "requirements.txt")}
	for _, dir := range []string{"", library} {
		p, err := installProfile(base, house, dir)
		if err != nil {
			t.Fatal(err)
		}
		start := len(p.Args) - len(fixed)
		if start < 0 || !slices.Equal(p.Args[start:], fixed) || p.AllowArgs || len(p.Network.Allow) > 0 || p.Program != base.Program {
			t.Fatalf("意外的安装配置：%+v", p)
		}
		grants := []string{"/runtime", realHouse}
		if runtime.GOOS == "darwin" {
			grants = append(grants, "/System/Library/CoreServices/SystemVersion.plist")
		}
		if dir == "" {
			if start != 6 || !slices.Equal(p.Args[:4], []string{"-I", "-u", "-B", "-c"}) || p.Args[5] != "" {
				t.Fatalf("意外的系统 pip 参数：%q", p.Args)
			}
		} else {
			realLib, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}
			grants = append(grants, realLib)
			if start != 7 || !slices.Equal(p.Args[:5], []string{"-I", "-S", "-u", "-B", "-c"}) || p.Args[6] != realLib {
				t.Fatalf("意外的独立 pip 参数：%q", p.Args)
			}
		}
		if !slices.Equal(p.ReadOnly, grants) {
			t.Fatalf("意外的只读授权：%q", p.ReadOnly)
		}
	}
}

func TestInstallProfileChecksDeploymentFiles(t *testing.T) {
	house := t.TempDir()
	lock := filepath.Join(house, "requirements.txt")
	for _, dir := range []string{"", ".", "/", filepath.Join(house, "absent"), house} {
		if _, err := installProfile(sandbox.Profile{}, dir, ""); err == nil {
			t.Errorf("接受了无效依赖目录：%q", dir)
		}
	}
	if err := os.Mkdir(lock, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := installProfile(sandbox.Profile{}, house, ""); err == nil {
		t.Fatal("接受目录作为锁文件")
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"relative", "/", lock, house} {
		if _, err := installProfile(sandbox.Profile{}, house, dir); err == nil {
			t.Errorf("接受了无效 pip 运行库：%q", dir)
		}
	}
}

func TestPackageSessionCleanupAndErrors(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("nsjail"); err != nil {
			t.Skip("需要 nsjail")
		}
	} else if runtime.GOOS != "darwin" {
		t.Skip("需要 macOS 或 Linux")
	}
	for _, success := range []bool{true, false} {
		install := "test -f script && test ! -e deps && mkdir deps && printf installed > deps/value || exit 1\nprintf progress\nprintf 'diagnostic%060d' 0 >&2\n"
		if !success {
			install += "exit 18"
		}
		runner, err := sandbox.New(sandbox.Config{
			MaxOutputBytes: 32,
			Profiles: map[string]sandbox.Profile{
				"install-project": {Program: "/bin/sh", Args: []string{"-c", install}},
				"python-project":  {Program: "/bin/sh", Args: []string{sandbox.ScriptFile}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(runner.Close)
		base := t.TempDir()
		if err := os.Chmod(base, 0700); err != nil {
			t.Fatal(err)
		}
		manager, err := sandbox.NewManager(runner, sandbox.ManagerOptions{BaseDir: base, MaxSessions: 1, MaxFileBytes: 128})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := manager.Close(); err != nil {
				t.Error(err)
			}
		})
		executor := &Executor{manager: manager, maxSource: 128}
		if _, err := executor.Run(t.Context(), "python-project", strings.Repeat("x", 129), sandbox.Streams{}); !errors.Is(err, sandbox.ErrFileTooLarge) {
			t.Fatalf("源码超限应在安装前返回：%v", err)
		}
		var out, stderr bytes.Buffer
		result, err := executor.Run(t.Context(), "python-project", "cat deps/value\nprintf script-error >&2\nexit 19", sandbox.Streams{Stdout: &out, Stderr: &stderr})
		if success {
			if err != nil || result.ExitCode != 19 || result.Truncated || out.String() != "installed" || stderr.String() != "script-error" {
				t.Fatalf("脚本结果：%+v，错误 %v，输出 %q %q", result, err, &out, &stderr)
			}
		} else if err == nil || !strings.Contains(err.Error(), "18") || !strings.Contains(err.Error(), "diagnostic") || result.ExitCode != -1 || out.Len()+stderr.Len() != 0 {
			t.Fatalf("安装失败：%+v，错误 %v，输出 %q %q", result, err, &out, &stderr)
		} else if strings.Contains(err.Error(), strings.Repeat("0", 23)) {
			t.Fatalf("安装日志超出 32 字节的输出预算：%v", err)
		}
		// 会话上限为一，成功、安装失败以及写入失败都会释放唯一的名额。
		next, err := manager.Create(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := executor.Run(t.Context(), "python-project", "exit 0", sandbox.Streams{}); !errors.Is(err, sandbox.ErrBusy) {
			t.Fatalf("会话已满仍可安装：%v", err)
		}
		if err := next.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInstallationTimeoutIncludesBoundedStderr(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("nsjail"); err != nil {
			t.Skip("需要 nsjail")
		}
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("需要 Linux 或 macOS")
	}
	cfg := sandbox.Config{MaxOutputBytes: 8, MaxDuration: 600 * time.Millisecond, Profiles: map[string]sandbox.Profile{
		"install-project": {Program: "/bin/sh", Args: []string{"-c", "printf 'progress-too-long' >&2; exec /bin/sleep 5"}},
	}}
	r, err := sandbox.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	m, err := sandbox.NewManager(r, sandbox.ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	s, err := m.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = installProject(t.Context(), s, nil)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "progress") || strings.Contains(err.Error(), "too-long") || !strings.Contains(err.Error(), "截断") {
		t.Fatal(err)
	}
}

type pipTraceWriter func([]byte) (int, error)

func (f pipTraceWriter) Write(p []byte) (int, error) { return f(p) }

func installLogSession(t *testing.T, program string, outputLimit int64) *sandbox.Session {
	t.Helper()
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("nsjail"); err != nil {
			t.Skip("需要 nsjail")
		}
	} else if runtime.GOOS != "darwin" {
		t.Skip("需要 Linux 或 macOS")
	}
	cfg := sandbox.Config{MaxOutputBytes: outputLimit, Profiles: map[string]sandbox.Profile{
		"install-project": {Program: "/bin/sh", Args: []string{"-c", program}},
	}}
	r, err := sandbox.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	m, err := sandbox.NewManager(r, sandbox.ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	s, err := m.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestInstallationLogsStreamBeforeProcessExit(t *testing.T) {
	s := installLogSession(t, "printf stdout-step; printf stderr-step >&2; exec /bin/sleep 30", 128)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var observed bytes.Buffer
	trace := pipTraceWriter(func(p []byte) (int, error) {
		n, err := observed.Write(p)
		if strings.Contains(observed.String(), "stdout-step") && strings.Contains(observed.String(), "stderr-step") {
			cancel()
		}
		return n, err
	})
	_, err := installProject(ctx, s, trace)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "stderr-step") {
		t.Fatalf("进程运行时应收到两路安装输出，错误应保留诊断：%v，日志 %q", err, &observed)
	}
}

func TestInstallationLogBudgetAndWriteErrors(t *testing.T) {
	for _, tc := range []struct {
		name, program              string
		rejectOutput, rejectNotice bool
		wantPipErr, wantTruncated  bool
	}{
		{"成功后提示截断", "printf 123456789", false, false, false, true},
		{"失败后提示截断", "printf 123456789 >&2; exit 18", false, false, true, true},
		{"无法写入安装日志", "printf trace", true, false, false, false},
		{"无法写入截断提示", "printf 123456789 >&2; exit 18", false, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := installLogSession(t, tc.program, 8)
			var out bytes.Buffer
			trace := pipTraceWriter(func(p []byte) (int, error) {
				if tc.rejectOutput || (tc.rejectNotice && bytes.Contains(p, []byte("截断"))) {
					return 0, io.ErrClosedPipe
				}
				return out.Write(p)
			})
			_, err := installProject(t.Context(), s, trace)
			if errors.Is(err, io.ErrClosedPipe) != (tc.rejectOutput || tc.rejectNotice) {
				t.Fatalf("跟踪输出写入错误：%v", err)
			}
			if tc.wantPipErr && (err == nil || !strings.Contains(err.Error(), "18") || !strings.Contains(err.Error(), "12345678") || !strings.Contains(err.Error(), "截断")) {
				t.Fatalf("丢失 pip 退出状态或诊断：%v", err)
			}
			if err != nil && !(tc.wantPipErr || tc.rejectOutput || tc.rejectNotice) {
				t.Fatal(err)
			}
			if tc.wantTruncated && (strings.Contains(out.String(), "9") || !strings.HasPrefix(out.String(), "12345678") || (strings.Contains(out.String(), "截断") == tc.rejectNotice)) {
				t.Fatalf("安装日志超限或提示错误：%q", &out)
			}
		})
	}
}
