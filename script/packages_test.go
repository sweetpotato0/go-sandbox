package script

import (
	"bytes"
	"context"
	"errors"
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
			if start != 5 || !slices.Equal(p.Args[:3], []string{"-I", "-B", "-c"}) || p.Args[4] != "" {
				t.Fatalf("意外的系统 pip 参数：%q", p.Args)
			}
		} else {
			realLib, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}
			grants = append(grants, realLib)
			if start != 6 || !slices.Equal(p.Args[:4], []string{"-I", "-S", "-B", "-c"}) || p.Args[5] != realLib {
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
	_, err = installProject(t.Context(), s)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "progress") || strings.Contains(err.Error(), "too-long") || !strings.Contains(err.Error(), "截断") {
		t.Fatal(err)
	}
}
