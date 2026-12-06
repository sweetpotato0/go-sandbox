package script

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestBuiltinWheelHashes(t *testing.T) {
	// PyPI 各版本发布页列出的完整 wheel 的 SHA-256。
	want := map[string]string{
		"jmespath-1.1.0-py3-none-any.whl": "a5663118de4908c91729bea0acadca56526eb2698e83de10cd116ae0f4e97c64",
		"tabulate-0.9.0-py3-none-any.whl": "024ca478df22e9340661486f85298cff5f6dcdba14f3813e8830015b9ed1948f",
	}
	bundle, err := preparePythonBuiltins()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := bundle.close(); err != nil {
			t.Error(err)
		}
	})
	if len(bundle.wheels) != len(want) {
		t.Fatalf("包列表：%q", bundle.wheels)
	}
	for _, name := range bundle.wheels {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if sum := fmt.Sprintf("%x", sha256.Sum256(data)); sum != want[filepath.Base(name)] {
			t.Errorf("%s 的 SHA-256 为 %s", name, sum)
		}
	}
}

func TestBuiltinCleanupOnConfigFailure(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	executor, err := New(Config{MaxOutputBytes: -1, Python: PythonConfig{Program: "/bin/sh", Builtins: true}})
	if err == nil {
		_ = executor.Close()
		t.Fatal("接受了错误的输出上限")
	}
	files, err := os.ReadDir(tmp)
	if err != nil || len(files) != 0 {
		t.Fatalf("初始化失败后仍有临时文件：%v，%v", files, err)
	}
}

func TestBuiltinTempDirectoryRequired(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	if b, err := preparePythonBuiltins(); err == nil {
		_ = b.close()
		t.Fatal("临时目录无效时应报告错误")
	}
}
