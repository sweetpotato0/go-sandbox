//go:build linux || darwin

package script_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

// 分别运行各子基准可获得独立的子进程内存高水位。所有样本使用同一版真实 wheel。
func BenchmarkDependency(b *testing.B) {
	const wheel = "tabulate-0.9.0-py3-none-any.whl"
	const lock = "tabulate==0.9.0 --hash=sha256:024ca478df22e9340661486f85298cff5f6dcdba14f3813e8830015b9ed1948f\n"
	wheelDir := b.TempDir()
	data, err := os.ReadFile(filepath.Join("builtinwheels", wheel))
	if err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wheelDir, wheel), data, 0600); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wheelDir, "requirements.txt"), []byte(lock), 0600); err != nil {
		b.Fatal(err)
	}

	for _, mode := range []string{"builtin", "fresh", "session"} {
		b.Run(mode, func(b *testing.B) {
			e, err := script.New(script.Config{Python: script.PythonConfig{Builtins: mode == "builtin", Wheelhouse: wheelDir, PipLibrary: os.Getenv("GO_SANDBOX_TEST_PIP_LIBRARY")}, MaxDuration: time.Minute})
			if err != nil {
				b.Fatal(err)
			}
			defer e.Close()
			run := e.Run
			profile := "python-project"
			if mode == "builtin" {
				profile = "python"
			}
			if mode == "session" {
				s, err := e.NewSession(b.Context())
				if err != nil {
					b.Fatal(err)
				}
				defer s.Close()
				run = s.Run
			}
			once := func() time.Duration {
				start := time.Now()
				var diag bytes.Buffer
				r, err := run(b.Context(), profile, "import tabulate; assert tabulate.__version__ == '0.9.0'", sandbox.Streams{Stderr: &diag})
				if err != nil || r.ExitCode != 0 {
					b.Fatalf("执行依赖样本：%v / %+v / %s", err, r, diag.String())
				}
				return time.Since(start)
			}
			if mode == "session" {
				once()
			} // 安装发生在计时之前。
			durations := make([]time.Duration, 0, b.N)
			b.ResetTimer()
			for range b.N {
				durations = append(durations, once())
			}
			b.StopTimer()
			slices.Sort(durations)
			b.ReportMetric(float64(durations[len(durations)/2].Microseconds())/1000, "ms/median")
			var usage syscall.Rusage
			if err := syscall.Getrusage(syscall.RUSAGE_CHILDREN, &usage); err != nil {
				b.Fatal(fmt.Errorf("读取子进程内存：%w", err))
			}
			// Linux 单位为 KiB，macOS 单位为字节。
			scale := float64(1024)
			if runtime.GOOS == "darwin" {
				scale = 1024 * 1024
			}
			b.ReportMetric(float64(usage.Maxrss)/scale, "MiB/child-peak")
		})
	}
}
