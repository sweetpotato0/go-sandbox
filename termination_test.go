//go:build linux || darwin

package sandbox

import (
	"os/exec"
	"runtime"
	"testing"
)

func TestProgramExitAndTerminationSignal(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("nsjail"); err != nil {
			t.Skip("需要 nsjail")
		}
	}
	termination := "kill -KILL $$"
	if runtime.GOOS == "linux" {
		// nsjail 中的工作负载是 PID 1，由内核在硬 CPU 时限到达时终止。
		termination = "ulimit -t 1 || exit 99; while :; do :; done"
	}
	cfg := Config{Profiles: map[string]Profile{
		"status": {Program: "/bin/sh", Args: []string{"-c", "exit 137"}},
		"signal": {Program: "/bin/sh", Args: []string{"-c", termination}},
	}}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, tc := range []struct {
		profile      string
		signal, code int
	}{{"status", 0, 137}, {"signal", 9, 137}} {
		if runtime.GOOS == "darwin" && tc.signal != 0 {
			tc.code = -1
		}
		result, err := r.Run(t.Context(), Request{Workspace: t.TempDir(), Profile: tc.profile}, Streams{})
		if err != nil || result.Signal != tc.signal || result.ExitCode != tc.code {
			t.Fatalf("%s: %+v, %v", tc.profile, result, err)
		}
	}
}

func TestTerminationDiagnostic(t *testing.T) {
	if got := taskSignal(15).Error(); got != "task terminated by signal 15" {
		t.Fatal(got)
	}
}
