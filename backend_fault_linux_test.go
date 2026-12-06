package sandbox

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestLinuxRequiredHostResources(t *testing.T) {
	h := localLinuxHost()
	h.arch = "riscv64"
	if _, err := h.backend(Limits{}); err == nil {
		t.Fatal("unsupported architecture accepted")
	}
	bin := t.TempDir()
	if err := os.Symlink("/bin/true", filepath.Join(bin, "nsjail")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	h = localLinuxHost()
	h.abs = func(string) (string, error) { return "", syscall.ENOENT }
	if _, err := h.backend(Limits{}); !errors.Is(err, syscall.ENOENT) {
		t.Fatal(err)
	}
	h = localLinuxHost()
	h.read = func(string) ([]byte, error) { return nil, syscall.EIO }
	t.Setenv("SANDBOX_CGROUP_ROOT", "")
	if _, err := h.delegatedCgroup(Limits{}); !errors.Is(err, syscall.EIO) {
		t.Fatal(err)
	}
	t.Setenv("SANDBOX_CGROUP_ROOT", "/sys/fs/cgroup")
	h = localLinuxHost()
	h.access = func(string, uint32) error { return syscall.EACCES }
	if _, err := h.delegatedCgroup(Limits{}); !errors.Is(err, syscall.EACCES) {
		t.Fatal(err)
	}
}
func TestLinuxMountPreparationFailure(t *testing.T) {
	in := invocation{Workspace: t.TempDir(), Scratch: t.TempDir(), Profile: Profile{Program: "/bin/true"}}
	assert := func(h linuxHost, kind error) {
		t.Helper()
		if _, err := h.jailConfig(in, Limits{}, ""); !errors.Is(err, kind) {
			t.Fatal(err)
		}
	}
	h := localLinuxHost()
	h.read = func(string) ([]byte, error) { return nil, syscall.EIO }
	assert(h, syscall.EIO)
	h = localLinuxHost()
	h.resolve = func(string) (string, error) { return "", os.ErrNotExist }
	assert(h, os.ErrNotExist)
	h = localLinuxHost()
	h.stat = func(string) (os.FileInfo, error) { return nil, syscall.EACCES }
	assert(h, syscall.EACCES)
	dir := t.TempDir()
	executable, err := exec.LookPath("sandbox-net")
	if err != nil {
		t.Skip("联网挂载测试需要部署用静态 sandbox-net")
	}
	helper := filepath.Join(dir, "sandbox-net")
	if err := os.Symlink(executable, helper); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	in.Proxy = &egressProxy{}
	h = localLinuxHost()
	h.resolve = func(p string) (string, error) {
		if p == helper {
			return "", syscall.ENOENT
		}
		return filepath.EvalSymlinks(p)
	}
	assert(h, syscall.ENOENT)
	isCA := func(p string) bool { return strings.HasPrefix(p, "/etc/") }
	h = localLinuxHost()
	h.stat = func(p string) (os.FileInfo, error) {
		if isCA(p) {
			return nil, syscall.EACCES
		}
		return os.Stat(p)
	}
	assert(h, syscall.EACCES)
	h.resolve = func(p string) (string, error) {
		if isCA(p) {
			return "", syscall.EIO
		}
		return filepath.EvalSymlinks(p)
	}
	h.stat = func(p string) (os.FileInfo, error) {
		if isCA(p) {
			return os.Stat(executable)
		}
		return os.Stat(p)
	}
	assert(h, syscall.EIO)
}
func TestNetLauncherRequiresExecutableImage(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	// 保留 ELF 的有效节表，把镜像类型设置为重定位目标文件。
	binary.LittleEndian.PutUint16(data[16:18], 1)
	name := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(name, data, 0700); err != nil {
		t.Fatal(err)
	}
	if err := validateNetLauncher(name); err == nil || !strings.Contains(err.Error(), "ELF executable") {
		t.Fatal(err)
	}
}
func TestJailPrivateFilesAndDiagnostics(t *testing.T) {
	h := localLinuxHost()
	dir := t.TempDir()
	var created *os.File
	h.temp = func(_, p string) (*os.File, error) {
		var err error
		created, err = os.CreateTemp(dir, p)
		return created, err
	}
	h.remove = func(string) error { return syscall.EACCES }
	if _, err := h.privateJailFile(); !errors.Is(err, syscall.EACCES) {
		t.Fatal(err)
	}
	if _, err := created.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}
	for _, phase := range []string{"config-write", "log-open", "log-seek", "log-read"} {
		t.Run(phase, func(t *testing.T) {
			var index int
			h := localLinuxHost()
			h.remove = func(string) error { return nil }
			h.temp = func(_, pattern string) (*os.File, error) {
				index++
				if index == 1 && phase == "config-write" {
					return os.Open("/dev/null")
				}
				if index == 2 {
					switch phase {
					case "log-open":
						return nil, syscall.EMFILE
					case "log-seek":
						r, w, err := os.Pipe()
						if err == nil {
							w.Close()
						}
						return r, err
					case "log-read":
						file := filepath.Join(dir, "write-only")
						if err := os.WriteFile(file, []byte("abc"), 0600); err != nil {
							return nil, err
						}
						return os.OpenFile(file, os.O_WRONLY, 0)
					}
				}
				return os.CreateTemp(dir, pattern)
			}
			code, err := h.runJail(t.Context(), "/bin/true", Profile{Program: "/bin/true"}, "profile", io.Discard, io.Discard, nil)
			if code != -1 || err == nil {
				t.Fatal(code, err)
			}
		})
	}
}
