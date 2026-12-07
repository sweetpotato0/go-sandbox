// 从标准输入读取脚本，将输出和退出状态交还调用者。
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sweetpotato0/go-sandbox"
	"github.com/sweetpotato0/go-sandbox/script"
)

const sourceLimit = 64 << 10

func networkFromEnvironment(value string) sandbox.NetworkPolicy {
	value = strings.TrimSpace(value)
	if value == "*" {
		return sandbox.NetworkPolicy{AllowAll: true}
	}
	var policy sandbox.NetworkPolicy
	if value != "" {
		for _, target := range strings.Split(value, ",") {
			policy.Allow = append(policy.Allow, strings.TrimSpace(target))
		}
	}
	return policy
}

func configFromEnvironment() (script.Config, error) {
	cfg := script.Config{Python: script.PythonConfig{
		Program:     os.Getenv("SANDBOX_PYTHON"),
		Builtins:    os.Getenv("SANDBOX_PYTHON_BUILTINS") == "1",
		ReadOnly:    filepath.SplitList(os.Getenv("SANDBOX_PYTHON_READONLY")),
		PackagesDir: os.Getenv("SANDBOX_PYTHON_PACKAGES"),
		Wheelhouse:  os.Getenv("SANDBOX_WHEELHOUSE"),
		PipLibrary:  os.Getenv("SANDBOX_PIP_LIBRARY"),
	}}
	if limit := os.Getenv("SANDBOX_MAX_DURATION"); limit != "" {
		value, err := time.ParseDuration(limit)
		if err != nil {
			return cfg, fmt.Errorf("SANDBOX_MAX_DURATION：%w", err)
		}
		cfg.MaxDuration = value
	}
	lock, index, allow := os.Getenv("SANDBOX_PIP_REQUIREMENTS"), os.Getenv("SANDBOX_PIP_INDEX_URL"), os.Getenv("SANDBOX_PIP_ALLOW")
	if lock != "" || index != "" || allow != "" {
		cfg.Python.Index = &script.PackageIndex{URL: index, RequirementsFile: lock, Network: networkFromEnvironment(allow), CAFile: os.Getenv("SANDBOX_PIP_CA")}
	}
	if allow := os.Getenv("SANDBOX_SCRIPT_ALLOW"); allow != "" {
		policy := networkFromEnvironment(allow)
		cfg.Network = map[string]sandbox.NetworkPolicy{"python": policy, "shell": policy}
		if cfg.Python.Index != nil || cfg.Python.Wheelhouse != "" {
			cfg.Network["python-project"] = policy
		}
	}
	return cfg, nil
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (code int, err error) {
	if len(args) != 1 || (args[0] != "shell" && args[0] != "python" && args[0] != "python-project") {
		return 2, errors.New("用法：runscript shell|python|python-project < 源文件")
	}
	data, err := readSource(ctx, stdin)
	if err != nil {
		return 1, err
	}
	cfg, err := configFromEnvironment()
	if err != nil {
		return 1, err
	}
	engine, err := script.New(cfg)
	if err != nil {
		return 1, err
	}
	defer func() {
		if closeErr := engine.Close(); closeErr != nil {
			code, err = 1, errors.Join(err, closeErr)
		}
	}()
	var trace io.Writer
	if os.Getenv("SANDBOX_TRACE") == "1" {
		trace = stderr
	}
	result, err := engine.RunWithTrace(ctx, args[0], data, sandbox.Streams{Stdout: stdout, Stderr: stderr}, trace)
	if err != nil {
		return 1, err
	}
	return report(result, stderr)
}

// 有些终端和管道无法中断已进入内核的读取。CLI 收到信号时直接退出，
// 读协程最多保留一个受限缓冲区，随此进程结束。
func readSource(ctx context.Context, stdin io.Reader) (string, error) {
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	var data []byte
	var readErr error
	done := make(chan struct{})
	go func() {
		data, readErr = io.ReadAll(io.LimitReader(stdin, sourceLimit+1))
		close(done)
	}()
	select {
	case <-ctx.Done():
		return "", context.Cause(ctx)
	case <-done:
	}
	if readErr != nil {
		return "", fmt.Errorf("读取脚本失败：%w", readErr)
	}
	if len(data) > sourceLimit {
		return "", fmt.Errorf("源码超过 64 KiB：%w", sandbox.ErrFileTooLarge)
	}
	return string(data), nil
}

func report(result sandbox.Result, stderr io.Writer) (int, error) {
	if result.Truncated {
		if _, err := fmt.Fprintln(stderr, "runscript：脚本输出已截断"); err != nil {
			return 1, err
		}
	}
	if result.ExitCode < 0 {
		if result.Signal != 0 {
			return 128 + result.Signal, nil
		}
		return 1, errors.New("脚本终止，未返回退出码")
	}
	return result.ExitCode, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code, err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(code)
}
