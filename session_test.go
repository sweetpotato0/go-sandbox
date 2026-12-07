package sandbox

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func managerFixture(t *testing.T, opts ManagerOptions, run backend) (*Manager, *Runner) {
	t.Helper()
	if run == nil {
		run = func(context.Context, invocation, io.Writer, io.Writer) (int, error) { return 0, nil }
	}
	r := testRunner(t, testConfig(), run)
	m, err := NewManager(r, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Close(); err != nil {
			t.Error(err)
		}
	})
	return m, r
}
func TestSessionCapacityAndCleanup(t *testing.T) {
	base := t.TempDir()
	m, r := managerFixture(t, ManagerOptions{BaseDir: base, MaxSessions: 1}, nil)
	a, err := m.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if a.ID() == "" || !a.ExpiresAt().After(time.Now()) {
		t.Fatal("invalid metadata")
	}
	if got, err := m.Lookup(a.ID()); err != nil || got != a {
		t.Fatal(err)
	}
	if _, err := m.Create(t.Context()); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	work := a.WorkspacePath()
	if !filepath.IsAbs(work) || filepath.Base(work) != a.ID() {
		t.Fatalf("工作区路径 %q 与会话 %s 不一致", work, a.ID())
	}
	if info, err := os.Stat(work); err != nil || info.Mode().Perm() != 0700 {
		t.Fatal(info, err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(work); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := m.Lookup(a.ID()); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := m.Create(t.Context())
	if err != nil || b.ID() == a.ID() {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Run(t.Context(), "task", nil, Streams{}); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if _, err := m.Create(t.Context()); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if _, err := m.Lookup(b.ID()); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	// The caller still owns its runner after the manager closes.
	if _, err := r.Run(t.Context(), Request{Workspace: base, Profile: "task"}, Streams{}); err != nil {
		t.Fatal(err)
	}
}
func TestSessionExpirationCancelsWork(t *testing.T) {
	started := make(chan struct{})
	m, _ := managerFixture(t, ManagerOptions{MaxLifetime: 200 * time.Millisecond}, func(ctx context.Context, _ invocation, _, _ io.Writer) (int, error) {
		close(started)
		<-ctx.Done()
		return -1, ctx.Err()
	})
	s, err := m.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := s.Run(t.Context(), "task", nil, Streams{}); done <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("task did not start")
	}
	if _, err := s.Run(t.Context(), "task", nil, Streams{}); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expiry failed to interrupt task")
	}
	deadline := time.Now().Add(time.Second)
	for {
		_, err := os.Stat(s.path)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expired workspace still present", err)
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := m.Lookup(s.ID()); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}
func TestManagerRaces(t *testing.T) {
	m, _ := managerFixture(t, ManagerOptions{}, nil)
	var group sync.WaitGroup
	for i := 0; i < 20; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			s, err := m.Create(t.Context())
			if err != nil {
				if !errors.Is(err, ErrBusy) && !errors.Is(err, ErrClosed) {
					t.Error(err)
				}
				return
			}
			_, _ = m.Lookup(s.ID())
			_, _ = s.Run(t.Context(), "task", nil, Streams{})
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		}()
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	group.Wait()
}
func TestManagerInvalidOptions(t *testing.T) {
	r := testRunner(t, testConfig(), func(context.Context, invocation, io.Writer, io.Writer) (int, error) { return 0, nil })
	for _, o := range []ManagerOptions{{MaxSessions: -1}, {MaxLifetime: -1}, {MaxFileBytes: -1}, {BaseDir: "."}, {BaseDir: filepath.Join(t.TempDir(), "missing")}} {
		if m, err := NewManager(r, o); err == nil {
			m.Close()
			t.Fatal(o)
		}
	}
	if m, err := NewManager(nil, ManagerOptions{}); err == nil {
		m.Close()
		t.Fatal("nil runner accepted")
	}
	m, err := NewManager(r, ManagerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := m.Create(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestReadOnlyWorkspaceAndScratchCanBeRemoved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission regression requires an unprivileged service account")
	}
	base := t.TempDir()
	outside := t.TempDir()
	userFile := filepath.Join(outside, "protected")
	if err := os.WriteFile(userFile, []byte("kept"), 0400); err != nil {
		t.Fatal(err)
	}
	m, _ := managerFixture(t, ManagerOptions{BaseDir: base}, func(ctx context.Context, j invocation, _, _ io.Writer) (int, error) {
		for _, tree := range []string{j.Workspace, j.Scratch} {
			dir := filepath.Join(tree, "cache", "child")
			if err := os.MkdirAll(dir, 0700); err != nil {
				return -1, err
			}
			if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
				return -1, err
			}
			if err := os.WriteFile(filepath.Join(dir, "cached"), []byte("abc"), 0400); err != nil {
				return -1, err
			}
			if err := os.Chmod(filepath.Dir(dir), 0000); err != nil {
				return -1, err
			}
		}
		return 0, nil
	})
	s, err := m.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(t.Context(), "task", nil, Streams{}); err != nil {
		t.Error(err)
	}
	if err := s.Close(); err != nil {
		t.Error(err)
		_ = os.Chmod(filepath.Join(s.path, "cache"), 0700)
	}
	st, err := os.Stat(userFile)
	if err != nil || st.Mode().Perm() != 0400 {
		t.Fatal(st, err)
	}
}

func TestSessionHandleLifetime(t *testing.T) {
	m, r := managerFixture(t, ManagerOptions{}, nil)
	s, err := m.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
		t.Fatal("new session already closed")
	default:
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = s.Run(ctx, "task", nil, Streams{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err = s.Run(t.Context(), "unknown", nil, Streams{}); err == nil {
		t.Fatal("unknown profile accepted")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("Close did not signal Done")
	}
	r.Close()
	if got, err := NewManager(r, ManagerOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatal(got, err)
	}
	if _, err = m.Create(t.Context()); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestRemovedWorkspaceAndMissingStorage(t *testing.T) {
	m, _ := managerFixture(t, ManagerOptions{}, nil)
	s, err := m.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// A deployment can lose its scratch mount while the service is running.
	if err := os.Remove(s.path); err != nil {
		t.Fatal(err)
	}
	if _, err = s.WriteFile(t.Context(), "a", strings.NewReader("data")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err = s.ReadFile(t.Context(), "a", io.Discard); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(m.storage.path); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestRegularFilesAndMissingDirsDuringCleanup(t *testing.T) {
	parent := t.TempDir()
	root, err := os.OpenRoot(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err = unlockTree(root, "missing"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(parent, "file"), nil, 0400); err != nil {
		t.Fatal(err)
	}
	if err = unlockTree(root, "file"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(parent, "file")); err != nil || info.Mode().Perm() != 0400 {
		t.Fatal(info, err)
	}
}
