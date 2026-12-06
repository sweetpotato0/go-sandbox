//go:build darwin || linux

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The child exits without Close, releasing its OS lock while leaving its files.
func TestSessionStorageProcessExit(t *testing.T) {
	if base := os.Getenv("GO_SANDBOX_STORAGE_CHILD"); base != "" {
		s, err := openSessionStorage(base)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.path, "stale"), []byte("stale"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "child-result"), []byte(s.path), 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	base := t.TempDir()
	live, err := openSessionStorage(base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := live.close(); err != nil {
			t.Error(err)
		}
	}()
	if err := os.WriteFile(filepath.Join(live.path, "live"), []byte("active"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSessionStorageProcessExit$")
	cmd.Env = append(os.Environ(), "GO_SANDBOX_STORAGE_CHILD="+base)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	stale, err := os.ReadFile(filepath.Join(base, "child-result"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(string(stale), "stale")); err != nil {
		t.Fatal("child failed to leave a workspace", err)
	}
	other, err := openSessionStorage(base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := other.close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := os.Stat(string(stale)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale workspace still exists, stat=%v", err)
	}
	if data, err := os.ReadFile(filepath.Join(live.path, "live")); err != nil || string(data) != "active" {
		t.Fatal("removed active instance", err)
	}
}

func TestSessionStorageDoesNotClaimForeignObjects(t *testing.T) {
	base := t.TempDir()
	first, err := openSessionStorage(base)
	if err != nil {
		t.Fatal(err)
	}
	namespace := filepath.Dir(filepath.Dir(first.path))
	marker, err := os.ReadFile(filepath.Join(filepath.Dir(first.path), storageMarker))
	if err != nil {
		t.Fatal(err)
	}
	if err := first.close(); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(base, "go-sandbox-sessions-leftover")
	foreign := filepath.Join(namespace, "instance-"+strings.Repeat("a", 26))
	for _, dir := range []string{foreign, unrelated} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "keep"), []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// A copied marker and a lookalike directory are insufficient proof of ownership.
	if err := os.WriteFile(filepath.Join(foreign, storageMarker), marker, 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(namespace, "instance-"+strings.Repeat("b", 26))
	if err := os.Symlink(unrelated, alias); err != nil {
		t.Fatal(err)
	}
	s, err := openSessionStorage(base)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{foreign, unrelated} {
		if data, err := os.ReadFile(filepath.Join(dir, "keep")); err != nil || string(data) != "keep" {
			t.Fatalf("lost external data %v", err)
		}
	}
	if info, err := os.Lstat(alias); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("foreign link removed: %v", err)
	}
}

func TestSessionStorageRefusesUntrustedBaseOrNamespace(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := openSessionStorage(base); err == nil {
		t.Fatal("accepted a shared writable base")
	}
	if err := os.Chmod(base, 0700); err != nil {
		t.Fatal(err)
	}
	ns := filepath.Join(base, storageNamespace)
	if err := os.Mkdir(ns, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ns, "private"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := openSessionStorage(base); err == nil {
		t.Fatal("claimed unmarked namespace")
	}
	if data, err := os.ReadFile(filepath.Join(ns, "private")); err != nil || string(data) != "keep" {
		t.Fatal("changed external namespace", err)
	}
}

func TestSessionStorageRetriesCleanup(t *testing.T) {
	base := t.TempDir()
	s, err := openSessionStorage(base)
	if err != nil {
		t.Fatal(err)
	}
	unknown := filepath.Join(filepath.Dir(s.path), "unmanaged")
	if err := os.WriteFile(unknown, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err == nil {
		t.Fatal("removed an unknown file during cleanup")
	}
	if b, err := os.ReadFile(unknown); err != nil || string(b) != "keep" {
		t.Fatalf("unrelated file lost: %v", err)
	}
	other, err := openSessionStorage(base)
	if err != nil {
		t.Fatalf("failed close released the instance lock: %v", err)
	}
	defer func() {
		if err := other.close(); err != nil {
			t.Error(err)
		}
	}()
	if err := os.Remove(unknown); err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
}

func TestSessionStorageConcurrentStartAndClose(t *testing.T) {
	base := t.TempDir()
	const managers = 8
	errs := make(chan error, managers)
	for range managers {
		go func() {
			s, err := openSessionStorage(base)
			if err == nil {
				if _, err = os.Stat(s.path); err == nil {
					err = s.close()
				}
			}
			errs <- err
		}()
	}
	for range managers {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

func TestStorageWithoutBaseLeavesOtherInstancesAlone(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	first, err := openSessionStorage("")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := first.close(); err != nil {
			t.Error(err)
		}
	}()
	second, err := openSessionStorage("")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(first.path) != temp || filepath.Dir(second.path) != temp || first.path == second.path {
		t.Fatal("unexpected temporary instance locations")
	}
	if err := second.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first.path); err != nil {
		t.Error(err)
	}
	t.Setenv("TMPDIR", filepath.Join(temp, "missing"))
	if _, err := openSessionStorage(""); err == nil {
		t.Fatal("missing TMPDIR accepted")
	}
	if _, err := openSessionStorage("relative"); err == nil {
		t.Fatal("relative BaseDir accepted")
	}
}

func TestSessionStoragePreservesReplacedInstance(t *testing.T) {
	s, err := openSessionStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(s.path)
	backup := dir + "-moved"
	if err := os.Rename(dir, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err == nil {
		t.Fatal("removed a different directory")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Error(err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, dir); err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
}

func TestSessionStorageRecoveryRetry(t *testing.T) {
	base := t.TempDir()
	s, err := openSessionStorage(base)
	if err != nil {
		t.Fatal(err)
	}
	unknown := filepath.Join(filepath.Dir(s.path), "foreign")
	if err := os.WriteFile(unknown, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.lock.Close(); err != nil {
		t.Fatal(err)
	} // Simulate a crash.
	if _, err := openSessionStorage(base); err == nil {
		t.Fatal("ignored incomplete recovery")
	}
	if b, err := os.ReadFile(unknown); err != nil || string(b) != "keep" {
		t.Errorf("removed unknown data: %v", err)
	}
	if err := os.Remove(unknown); err != nil {
		t.Fatal(err)
	}
	retry, err := openSessionStorage(base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := retry.close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := os.Stat(filepath.Dir(s.path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestSessionStorageRejectsUnsafeNamespaceMarker(t *testing.T) {
	base := t.TempDir()
	s, err := openSessionStorage(base)
	if err != nil {
		t.Fatal(err)
	}
	ns := filepath.Dir(filepath.Dir(s.path))
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(ns, storageMarker)
	if err := os.Chmod(marker, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := openSessionStorage(base); err == nil {
		t.Fatal("accepted a public namespace marker")
	}
	if err := os.Chmod(marker, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ns, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := openSessionStorage(base); err == nil {
		t.Fatal("accepted a public namespace")
	}
	if err := os.Chmod(ns, 0700); err != nil {
		t.Fatal(err)
	}
	backup := ns + "-backup"
	if err := os.Rename(ns, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(backup, ns); err != nil {
		t.Fatal(err)
	}
	if _, err := openSessionStorage(base); err == nil {
		t.Fatal("followed a namespace symlink")
	}
}

func TestSessionStoragePermissionErrorsCanBeRetried(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	base := t.TempDir()
	if err := os.Chmod(base, 0500); err != nil {
		t.Fatal(err)
	}
	if _, err := openSessionStorage(base); err == nil {
		t.Fatal("created namespace in a read-only directory")
	}
	if err := os.Chmod(base, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := openSessionStorage(base)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(s.path)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err == nil {
		t.Fatal("failed removal went unreported")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	tmp, err := openSessionStorage("")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(temp, 0500); err != nil {
		t.Fatal(err)
	}
	if err := tmp.close(); err == nil {
		t.Fatal("failed temporary cleanup went unreported")
	}
	if err := os.Chmod(temp, 0700); err != nil {
		t.Fatal(err)
	}
	if err := tmp.close(); err != nil {
		t.Fatal(err)
	}
}

func TestStorageAlreadyRemovedOnClose(t *testing.T) {
	s, err := openSessionStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Operators may remove the entire instance during manual cleanup.
	if err := os.RemoveAll(filepath.Dir(s.path)); err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
}

func TestStorageMarkersRejectClosedDescriptors(t *testing.T) {
	dir, err := openStorageDir(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := setStorageMarker(dir, "instance"); err != nil {
		t.Fatal(err)
	}
	if err := setStorageMarker(dir, "instance"); !errors.Is(err, os.ErrExist) {
		t.Fatal("existing owner marker overwritten", err)
	}
	if err := dir.Close(); err != nil {
		t.Fatal(err)
	}
	if err := setStorageMarker(dir, "instance"); !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}
	if ok, err := validStorageMarker(dir, "instance"); ok || !errors.Is(err, os.ErrClosed) {
		t.Fatal(ok, err)
	}
	if err := removeStorageInstance(dir); !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}
}

func TestRecoveryWithInvalidPathComponent(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := recoverStorage(filepath.Join(base, "already-gone")); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(file, "child")
	if err := recoverStorage(child); err == nil {
		t.Fatal("non-directory accepted")
	}
	if err := recoverStorage(file); err != nil {
		t.Fatal(err)
	}
	if err := ensureStorageNamespace(base, child); err == nil {
		t.Fatal("namespace below file accepted")
	}
	if err := unlockTree(testCleanupRoot(t, base), "file/child"); err == nil {
		t.Fatal("invalid cleanup path accepted")
	}
}

func testCleanupRoot(t *testing.T, path string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	return root
}

func TestCleanupPermissionFailureCanBeRetried(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("需要无特权用户来检查目录权限")
	}
	for _, mode := range []os.FileMode{0, 0400} {
		parent := t.TempDir()
		child := filepath.Join(parent, "child")
		if err := os.Mkdir(child, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(parent, mode); err != nil {
			t.Fatal(err)
		}
		err := removeManagedDir(child)
		if restore := os.Chmod(parent, 0700); restore != nil {
			t.Fatal(restore)
		}
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("mode %o: %v", mode, err)
		}
		if err := removeManagedDir(child); err != nil {
			t.Fatal(err)
		}
	}
}
