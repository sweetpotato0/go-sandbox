//go:build !darwin && !linux

package sandbox

import "io/fs"

const nonblockingOpen = 0

// Runner construction refuses unsupported operating systems.
func singleRegularFile(fs.FileInfo) bool { return false }
