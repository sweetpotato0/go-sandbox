package script_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

// 创建包含完整 RECORD 和 SHA-256 锁文件的纯 Python wheel，测试可离线运行。
func localWheel(t *testing.T, dir string) {
	t.Helper()
	const info = "demo_greeter-1.0.0.dist-info/"
	const packageName = "demo_greeter-1.0.0-py3-none-any.whl"
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	var records strings.Builder
	for _, file := range []struct{ path, body string }{
		{"demo_greeter.py", "message = 'from local wheel'\n"},
		{info + "METADATA", "Metadata-Version: 2.1\nName: demo-greeter\nVersion: 1.0.0\n\n"},
		{info + "WHEEL", "Wheel-Version: 1.0\nGenerator: sandbox-test\nRoot-Is-Purelib: true\nTag: py3-none-any\n"},
	} {
		w, err := zw.Create(file.path)
		if err != nil {
			t.Fatal(err)
		}
		data := []byte(file.body)
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		fmt.Fprintf(&records, "%s,sha256=%s,%d\n", file.path, base64.RawURLEncoding.EncodeToString(sum[:]), len(data))
	}
	w, err := zw.Create(info + "RECORD")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprint(w, records.String(), info+"RECORD,,\n"); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, packageName), buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	requirement := fmt.Sprintf("demo-greeter==1.0.0 --hash=sha256:%x\n", sha256.Sum256(buf.Bytes()))
	if err := os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte(requirement), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPublicExecutorWithPythonDependencies(t *testing.T) {
	requireBackend(t)
	pipLibrary := os.Getenv("GO_SANDBOX_TEST_PIP_LIBRARY")
	if pipLibrary == "" {
		if err := exec.Command("python3", "-I", "-m", "pip", "--version").Run(); err != nil {
			t.Skipf("离线安装测试需要 pip：%v", err)
		}
	}
	house, preinstalled := t.TempDir(), t.TempDir()
	localWheel(t, house)
	if err := os.WriteFile(filepath.Join(preinstalled, "shared_greeter.py"), []byte("message = 'shared'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	e, err := script.New(script.Config{Python: script.PythonConfig{
		PackagesDir: preinstalled, Wheelhouse: house, PipLibrary: pipLibrary,
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, tc := range []struct{ profile, code, want string }{
		{"python-project", "import demo_greeter\nprint(demo_greeter.message)", "from local wheel\n"},
		{"python", "import shared_greeter, importlib.util\nassert importlib.util.find_spec('demo_greeter') is None\nprint(shared_greeter.message)", "shared\n"},
	} {
		var out, diag, trace bytes.Buffer
		result, err := e.RunWithTrace(t.Context(), tc.profile, tc.code, sandbox.Streams{Stdout: &out, Stderr: &diag}, &trace)
		if tc.profile == "python-project" && !strings.Contains(trace.String(), "Successfully installed demo-greeter-1.0.0") {
			t.Fatalf("跟踪缺少真实 pip 安装成功日志：%s", &trace)
		}
		if err != nil || result.ExitCode != 0 || out.String() != tc.want || result.Truncated {
			t.Fatalf("%s 结果 %+v，输出 %q %q，错误 %v", tc.profile, result, &out, &diag, err)
		}
	}
	lock := "demo-greeter==1.0.0 --hash=sha256:" + strings.Repeat("0", 64) + "\n"
	if err := os.WriteFile(filepath.Join(house, "requirements.txt"), []byte(lock), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	result, err := e.Run(t.Context(), "python-project", "print('executed')", sandbox.Streams{Stdout: &out})
	if err == nil || !strings.Contains(err.Error(), "pip") || result.ExitCode != -1 || out.Len() != 0 {
		t.Fatalf("哈希不匹配时应在执行脚本前终止：%+v %v", result, err)
	}
}
