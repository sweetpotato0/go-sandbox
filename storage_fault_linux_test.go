package sandbox

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// Linux 下让 strace 在独立测试进程对指定的卷操作返回 EIO。普通调用者不会附加追踪器。
func TestStorageKernelFailures(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("系统调用故障测试需要可追踪子进程的 Linux 测试环境")
	}
	for _, name := range []string{"strace", "python3"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("需要 %s", name)
		}
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "python3", "testdata/storage_faults.py", bin, t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("存储故障测试：%v\n%s", err, out)
	}
}

// 参数全部来自 TestStorageKernelFailures 创建的私有临时目录。
// 在一个 OS 线程上执行一次操作，追踪器只在 READY 与 RESULT 之间附加该线程。
func TestStorageKernelFailureChild(t *testing.T) {
	scenario := os.Getenv("GO_SANDBOX_STORAGE_TEST_SCENARIO")
	if scenario == "" {
		t.Skip("由故障测试启动")
	}
	base := os.Getenv("GO_SANDBOX_STORAGE_TEST_BASE")
	var storage *sessionStorage
	var err error
	var session *Session
	var manager *Manager
	var runner *Runner
	var root *os.Root
	dummyBackend := func(context.Context, invocation, io.Writer, io.Writer) (int, error) { return 0, nil }
	switch scenario {
	case "upload", "download", "script", "runner", "manager-close":
		runner, err = newRunner(testConfig(), dummyBackend)
		if err != nil {
			t.Fatal(err)
		}
		manager, err = NewManager(runner, ManagerOptions{BaseDir: base})
		if err != nil {
			t.Fatal(err)
		}
		session, err = manager.Create(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if scenario == "download" {
			if _, err := session.WriteFile(t.Context(), "artifact", strings.NewReader("text")); err != nil {
				t.Fatal(err)
			}
		}
	case "unlock":
		if err := os.MkdirAll(filepath.Join(base, "outer", "inner"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(base, "outer", "inner", "readonly"), 0500); err != nil {
			t.Fatal(err)
		}
		root, err = os.OpenRoot(base)
		if err != nil {
			t.Fatal(err)
		}
	}
	switch scenario {
	case "recover", "remove":
		storage, err = openSessionStorage(base)
		if err != nil {
			t.Fatal(err)
		}
		if scenario == "recover" {
			if err := storage.lock.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	fmt.Println("READY", syscall.Gettid())
	pipe := bufio.NewReader(os.Stdin)
	if _, err := pipe.ReadByte(); err != nil {
		t.Fatal(err)
	}
	switch scenario {
	case "upload":
		_, err = session.WriteFile(t.Context(), "artifact", strings.NewReader("contents"))
	case "download":
		_, err = session.ReadFile(t.Context(), "artifact", io.Discard)
	case "script":
		_, err = manager.RunScript(t.Context(), "task", "exit 0", Streams{})
	case "runner":
		_, err = session.Run(t.Context(), "task", nil, Streams{})
	case "manager-close":
		err = manager.Close()
	case "unlock":
		err = unlockTree(root, "outer")
	case "create":
		storage, err = openSessionStorage(base)
	case "recover":
		err = recoverStorage(filepath.Dir(storage.path))
	case "remove":
		err = storage.close()
	default:
		t.Fatalf("未知用例 %q", scenario)
	}
	switch {
	case err == nil:
		fmt.Println("RESULT ok")
	case errors.Is(err, syscall.EIO):
		fmt.Println("RESULT EIO")
	default:
		fmt.Printf("RESULT %v\n", err)
	}
	if _, err := pipe.ReadByte(); err != nil {
		t.Fatal(err)
	}
}
