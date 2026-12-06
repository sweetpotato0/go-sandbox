package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
)

func requireNativeBackend(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("nsjail"); err != nil {
			t.Skip("原生测试需要 nsjail")
		}
	} else if runtime.GOOS != "darwin" {
		t.Skip("原生测试需要 macOS 或 Linux")
	}
}

func TestModelMessages(t *testing.T) {
	for _, msg := range []string{`{"language":"shell","code":"exit 0","program":"/bin/sh"}`, "{} {}", "不是 JSON", strings.Repeat(" ", 512<<10+1)} {
		if _, err := readRequest(strings.NewReader(msg)); err == nil {
			t.Fatal("应拒绝无效消息")
		}
	}
	s := new(scriptService)
	for _, req := range []modelScript{{Language: "shell"}, {Language: "bash", Code: "1"}, {Language: "shell", Code: "1", Dependencies: "project"}, {Language: "python", Code: "1", Dependencies: "unknown"}, {Language: "python", Code: strings.Repeat("x", sourceLimit+1)}} {
		if _, err := s.execute(t.Context(), req); err == nil {
			t.Fatalf("应拒绝 %q 输入", req.Language)
		}
	}
}

func TestModelScriptFromJSON(t *testing.T) {
	requireNativeBackend(t)
	t.Setenv("SANDBOX_WHEELHOUSE", "")
	t.Setenv("SANDBOX_PYTHON_PACKAGES", "")
	cases := []struct {
		input modelScript
		exit  int
		out   string
		diag  string
	}{
		{modelScript{Language: "shell", Code: "printf 'shell ok'; printf 'diag' >&2; exit 7"}, 7, "shell ok", "diag"},
		{modelScript{Language: "python", Code: "import json\nprint(json.dumps(sum([1,2,3])))"}, 0, "6\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.input.Language, func(t *testing.T) {
			if tc.input.Language == "python" {
				if _, err := pythonBaseProfile(); err != nil {
					t.Skipf("宿主未配置 Python：%v", err)
				}
			}
			raw, err := json.Marshal(tc.input)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			code, err := run(t.Context(), bytes.NewReader(raw), &out)
			if err != nil || code != tc.exit {
				t.Fatalf("命令退出 %d，错误 %v", code, err)
			}
			var result output
			if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.ExitCode != tc.exit || result.Stdout != tc.out || result.Stderr != tc.diag || result.Truncated {
				t.Fatalf("响应 %q，错误 %v", out.String(), err)
			}
		})
	}
}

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

func TestModelScriptInstallsLocalWheel(t *testing.T) {
	requireNativeBackend(t)
	python, err := pythonBaseProfile()
	if err != nil {
		t.Skipf("宿主未配置 Python：%v", err)
	}
	if os.Getenv("SANDBOX_PIP_LIBRARY") == "" {
		if err := exec.Command(python.Program, "-I", "-m", "pip", "--version").Run(); err != nil {
			t.Skip("需要为解释器安装 pip 或设置 SANDBOX_PIP_LIBRARY")
		}
	}
	house, preinstalled := t.TempDir(), t.TempDir()
	localWheel(t, house)
	// 预装目录中放另一个模块，证明两种模式可独立选择。
	if err := os.WriteFile(filepath.Join(preinstalled, "shared_greeter.py"), []byte("message = 'shared'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANDBOX_PYTHON_PACKAGES", preinstalled)
	t.Setenv("SANDBOX_WHEELHOUSE", house)
	service, err := newService()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.close(); err != nil {
			t.Error(err)
		}
	})
	for _, tc := range []struct{ group, code, want string }{
		{"project", "import demo_greeter\nprint(demo_greeter.message)", "from local wheel\n"},
		{"", "import shared_greeter, importlib.util\nassert importlib.util.find_spec('demo_greeter') is None\nprint(shared_greeter.message)", "shared\n"},
	} {
		result, err := service.execute(t.Context(), modelScript{Language: "python", Dependencies: tc.group, Code: tc.code})
		if err != nil || result.ExitCode != 0 || result.Stdout != tc.want || result.Truncated {
			t.Fatalf("依赖组 %q 结果 %+v，错误 %v", tc.group, result, err)
		}
	}
	lock := "demo-greeter==1.0.0 --hash=sha256:" + strings.Repeat("0", 64) + "\n"
	if err := os.WriteFile(filepath.Join(house, "requirements.txt"), []byte(lock), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := service.execute(t.Context(), modelScript{Language: "python", Dependencies: "project", Code: "print('executed')"})
	if err == nil || !strings.Contains(err.Error(), "pip") || result.Stdout != "" {
		t.Fatalf("哈希不匹配时应在执行脚本前终止：%+v %v", result, err)
	}
}

func TestModelServiceHandlesUnavailablePythonAndInvalidInput(t *testing.T) {
	requireNativeBackend(t)
	t.Setenv("SANDBOX_PYTHON", filepath.Join(t.TempDir(), "missing"))
	for _, tc := range []struct {
		input string
		fail  bool
	}{
		{input: `{"language":"shell","code":"printf ok"}`},
		{input: `{"language":"python","code":"print(1)"}`, fail: true},
		{input: `{"language":"python","dependencies":"project","code":"print(1)"}`, fail: true},
		{input: "invalid", fail: true},
	} {
		var buf bytes.Buffer
		code, err := run(t.Context(), strings.NewReader(tc.input), &buf)
		if (err != nil) != tc.fail || (code != 0) != tc.fail || tc.fail && buf.Len() != 0 {
			t.Fatalf("输入 %q，退出 %d，输出 %q，错误 %v", tc.input, code, &buf, err)
		}
	}
}

func TestModelIOErrors(t *testing.T) {
	requireNativeBackend(t)
	if _, err := readRequest(iotest.ErrReader(io.ErrUnexpectedEOF)); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	r.Close()
	defer w.Close()
	if _, err := run(t.Context(), strings.NewReader(`{"language":"shell","code":"exit 0"}`), w); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
}
