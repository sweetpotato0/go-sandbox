package main

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

func TestSharedExecutorAndFiles(t *testing.T) {
	e, err := script.New(script.Config{MaxSessions: 1, Python: script.PythonConfig{Builtins: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	occupied, err := e.NewSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := writeReport(t.Context(), e, strings.NewReader("[]"), io.Discard); !errors.Is(err, sandbox.ErrSessionCapacity) {
		t.Fatal(err)
	}
	if err := occupied.Close(); err != nil {
		t.Fatal(err)
	}
	broken := errors.New("读取订单失败")
	if err := writeReport(t.Context(), e, iotest.ErrReader(broken), io.Discard); !errors.Is(err, broken) {
		t.Fatal(err)
	}
	if err := writeReport(t.Context(), e, strings.NewReader("[]"), io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestReportRejectsUnavailableStorageAndInterpreter(t *testing.T) {
	e, err := script.New(script.Config{Python: script.PythonConfig{Program: "/absent/python"}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if err := writeReport(t.Context(), e, strings.NewReader("[]"), io.Discard); err == nil {
		t.Fatal("缺少解释器仍生成报表")
	}
	t.Setenv("TMPDIR", t.TempDir()+"/missing")
	if err := report(t.Context(), strings.NewReader("[]"), io.Discard); err == nil {
		t.Fatal("缺少临时目录仍生成报表")
	}
}
