//go:build darwin || linux

package sandbox

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const storageNamespace = ".go-sandbox-sessions-v1"
const storageMarker = ".owner"

// Each manager locks its private instance directory, the parent of the task
// data. Session processes cannot open the directory or its ownership marker.
type sessionStorage struct {
	path string
	lock *os.File
}

func openSessionStorage(base string) (*sessionStorage, error) {
	if base == "" {
		path, err := os.MkdirTemp("", "go-sandbox-sessions-")
		if err != nil {
			return nil, err
		}
		return &sessionStorage{path: path}, nil
	}
	if !filepath.IsAbs(base) {
		return nil, errors.New("session base must be absolute")
	}
	parent, err := openStorageDir(base, false)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	// Serialize namespace creation and publication of a locked instance. A
	// scanner can never see an active workspace before its owner holds flock.
	if err := storageFlock(parent, syscall.LOCK_EX); err != nil {
		return nil, err
	}
	ns := filepath.Join(base, storageNamespace)
	if err := ensureStorageNamespace(base, ns); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(ns)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "instance-") {
			continue
		}
		if err := recoverStorage(filepath.Join(ns, entry.Name())); err != nil {
			return nil, err
		}
	}
	dir, err := os.MkdirTemp(ns, "instance-")
	if err != nil {
		return nil, err
	}
	// The namespace and its parent are private to the service. This cleanup
	// only applies to a directory created by this call, before publishing it.
	created := false
	defer func() {
		if !created {
			_ = os.RemoveAll(dir)
		}
	}()
	lock, err := openStorageDir(dir, true)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !created {
			_ = lock.Close()
		}
	}()
	if err := storageFlock(lock, syscall.LOCK_EX); err != nil {
		return nil, err
	}
	if err := setStorageMarker(lock, "instance"); err != nil {
		return nil, err
	}
	work := filepath.Join(dir, "sessions")
	if err := os.Mkdir(work, 0700); err != nil {
		return nil, err
	}
	created = true
	return &sessionStorage{path: work, lock: lock}, nil
}

func ensureStorageNamespace(base, ns string) error {
	if _, err := os.Lstat(ns); errors.Is(err, os.ErrNotExist) {
		// Publish the directory with its marker already complete. A process
		// killed during initialization can leave only an unused staging directory.
		stage, err := os.MkdirTemp(base, ".go-sandbox-init-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(stage)
		dir, err := openStorageDir(stage, true)
		if err != nil {
			return err
		}
		err = setStorageMarker(dir, "namespace")
		_ = dir.Close()
		if err != nil {
			return err
		}
		if err := os.Rename(stage, ns); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	dir, err := openStorageDir(ns, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	ok, err := validStorageMarker(dir, "namespace")
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("session storage namespace %q has no matching owner marker", ns)
	}
	return nil
}

func openStorageDir(path string, private bool) (*os.File, error) {
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := dir.Stat()
	if err == nil {
		stat := info.Sys().(*syscall.Stat_t)
		if int(stat.Uid) != os.Geteuid() || info.Mode().Perm()&0022 != 0 || private && info.Mode().Perm() != 0700 {
			err = fmt.Errorf("session storage directory %q has unsafe owner or permissions", path)
		}
	}
	if err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func storageFlock(f *os.File, flags int) error {
	for {
		err := syscall.Flock(int(f.Fd()), flags)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// Include the directory inode so copying an old marker into another directory
// does not make that directory eligible for deletion.
func storageIdentity(dir *os.File, kind string) (string, error) {
	info, err := dir.Stat()
	if err != nil {
		return "", err
	}
	stat := info.Sys().(*syscall.Stat_t)
	name := storageNamespace // The namespace is marked before it is renamed into place.
	if kind == "instance" {
		name = filepath.Base(dir.Name())
	}
	return fmt.Sprintf("go-sandbox storage v1 %s %s %d %d\n", kind, name, stat.Dev, stat.Ino), nil
}

func setStorageMarker(dir *os.File, kind string) error {
	want, err := storageIdentity(dir, kind)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(dir.Name(), storageMarker), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.WriteString(file, want)
	return errors.Join(err, file.Close())
}

func validStorageMarker(dir *os.File, kind string) (bool, error) {
	want, err := storageIdentity(dir, kind)
	if err != nil {
		return false, err
	}
	name := filepath.Join(dir.Name(), storageMarker)
	info, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	stat := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || stat.Nlink != 1 || int(stat.Uid) != os.Geteuid() || info.Size() != int64(len(want)) {
		return false, nil
	}
	file, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, err
	}
	defer file.Close()
	got, err := io.ReadAll(io.LimitReader(file, int64(len(want))+1))
	return string(got) == want, err
}

// Only unlocked and marked instance directories are reclaimed. Ignore lookalike
// files, links, directories with a foreign owner/mode, or missing markers.
func recoverStorage(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return nil
	}
	lock, err := openStorageDir(path, true)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := storageFlock(lock, syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
		return nil
	} else if err != nil {
		return err
	}
	ok, err := validStorageMarker(lock, "instance")
	if err != nil || !ok {
		return err
	}
	return removeStorageInstance(lock)
}

func removeStorageInstance(lock *os.File) error {
	dir := lock.Name()
	// A normal close can race a scan, but the scan only proceeds once this
	// handle is unlocked, by which point the name may already be gone.
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	original, err := lock.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, original) {
		return errors.New("session storage directory was replaced")
	}
	if err := removeManagedDir(filepath.Join(dir, "sessions")); err != nil {
		return err
	}
	// Keep unrelated files under a proven instance and retain its marker on
	// error so removal can be retried after the operator moves them.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != storageMarker {
			return fmt.Errorf("unexpected entry in session storage: %q", entry.Name())
		}
	}
	if err := os.Remove(filepath.Join(dir, storageMarker)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Remove(dir)
}

func (s *sessionStorage) close() error {
	if s.path == "" {
		return nil
	}
	if s.lock == nil {
		if err := removeManagedDir(s.path); err != nil {
			return err
		}
		s.path = ""
		return nil
	}
	if err := removeStorageInstance(s.lock); err != nil {
		return err
	}
	// os.File.Close consumes the handle even if it reports a delayed error.
	lock := s.lock
	s.path, s.lock = "", nil
	return lock.Close()
}
