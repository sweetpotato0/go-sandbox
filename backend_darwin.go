package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const seatbelt = "/usr/bin/sandbox-exec"

func platformBackend(limits Limits) (backend, error) {
	if limits != (Limits{}) {
		return nil, fmt.Errorf("Seatbelt cannot enforce per-task CPU, memory, or PID quotas: %w", ErrUnsupportedLimit)
	}
	if _, err := exec.LookPath(seatbelt); err != nil {
		return nil, fmt.Errorf("locating Seatbelt: %w", err)
	}
	return runSeatbelt, nil
}

// The root directory itself is opened by dyld at process startup. Its contents
// have separate paths and remain subject to the file rules below. Mach services
// and socket operations receive no grants.
const seatbeltBase = `(version 1)
(deny default)
(allow process-exec process-fork)
(allow signal (target same-sandbox))
(allow sysctl-read)
(allow file-read-data (literal "/"))
(allow file-read-metadata (literal "/var") (literal "/tmp") (literal "/etc"))
(allow file-read* file-map-executable
  (subpath "/bin") (subpath "/usr/bin") (subpath "/usr/lib")
  (subpath "/System/Library/Frameworks") (subpath "/System/Library/PrivateFrameworks")
  (subpath "/System/Library/dyld") (subpath "/System/Volumes/Preboot/Cryptexes/OS/System/Library/dyld")
  (literal "/private/var/select/sh") (literal (param "PROGRAM")))
(allow file-read* (literal "/dev/urandom") (literal "/dev/random"))
(allow file-read* file-write-data (literal "/dev/null"))
(allow file-read* file-write* file-map-executable (subpath (param "WORK")) (subpath (param "SCRATCH")))
(deny file-write-unlink (literal (param "WORK")) (literal (param "SCRATCH")))
(deny file-clone (vnode-type DIRECTORY))
`

func seatbeltArgs(job invocation) ([]string, error) {
	scratch, err := filepath.EvalSymlinks(job.Scratch)
	if err != nil {
		return nil, err
	}
	program, err := filepath.EvalSymlinks(job.Profile.Program)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(program)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return nil, fmt.Errorf("program %q is not executable", program)
	}
	args := []string{"-D", "WORK=" + job.Workspace, "-D", "SCRATCH=" + scratch, "-D", "PROGRAM=" + program}
	var policy strings.Builder
	policy.WriteString(seatbeltBase)
	for i, path := range job.Profile.ReadOnly {
		canonical, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, err
		}
		if canonical == "/" || intersects(canonical, job.Workspace) || intersects(canonical, scratch) {
			return nil, fmt.Errorf("read-only path %q overlaps a writable grant or names the root", path)
		}
		key := fmt.Sprintf("READ%d", i)
		args = append(args, "-D", key+"="+canonical)
		fmt.Fprintf(&policy, "(allow file-read* file-map-executable (subpath (param %q)))\n", key)
	}
	// getcwd walks up from the workspace. Grant stat on its ancestors without
	// granting directory listing or access to their neighboring files.
	for parent, i := filepath.Dir(job.Workspace), 0; parent != "/"; parent, i = filepath.Dir(parent), i+1 {
		key := fmt.Sprintf("PARENT%d", i)
		args = append(args, "-D", key+"="+parent)
		fmt.Fprintf(&policy, "(allow file-read-metadata (literal (param %q)))\n", key)
	}
	// Descriptor 3 confirms the system launcher installed this profile. The
	// fixed script closes the descriptor before exec and passes each argument
	// as a separate value, including quotes, whitespace and newlines.
	const launch = `[ -x "$1" ] && printf R >&3 || exit 126; exec 3>&-; exec "$@"`
	args = append(args, "-p", policy.String(), "/bin/sh", "-c", launch, "sandbox", program)
	return append(args, job.Profile.Args...), nil
}

func intersects(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func runSeatbelt(ctx context.Context, job invocation, stdout, stderr io.Writer) (int, error) {
	args, err := seatbeltArgs(job)
	if err != nil {
		return -1, err
	}
	ready, marker, err := os.Pipe()
	if err != nil {
		return -1, err
	}
	defer ready.Close()

	cmd := exec.CommandContext(ctx, seatbelt, args...)
	cmd.Dir = job.Workspace
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + job.Scratch, "TMPDIR=" + job.Scratch, "LC_ALL=C"}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.ExtraFiles = []*os.File{marker}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	killGroup := func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.Cancel = killGroup
	// A background process can still hold an output pipe after the foreground
	// program exits. Bound pipe drain before cleaning up the process group.
	cmd.WaitDelay = 250 * time.Millisecond
	err = cmd.Start()
	marker.Close()
	if err != nil {
		return -1, err
	}
	var token [1]byte
	_, readyErr := io.ReadFull(ready, token[:])
	err = cmd.Wait()
	_ = killGroup()
	if cause := context.Cause(ctx); cause != nil {
		return -1, cause
	}
	if readyErr != nil || token[0] != 'R' {
		return -1, fmt.Errorf("Seatbelt could not launch the program: %w", errors.Join(readyErr, err))
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return cmd.ProcessState.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}
