//go:build darwin || linux

package sandbox

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestFIFOTransferRefused(t *testing.T) {
	s := fileSession(t, 10)
	if err := syscall.Mkfifo(filepath.Join(s.path, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadFile(context.Background(), "pipe", io.Discard); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("read FIFO: %v", err)
	}
	if _, err := s.WriteFile(context.Background(), "pipe", strings.NewReader("test")); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("write FIFO: %v", err)
	}
}
