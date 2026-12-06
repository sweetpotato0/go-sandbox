package script

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
)

// 通过 strace 令已解析到的部署目录在最后一次 stat 时返回 EIO。
func TestPackageDirectoryVolumeFailure(t *testing.T) {
	dir := os.Getenv("GO_SANDBOX_STAT_ERROR_TEST_DIR")
	if dir != "" {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if _, err := packageDirectory("Wheelhouse", dir); !errors.Is(err, syscall.EIO) {
			t.Fatalf("部署目录 I/O 错误：%v", err)
		}
		return
	}
	if _, err := exec.LookPath("strace"); err != nil {
		t.Skip("目录错误验证需要 strace")
	}
	volume := t.TempDir()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-qqf", "-e", "trace=newfstatat", "-e", "inject=newfstatat:error=EIO:when=2", "-P", volume, "--", bin, "-test.run=^TestPackageDirectoryVolumeFailure$"}
	if dest := os.Getenv("SANDBOX_TEST_COVER_DIR"); dest != "" {
		f, err := os.CreateTemp(dest, "script-volume-*.out")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-test.coverprofile="+f.Name())
	}
	cmd := exec.CommandContext(t.Context(), "strace", args...)
	cmd.Env = append(os.Environ(), "GO_SANDBOX_STAT_ERROR_TEST_DIR="+volume, "GORACE=atexit_sleep_ms=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("strace: %v\n%s", err, out)
	}
}
