package script_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

func TestBuiltinLibraries(t *testing.T) {
	requireBackend(t)
	run := func(t *testing.T, cfg script.PythonConfig, src string) string {
		t.Helper()
		executor, err := script.New(script.Config{Python: cfg})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := executor.Close(); err != nil {
				t.Error(err)
			}
		})
		var out, diag bytes.Buffer
		result, err := executor.Run(t.Context(), "python", src, sandbox.Streams{Stdout: &out, Stderr: &diag})
		if err != nil || result.ExitCode != 0 {
			t.Fatalf("Python %+v, %v\n%s", result, err, &diag)
		}
		if err := executor.Close(); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out.String())
	}

	t.Run("默认仅使用标准库", func(t *testing.T) {
		run(t, script.PythonConfig{}, "import importlib.util\nassert all(importlib.util.find_spec(n) is None for n in ['jmespath','tabulate'])")
	})
	t.Run("查询数据并生成表格", func(t *testing.T) {
		path := run(t, script.PythonConfig{Builtins: true}, `import jmespath, tabulate
rows = jmespath.search("users[*].[name]", {"users": [{"name": "Ada"}]})
assert tabulate.tabulate(rows, tablefmt="plain") == "Ada"
archive = jmespath.__loader__.archive
try:
    open(archive, "wb").close()
except PermissionError:
    pass
except OSError as e:
    import errno
    assert e.errno == errno.EROFS
else:
    raise AssertionError("wheel must be read only")
print(archive)`)
		if !filepath.IsAbs(path) || !strings.HasSuffix(path, ".whl") {
			t.Fatal(path)
		}
		if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
			t.Fatalf("关闭后仍保留内置库目录：%v", err)
		}
	})
	t.Run("优先加载部署的同名模块", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "tabulate.py"), []byte("value = 'deployment'"), 0600); err != nil {
			t.Fatal(err)
		}
		result := run(t, script.PythonConfig{Builtins: true, PackagesDir: dir}, "import jmespath, tabulate\nprint(tabulate.value)")
		if result != "deployment" {
			t.Fatal(result)
		}
	})
}

func TestBuiltinLibrariesWithProjectWheel(t *testing.T) {
	requireBackend(t)
	pip := os.Getenv("GO_SANDBOX_TEST_PIP_LIBRARY")
	if pip == "" {
		if err := exec.Command("python3", "-I", "-m", "pip", "--version").Run(); err != nil {
			t.Skipf("需要 pip：%v", err)
		}
	}
	house := t.TempDir()
	localWheel(t, house)
	executor, err := script.New(script.Config{Python: script.PythonConfig{Builtins: true, Wheelhouse: house, PipLibrary: pip}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := executor.Close(); err != nil {
			t.Error(err)
		}
	})
	var out, diag bytes.Buffer
	result, err := executor.Run(t.Context(), "python-project", `import demo_greeter, jmespath, tabulate, sys
from pathlib import Path
assert sys.path.index(str(Path("deps").absolute())) < sys.path.index(jmespath.__loader__.archive)
print(tabulate.tabulate([[demo_greeter.message]], tablefmt="plain"))`, sandbox.Streams{Stdout: &out, Stderr: &diag})
	if err != nil || result.ExitCode != 0 || out.String() != "from local wheel\n" {
		t.Fatalf("Python %+v, %v, %q\n%s", result, err, &out, &diag)
	}
}
