//go:build linux

package sandbox

import (
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// nsjail creates the task as PID 1 of a fresh PID namespace. When that
// process exits, Linux terminates the other processes in that namespace.
// linuxHost 绑定本节点的文件系统及进程启动依赖。每个执行器保有自己的快照。
type linuxHost struct {
	arch    string
	abs     func(string) (string, error)
	resolve func(string) (string, error)
	read    func(string) ([]byte, error)
	stat    func(string) (os.FileInfo, error)
	access  func(string, uint32) error
	remove  func(string) error
	temp    func(string, string) (*os.File, error)
}

func localLinuxHost() linuxHost {
	return linuxHost{runtime.GOARCH, filepath.Abs, filepath.EvalSymlinks, os.ReadFile, os.Stat, syscall.Access, os.Remove, os.CreateTemp}
}

func platformBackend(l Limits) (backend, error) {
	return localLinuxHost().backend(l)
}

func (h linuxHost) backend(l Limits) (backend, error) {
	if h.arch != "arm64" && h.arch != "amd64" {
		return nil, fmt.Errorf("the nsjail syscall policy does not support %s", h.arch)
	}
	jail, err := exec.LookPath("nsjail")
	if err != nil {
		return nil, fmt.Errorf("find nsjail: %w", err)
	}
	jail, err = h.abs(jail)
	if err != nil {
		return nil, err
	}
	root := ""
	if l != (Limits{}) {
		root, err = h.delegatedCgroup(l)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnsupportedLimit, err)
		}
	}
	return func(ctx context.Context, in invocation, stdout, stderr io.Writer) (int, error) {
		cfg, err := h.jailConfig(in, l, root)
		if err != nil {
			return -1, err
		}
		return h.runJail(ctx, jail, in.Profile, cfg, stdout, stderr, in.Proxy)
	}, nil
}

func (h linuxHost) delegatedCgroup(l Limits) (string, error) {
	// nsjail converts milliseconds per second to microseconds in a uint32.
	if int64(l.CPUPercent) > math.MaxUint32/10000 || int64(l.PIDs) > math.MaxUint32 {
		return "", errors.New("requested CPU or PID quota exceeds nsjail's range")
	}
	root := os.Getenv("SANDBOX_CGROUP_ROOT")
	if root == "" {
		membership, err := h.read("/proc/self/cgroup")
		if err != nil {
			return "", err
		}
		for line := range strings.SplitSeq(string(membership), "\n") {
			path, ok := strings.CutPrefix(line, "0::/")
			if ok && filepath.IsLocal(filepath.Join(".", path)) {
				root = filepath.Join("/sys/fs/cgroup", path)
				break
			}
		}
	}
	if !filepath.IsAbs(root) {
		return "", errors.New("a delegated cgroup v2 directory is required")
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(root, &fs); err != nil {
		return "", err
	}
	const cgroup2SuperMagic = 0x63677270
	if fs.Type != cgroup2SuperMagic {
		return "", fmt.Errorf("%s is not a cgroup v2 filesystem", root)
	}
	data, err := os.ReadFile(filepath.Join(root, "cgroup.subtree_control"))
	if err != nil {
		return "", err
	}
	enabled := strings.Fields(string(data))
	for name, needed := range map[string]bool{"cpu": l.CPUPercent > 0, "memory": l.MemoryBytes > 0, "pids": l.PIDs > 0} {
		if needed && !slices.Contains(enabled, name) {
			return "", fmt.Errorf("enable %s in the delegated cgroup %s", name, root)
		}
	}
	if err := h.access(root, 2); err != nil {
		return "", fmt.Errorf("write delegated cgroup %s: %w", root, err)
	}
	return root, nil
}

// Linux amd64 and arm64 use syscall 425 for io_uring_setup. Older
// packaged Kafel tables require the numeric spelling for that syscall.
const jailBase = `mode: ONCE
cwd: "/workspace"
clone_newuser: true
clone_newns: true
clone_newpid: true
clone_newnet: true
clone_newipc: true
clone_newuts: true
mount_proc: false
keep_caps: false
disable_no_new_privs: false
forward_signals: false
time_limit: 0
keep_env: false
envar: "PATH=/usr/bin:/bin"
envar: "HOME=/tmp"
envar: "TMPDIR=/tmp"
envar: "LANG=C"
log_level: INFO
rlimit_fsize_type: SOFT
rlimit_cpu_type: SOFT
rlimit_as_type: SOFT
mount { dst: "/" fstype: "tmpfs" options: "size=8m" is_dir: true rw: false nosuid: true nodev: true }
`

// This path is outside the writable workspace and scratch mounts.
const jailLauncher = "/.go-sandbox-net"

const blockedCalls = "socketpair, SYSCALL[425], mount, pivot_root, ptrace, setns, unshare, open_by_handle_at, bpf"
const tcpSocketRule = "socket(domain, kind, protocol) { domain != 2 || (kind & 15) != 1 || (protocol != 0 && protocol != 6) }"

// nsjail 3.4 recursively binds source trees, but only remounts the top
// bind read-only. A writable submount cannot be exposed through a read grant.
func writableMounts(info string) []string {
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	var paths []string
	for line := range strings.SplitSeq(info, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 6 && slices.Contains(strings.Split(fields[5], ","), "rw") {
			paths = append(paths, unescape.Replace(fields[4]))
		}
	}
	return paths
}

func (h linuxHost) jailConfig(in invocation, l Limits, cgroup string) (string, error) {
	data, err := h.read("/proc/self/mountinfo")
	if err != nil {
		return "", err
	}
	writable := writableMounts(string(data))
	var b strings.Builder
	b.WriteString(jailBase)
	socketRule := "socket"
	if in.Proxy != nil {
		socketRule = tcpSocketRule
		b.WriteString("iface_no_lo: false\npass_fd: 5\n")
	}
	fmt.Fprintf(&b, "seccomp_string: %q\n", "ERRNO(1) { "+socketRule+", "+blockedCalls+" } DEFAULT ALLOW")
	mount := func(src, dest string, rw bool) {
		fmt.Fprintf(&b, "mount { src: %s dst: %s is_bind: true rw: %t nosuid: true nodev: true }\n", strconv.Quote(src), strconv.Quote(dest), rw)
	}
	readOnly := func(path string) error {
		source, err := h.resolve(path)
		if err != nil {
			return err
		}
		for _, nested := range writable {
			if strings.HasPrefix(nested, source+"/") {
				return fmt.Errorf("read-only directory %s contains writable mount %s", path, nested)
			}
		}
		mount(source, path, false)
		return nil
	}
	// Expose the system's executable and loader directories. /etc, /home,
	// /run, /proc and /usr/local need explicit grants if a tool uses them.
	var system []string
	for _, path := range []string{"/bin", "/lib", "/lib64", "/usr/bin", "/usr/lib", "/usr/lib64"} {
		_, err := h.stat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if err := readOnly(path); err != nil {
			return "", err
		}
		system = append(system, path)
	}
	b.WriteString("mount { src: \"/dev/null\" dst: \"/dev/null\" is_bind: true rw: true nosuid: true noexec: true }\n")
	mount(in.Workspace, "/workspace", true)
	mount(in.Scratch, "/tmp", true)
	for _, path := range append(slices.Clone(in.Profile.ReadOnly), in.Profile.Program) {
		path = filepath.Clean(path)
		if slices.ContainsFunc(system, func(dir string) bool { return path == dir || strings.HasPrefix(path, dir+"/") }) {
			continue
		}
		if in.Proxy != nil && (path == jailLauncher || strings.HasPrefix(path, jailLauncher+"/")) {
			return "", fmt.Errorf("path %q is reserved for the Linux launcher", path)
		}
		if path == "/workspace" || strings.HasPrefix(path, "/workspace/") || path == "/tmp" || path == "/" {
			return "", fmt.Errorf("read-only mount %q overlaps a reserved jail path", path)
		}
		if _, err := h.stat(path); err != nil {
			return "", err
		}
		if err := readOnly(path); err != nil {
			return "", err
		}
		system = append(system, path)
	}
	if in.Proxy != nil {
		helper, err := exec.LookPath("sandbox-net")
		if err != nil || !filepath.IsAbs(helper) {
			return "", errors.New("install sandbox-net in the service's trusted PATH")
		}
		helper, err = h.resolve(helper)
		if err != nil {
			return "", err
		}
		for _, dir := range []string{in.Workspace, in.Scratch} {
			if helper == dir || strings.HasPrefix(helper, dir+"/") {
				return "", errors.New("sandbox-net must be outside the writable workspace and scratch")
			}
		}
		// The helper executes before any workload. A static image prevents a
		// loader or preload hook from a profile grant from running at that point.
		if err := validateNetLauncher(helper); err != nil {
			return "", err
		}
		mount(helper, jailLauncher, false)
		for _, ca := range []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/ca-bundle.pem", "/etc/ssl/cert.pem", "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"} {
			if info, err := h.stat(ca); err == nil && info.Mode().IsRegular() {
				if err := readOnly(ca); err != nil {
					return "", err
				}
				fmt.Fprintf(&b, "envar: %s\n", strconv.Quote("SSL_CERT_FILE="+ca))
				break
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
	}
	if l != (Limits{}) {
		fmt.Fprintf(&b, "use_cgroupv2: true\ncgroupv2_mount: %s\ncgroup_mem_max: %d\ncgroup_cpu_ms_per_sec: %d\ncgroup_pids_max: %d\n",
			strconv.Quote(cgroup), l.MemoryBytes, uint64(l.CPUPercent)*10, l.PIDs)
	}
	return b.String(), nil
}

func validateNetLauncher(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return errors.New("sandbox-net must be an executable regular file")
	}
	bin, err := elf.Open(path)
	if err != nil {
		return fmt.Errorf("sandbox-net must be a static Linux executable: %w", err)
	}
	defer bin.Close()
	if bin.Type != elf.ET_EXEC && bin.Type != elf.ET_DYN {
		return errors.New("sandbox-net must be an ELF executable")
	}
	for _, segment := range bin.Progs {
		if segment.Type == elf.PT_INTERP {
			return errors.New("sandbox-net must be built with CGO_ENABLED=0 and linked statically")
		}
	}
	return nil
}

// An unlinked host file cannot appear through a workspace or read grant that
// includes the host temporary directory. nsjail receives it as a descriptor.
func (h linuxHost) privateJailFile() (*os.File, error) {
	f, err := h.temp("", "nsjail-")
	if err != nil {
		return nil, err
	}
	if err := h.remove(f.Name()); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (h linuxHost) runJail(ctx context.Context, jail string, p Profile, cfg string, stdout, stderr io.Writer, proxy *egressProxy) (int, error) {
	config, err := h.privateJailFile()
	if err != nil {
		return -1, err
	}
	defer config.Close()
	if _, err = io.WriteString(config, cfg); err != nil {
		return -1, err
	}
	// The supervisor's log FD is private. nsjail closes it during exec,
	// so task stderr and task exit codes (even 255) cannot spoof startup.
	log, err := h.privateJailFile()
	if err != nil {
		return -1, err
	}
	defer log.Close()
	args := []string{"--log_fd", "3", "--config", "/proc/self/fd/4", "--"}
	if proxy != nil {
		args = append(args, jailLauncher)
	}
	args = append(args, p.Program)
	cmd := exec.CommandContext(ctx, jail, append(args, p.Args...)...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.ExtraFiles = []*os.File{log, config}
	// SIGTERM lets the supervisor reap PID 1 and clean its cgroup.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	if proxy == nil {
		err = cmd.Run()
	} else {
		var linkErr error
		err, linkErr = localProxySockets().runWithProxy(ctx, cmd, proxy)
		if cause := context.Cause(ctx); cause != nil {
			return -1, cause
		}
		if linkErr != nil {
			return -1, fmt.Errorf("start jailed proxy: %w", linkErr)
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		return -1, cause
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return -1, err
	}
	code := cmd.ProcessState.ExitCode()
	// Diagnostics are under the service's control. Read only the tail so
	// a large trusted profile does not turn into a large response.
	size, err := log.Seek(0, io.SeekEnd)
	if err != nil {
		return -1, err
	}
	start := max(int64(0), size-8192)
	data, err := io.ReadAll(io.NewSectionReader(log, start, size-start))
	if err != nil {
		return -1, err
	}
	signal, confirmed := jailReportedExit(string(data), code)
	if !confirmed {
		return -1, fmt.Errorf("nsjail did not confirm task completion (status %d): %s", code, strings.TrimSpace(string(data)))
	}
	if signal != 0 {
		return code, signal
	}
	return code, nil
}

func jailReportedExit(diag string, code int) (taskSignal, bool) {
	if code < 0 || strings.Contains("\n"+diag, "\n[E][") || strings.Contains("\n"+diag, "\n[F][") {
		return 0, false
	}
	exited := fmt.Sprintf(" exited with status: %d, (PIDs left: 0)", code)
	for line := range strings.SplitSeq(diag, "\n") {
		if !strings.HasPrefix(line, "[I][") || !strings.Contains(line, "] pid=") {
			continue
		}
		if strings.HasSuffix(line, exited) {
			return 0, true
		}
		if code > 128 && strings.Contains(line, " terminated with signal: ") && strings.HasSuffix(line, fmt.Sprintf(" (%d), (PIDs left: 0)", code-128)) {
			return taskSignal(code - 128), true
		}
	}
	return 0, false
}
