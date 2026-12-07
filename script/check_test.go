package script_test

import (
	"context"
	"errors"
	"net"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

func TestCheckRunsOnlyConfiguredProbe(t *testing.T) {
	requireBackend(t)
	if runtime.GOOS == "linux" {
		if _, err := exec.LookPath("sandbox-net"); err != nil {
			t.Skip("联网就绪测试需要 sandbox-net")
		}
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	e := sessionExecutor(t, script.Config{Network: map[string]sandbox.NetworkPolicy{"python": {Allow: []string{l.Addr().String()}}}})
	for _, profile := range []string{"python", "shell"} {
		if err := e.Check(t.Context(), profile); err != nil {
			t.Fatal(profile, err)
		}
	}
	if err := l.(*net.TCPListener).SetDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if conn, err := l.Accept(); err == nil {
		conn.Close()
		t.Fatal("探针主动连接了业务目标")
	}
	if err := e.Check(t.Context(), "unknown"); err == nil {
		t.Fatal("接受了未知配置")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := e.Check(ctx, "shell"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestCheckConfirmsInterpreterOutput(t *testing.T) {
	e := sessionExecutor(t, script.Config{Python: script.PythonConfig{Program: "/bin/true"}})
	if err := e.Check(t.Context(), "python"); err == nil {
		t.Fatal("没有执行源码的程序标记为就绪")
	}
}

func TestCheckInstallsProject(t *testing.T) {
	e, _ := projectExecutor(t, script.Config{})
	if err := e.Check(t.Context(), "python-project"); err != nil {
		t.Fatal(err)
	}
}
