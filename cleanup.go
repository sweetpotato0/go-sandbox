package sandbox

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// removeManagedDir is only called for a directory allocated by this library.
// Build tools may leave read-only module caches beneath it. After workers
// stop, restore owner access to their directories before retrying removal.
func removeManagedDir(dir string) error {
	err := os.RemoveAll(dir)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	parent, err := os.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer parent.Close()
	name := filepath.Base(dir)
	if err := unlockTree(parent, name); err != nil {
		return err
	}
	return parent.RemoveAll(name)
}

func unlockTree(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}
	if info.Mode().Perm()&0700 != 0700 {
		// A trailing slash requires the target to be a directory. Root confines
		// all lookups; symlinks encountered in directory listings are skipped.
		if err := root.Chmod(name+"/", info.Mode().Perm()|0700); err != nil {
			return err
		}
	}
	d, err := root.Open(name)
	if err != nil {
		return err
	}
	defer d.Close()
	for {
		entries, err := d.ReadDir(64)
		for _, entry := range entries {
			if entry.IsDir() {
				if e := unlockTree(root, filepath.Join(name, entry.Name())); e != nil {
					return e
				}
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
