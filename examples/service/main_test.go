package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/sweetpotato0/go-sandbox"
)

func TestCopyWorkflow(t *testing.T) {
	var out bytes.Buffer
	cfg := copyConfig()
	if err := copyWorkflow(t.Context(), cfg, strings.NewReader("你好\n"), &out); err != nil || out.String() != "你好\n" {
		t.Fatal(&out, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := copyWorkflow(ctx, cfg, nil, &out); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	broken := errors.New("input truncated")
	if err := copyWorkflow(t.Context(), cfg, iotest.ErrReader(broken), &out); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	cfg.Profiles["prepare"] = sandbox.Profile{Program: "/bin/sh", Args: []string{"-c", "exit 9"}}
	if err := copyWorkflow(t.Context(), cfg, strings.NewReader(""), io.Discard); err == nil || !strings.Contains(err.Error(), "9") {
		t.Fatal(err)
	}
	delete(cfg.Profiles, "prepare")
	if err := copyWorkflow(t.Context(), cfg, strings.NewReader(""), io.Discard); err == nil || !strings.Contains(err.Error(), "prepare") {
		t.Fatal(err)
	}
	if err := copyWorkflow(t.Context(), sandbox.Config{}, nil, nil); err == nil {
		t.Fatal("接受了无效配置")
	}
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	if err := copyWorkflow(t.Context(), copyConfig(), nil, nil); err == nil {
		t.Fatal("接受了不存在的临时目录")
	}
}
