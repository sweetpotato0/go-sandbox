package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fileSession(t *testing.T, maxBytes int64) *Session {
	t.Helper()
	m, _ := managerFixture(t, ManagerOptions{MaxFileBytes: maxBytes}, nil)
	s, err := m.Create(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestSessionTransfers(t *testing.T) {
	s := fileSession(t, 8)
	ctx := context.Background()
	for _, data := range []string{"12345678", "", "second"} {
		got, err := s.WriteFile(ctx, "nested/with spaces/f", strings.NewReader(data))
		if err != nil || got != int64(len(data)) {
			t.Fatalf("write %d: %v", got, err)
		}
		var out bytes.Buffer
		got, err = s.ReadFile(ctx, "nested/with spaces/f", &out)
		if err != nil || got != int64(len(data)) || out.String() != data {
			t.Fatalf("read %q %d: %v", out.String(), got, err)
		}
	}
	if _, err := s.ReadFile(ctx, "missing/file", io.Discard); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
	for _, name := range []string{"", ".", "..", "/absolute", "bad/../path", "bad/./path", "bad//path", "bad/", "a\\b", "x\x00y"} {
		if _, err := s.WriteFile(ctx, name, strings.NewReader("")); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("write %q: %v", name, err)
		}
		if _, err := s.ReadFile(ctx, name, io.Discard); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("read %q: %v", name, err)
		}
	}
}

type fileReadFunc func([]byte) (int, error)

func (f fileReadFunc) Read(p []byte) (int, error) { return f(p) }

type fileWriteFunc func([]byte) (int, error)

func (f fileWriteFunc) Write(p []byte) (int, error) { return f(p) }

func TestFailedUploadPreservesDestination(t *testing.T) {
	s := fileSession(t, 4)
	ctx := context.Background()
	if _, err := s.WriteFile(ctx, "f", strings.NewReader("okay")); err != nil {
		t.Fatal(err)
	}
	errInput := errors.New("source failed")
	for _, tc := range []struct {
		name  string
		input io.Reader
		want  error
	}{
		{"excess", strings.NewReader("12345"), ErrFileTooLarge},
		{"source", fileReadFunc(func(p []byte) (int, error) { return copy(p, "bad"), errInput }), errInput},
		{"no progress", fileReadFunc(func([]byte) (int, error) { return 0, nil }), io.ErrNoProgress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if n, err := s.WriteFile(ctx, "f", tc.input); n != 0 || !errors.Is(err, tc.want) {
				t.Fatalf("%d, %v", n, err)
			}
		})
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader := fileReadFunc(func(p []byte) (int, error) { cancel(); return copy(p, "new"), io.EOF })
	if n, err := s.WriteFile(cancelCtx, "f", reader); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write %d, %v", n, err)
	}
	if b, err := os.ReadFile(filepath.Join(s.path, "f")); err != nil || string(b) != "okay" {
		t.Fatalf("%q, %v", b, err)
	}
	if names, err := os.ReadDir(s.path); err != nil || len(names) != 1 {
		t.Fatalf("temporary files remain: %v, %v", names, err)
	}
}

func TestDownloadBoundsAndWriterErrors(t *testing.T) {
	s := fileSession(t, 3)
	ctx := context.Background()
	f := filepath.Join(s.path, "data")
	if err := os.WriteFile(f, []byte("four"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if n, err := s.ReadFile(ctx, "data", &out); n != 0 || out.Len() != 0 || !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("oversize download %d, %q, %v", n, out.String(), err)
	}
	if err := os.WriteFile(f, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ReadFile(ctx, "data", fileWriteFunc(func([]byte) (int, error) { return 2, nil })); n != 2 || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write %d %v", n, err)
	}
	want := errors.New("write failed")
	if n, err := s.ReadFile(ctx, "data", fileWriteFunc(func([]byte) (int, error) { return 1, want })); n != 1 || !errors.Is(err, want) {
		t.Fatalf("writer failure %d %v", n, err)
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if n, err := s.ReadFile(cctx, "data", fileWriteFunc(func(p []byte) (int, error) { cancel(); return len(p), nil })); n != 3 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled download %d %v", n, err)
	}
}

func TestTransferBlocksLinksAndNonregularFiles(t *testing.T) {
	s := fileSession(t, 32)
	ctx := context.Background()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"parent": outside, "final": secret, "inside": "real"} {
		if err := os.Symlink(target, filepath.Join(s.path, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(secret, filepath.Join(s.path, "hard")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.path, "real"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"parent/secret", "final", "inside/file", "hard", "real"} {
		var dst bytes.Buffer
		if n, err := s.ReadFile(ctx, name, &dst); n != 0 || dst.Len() != 0 || !errors.Is(err, ErrInvalidPath) {
			t.Errorf("read %s: %d %q %v", name, n, dst.String(), err)
		}
		if n, err := s.WriteFile(ctx, name, strings.NewReader("bad")); n != 0 || !errors.Is(err, ErrInvalidPath) {
			t.Errorf("write %s: %d %v", name, n, err)
		}
	}
	if b, err := os.ReadFile(secret); err != nil || string(b) != "private" {
		t.Fatalf("outside changed: %q %v", b, err)
	}
}

func TestFileTransferInvalidOrClosedSession(t *testing.T) {
	s := fileSession(t, 8)
	ctx := context.Background()
	if _, err := s.ReadFile(ctx, "f", nil); err == nil {
		t.Fatal("accepted missing destination")
	}
	if _, err := s.WriteFile(ctx, "f", nil); err == nil {
		t.Fatal("accepted missing source")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadFile(ctx, "f", io.Discard); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if _, err := s.WriteFile(ctx, "f", strings.NewReader("")); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

type invalidTransferCount struct{ count int }

func (x invalidTransferCount) Read([]byte) (int, error)  { return x.count, nil }
func (x invalidTransferCount) Write([]byte) (int, error) { return x.count, nil }

func TestTransferRejectsBrokenStreamContracts(t *testing.T) {
	for _, n := range []int{-1, 1024} {
		if _, err := transferFile(t.Context(), io.Discard, invalidTransferCount{n}, 8); err == nil {
			t.Fatalf("invalid reader count %d accepted", n)
		}
		if _, err := transferFile(t.Context(), invalidTransferCount{n}, strings.NewReader("x"), 8); !errors.Is(err, io.ErrShortWrite) {
			t.Fatal(err)
		}
	}
}

func TestUploadFailureWhenDestinationChanges(t *testing.T) {
	s := fileSession(t, 8)
	input, send := io.Pipe()
	defer send.Close()
	done := make(chan error, 1)
	go func() { _, err := s.WriteFile(t.Context(), "target", input); done <- err }()
	if _, err := io.WriteString(send, "ok"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.path, "target"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := send.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("upload replaced a directory")
	}
	files, err := os.ReadDir(s.path)
	if err != nil || len(files) != 1 || !files[0].IsDir() {
		t.Fatal(files, err)
	}
}

func TestCanceledFilePublishAndNestedTraversal(t *testing.T) {
	work := t.TempDir()
	root, err := os.OpenRoot(work)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.WriteFile("temp", []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile("output", []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := commitUpload(ctx, root, "temp", "output"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	data, err := root.ReadFile("output")
	if err != nil || string(data) != "old" {
		t.Fatal(string(data), err)
	}
	if _, err := sessionFileRoot(ctx, work, "dir/sub/file", true); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestTransferRefusesChangedFileIdentity(t *testing.T) {
	work := t.TempDir()
	first, err := os.CreateTemp(work, "first")
	if err != nil {
		t.Fatal(err)
	}
	expected, err := first.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := os.CreateTemp(work, "next")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	n, err := copySessionFile(t.Context(), io.Discard, next, expected, 20)
	if n != 0 || !errors.Is(err, ErrInvalidPath) {
		t.Fatal(n, err)
	}
	if _, err := copySessionFile(t.Context(), io.Discard, first, expected, 20); !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}
}
