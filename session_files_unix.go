//go:build darwin || linux

package sandbox

import (
	"io/fs"
	"syscall"
)

const nonblockingOpen = syscall.O_NONBLOCK

func singleRegularFile(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && stat.Nlink == 1
}
