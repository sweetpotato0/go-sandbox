package sandbox

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestExpiredSessionRecoversAfterTransientFilesystemFailure(t *testing.T) {
	r, err := newRunner(Config{Profiles: map[string]Profile{"noop": {Program: "/bin/echo"}}}, func(context.Context, invocation, io.Writer, io.Writer) (int, error) { return 0, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	m, err := NewManager(r, ManagerOptions{MaxSessions: 1, MaxLifetime: 40 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	session, err := m.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// A temporary parent failure reproduces ENOTDIR/ELOOP even for UID zero.
	real := m.storage.path
	if err := os.Rename(real, real+"-saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(real), real); err != nil {
		t.Fatal(err)
	}
	broken := true
	restore := func() {
		if broken {
			if err := os.Remove(real); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(real+"-saved", real); err != nil {
				t.Fatal(err)
			}
			broken = false
		}
	}
	defer restore()
	<-session.Done()
	deadline := time.Now().Add(time.Second)
	for len(m.PendingCleanup()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	fault := m.PendingCleanup()[session.ID()]
	if fault.Attempts != 1 || fault.Err == nil {
		t.Fatalf("lost cleanup failure: %+v", fault)
	}
	if _, err := m.Create(t.Context()); !errors.Is(err, ErrSessionCapacity) {
		t.Fatal(err)
	}
	restore()
	deadline = time.Now().Add(3 * time.Second)
	for len(m.PendingCleanup()) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond * 10)
	}
	if next, err := m.Create(t.Context()); err != nil || next.ID() == session.ID() {
		t.Fatalf("capacity not recovered: %v", err)
	}
}

func TestCleanupRetryBudgetAndManualRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, err := newRunner(Config{Profiles: map[string]Profile{"noop": {Program: "/bin/echo"}}}, func(context.Context, invocation, io.Writer, io.Writer) (int, error) { return 0, nil })
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		m, err := NewManager(r, ManagerOptions{MaxLifetime: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer m.Close()
		s, err := m.Create(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := m.RetryCleanup(s.ID()); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		real := m.storage.path
		if err := os.Rename(real, real+"-saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Base(real), real); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		fault := m.PendingCleanup()[s.ID()]
		if fault.Err == nil || fault.Attempts != 4 {
			t.Fatal(fault)
		}
		if m.RetryCleanup(s.ID()) == nil {
			t.Fatal("manual attempt hid continuing storage error")
		}
		if err := os.Remove(real); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(real+"-saved", real); err != nil {
			t.Fatal(err)
		}
		if err := m.RetryCleanup(s.ID()); err != nil {
			t.Fatal(err)
		}
		if len(m.PendingCleanup()) != 0 {
			t.Fatal(m.PendingCleanup())
		}
	})
}
