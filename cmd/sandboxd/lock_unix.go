//go:build darwin || linux

package main

import (
	"fmt"
	"os"
	"syscall"
)

func lockState(path string) (func(), error) {
	if path == "" {
		return func() {}, nil
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock job snapshot: %w", err)
	}
	return func() { _ = f.Close() }, nil
}
