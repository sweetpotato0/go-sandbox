package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"example.com/go-sandbox"
)

func TestPythonDeploymentOverrides(t *testing.T) {
	t.Setenv("SANDBOX_PYTHON_PACKAGES", "")
	libs := []string{t.TempDir(), t.TempDir()}
	t.Setenv("SANDBOX_PYTHON", "/bin/sh")
	t.Setenv("SANDBOX_PYTHON_READONLY", strings.Join(libs, string(os.PathListSeparator)))
	p, err := pythonBaseProfile()
	if err != nil {
		t.Fatal(err)
	}
	if p.Program != "/bin/sh" || !slices.Equal(p.ReadOnly, libs) || !slices.Equal(p.Args, []string{"-I", "-S", "-B", sandbox.ScriptFile}) || p.AllowArgs || len(p.Network.Allow) != 0 {
		t.Fatalf("意外配置：%+v", p)
	}
}

func TestPythonRejectsInvalidConfiguration(t *testing.T) {
	t.Setenv("SANDBOX_PYTHON_PACKAGES", "")
	tests := []struct{ program, libs string }{
		{"python3", ""}, {"/bin/sh", "relative"}, {"/bin/sh", "/"}, {"/bin/sh", filepath.Join(t.TempDir(), "absent")},
		{filepath.Join(t.TempDir(), "missing"), ""}, {t.TempDir(), ""},
	}
	for _, tc := range tests {
		t.Setenv("SANDBOX_PYTHON", tc.program)
		t.Setenv("SANDBOX_PYTHON_READONLY", tc.libs)
		if _, err := pythonBaseProfile(); err == nil {
			t.Errorf("接受无效配置：%q %q", tc.program, tc.libs)
		}
	}
}

func TestApplePythonFramework(t *testing.T) {
	versions := t.TempDir()
	version := filepath.Join(versions, "3.14")
	lib := filepath.Join(version, "lib", "python3.14")
	dylib := filepath.Join(version, "Python3")
	driver := filepath.Join(version, "Resources", "Python.app", "Contents", "MacOS", "Python")
	if err := os.MkdirAll(filepath.Dir(driver), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(lib, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dylib, []byte("library"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(driver, []byte("executable"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("3.14", filepath.Join(versions, "Current")); err != nil {
		t.Fatal(err)
	}
	p, err := applePython([]string{t.TempDir(), versions})
	if err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(version)
	if !strings.HasPrefix(p.Program, real+string(os.PathSeparator)) || !slices.Equal(p.ReadOnly, []string{filepath.Join(real, "Python3"), filepath.Join(real, "lib", "python3.14")}) {
		t.Fatalf("解释器未限定到当前版本：%+v", p)
	}
	if err := os.Remove(dylib); err != nil {
		t.Fatal(err)
	}
	if _, err := applePython([]string{versions}); err == nil {
		t.Fatal("未拒绝不完整的 framework")
	}
}

func TestPythonPackagesDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SANDBOX_PYTHON", "/bin/sh")
	t.Setenv("SANDBOX_PYTHON_READONLY", "")
	t.Setenv("SANDBOX_PYTHON_PACKAGES", dir)
	base, err := pythonBaseProfile()
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(base.ReadOnly, dir) || !slices.Equal(base.Args, []string{"-I", "-S", "-B", sandbox.ScriptFile}) {
		t.Fatalf("基础配置意外授权预装包：%+v", base)
	}
	p, err := withPreinstalled(base)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.ReadOnly, dir) || !slices.Equal(p.Args[:4], []string{"-I", "-S", "-B", "-c"}) || p.Args[len(p.Args)-2] != dir || p.Args[len(p.Args)-1] != sandbox.ScriptFile {
		t.Fatalf("意外的包配置：%+v", p)
	}
	plain := filepath.Join(t.TempDir(), "plain")
	if err := os.WriteFile(plain, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"relative", filepath.Join(t.TempDir(), "missing"), plain, "/"} {
		t.Setenv("SANDBOX_PYTHON_PACKAGES", bad)
		if _, err := withPreinstalled(base); err == nil {
			t.Errorf("接受了无效的依赖目录：%q", bad)
		}
		if _, err := pythonBaseProfile(); err != nil {
			t.Fatalf("预装目录影响了基础配置：%v", err)
		}
	}
	t.Setenv("SANDBOX_PYTHON_PACKAGES", "")
	plainProfile, err := withPreinstalled(base)
	if err != nil || !slices.Equal(plainProfile.Args, base.Args) || !slices.Equal(plainProfile.ReadOnly, base.ReadOnly) {
		t.Fatalf("未配置预装依赖时应使用基础配置：%+v, %v", plainProfile, err)
	}
}

func TestScriptWithPackagesIsolatedArgv(t *testing.T) {
	t.Setenv("SANDBOX_PYTHON_PACKAGES", "")
	t.Setenv("SANDBOX_PYTHON_READONLY", "")
	p, err := pythonBaseProfile()
	if err != nil {
		t.Skipf("当前宿主缺少 Python：%v", err)
	}
	work := t.TempDir()
	const deps = "deps with spaces"
	if err := os.Mkdir(filepath.Join(work, deps), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, deps, "greeting.py"), []byte("MESSAGE = 'ok'"), 0600); err != nil {
		t.Fatal(err)
	}
	const script = "import os, sys\nos.mkdir('subdir')\nos.chdir('subdir')\nimport greeting\nassert __name__ == '__main__'\nassert sys.argv == ['script'], sys.argv\nprint(greeting.MESSAGE)"
	if err := os.WriteFile(filepath.Join(work, sandbox.ScriptFile), []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	p = scriptWithPackages(p, deps)
	cmd := exec.CommandContext(t.Context(), p.Program, p.Args...)
	cmd.Dir = work
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "ok\n" {
		t.Fatalf("输出 %q，错误 %v", out, err)
	}
}
