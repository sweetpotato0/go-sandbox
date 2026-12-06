package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"example.com/go-sandbox"
)

// wheel 和锁文件都由部署方准备。安装进程使用单独的无网络配置，
// 即使锁文件引用远程地址，也无法从沙箱访问网络。
func installProfile(python sandbox.Profile, wheelhouse string) (sandbox.Profile, error) {
	house, err := packageDirectory("SANDBOX_WHEELHOUSE", wheelhouse)
	if err != nil {
		return sandbox.Profile{}, err
	}
	lock := filepath.Join(house, "requirements.txt")
	if err := checkPackageFile(lock); err != nil {
		return sandbox.Profile{}, err
	}
	p := sandbox.Profile{
		Program:  python.Program,
		Args:     []string{"-I", "-m", "pip"},
		ReadOnly: append(slices.Clone(python.ReadOnly), house),
	}
	if runtime.GOOS == "darwin" {
		// pip 用 platform.mac_ver() 获取系统版本，以选择兼容的 wheel。
		p.ReadOnly = append(p.ReadOnly, "/System/Library/CoreServices/SystemVersion.plist")
	}
	if dir := os.Getenv("SANDBOX_PIP_LIBRARY"); dir != "" {
		library, err := packageDirectory("SANDBOX_PIP_LIBRARY", dir)
		if err != nil {
			return sandbox.Profile{}, err
		}
		if err := checkPackageFile(filepath.Join(library, "pip", "__main__.py")); err != nil {
			return sandbox.Profile{}, err
		}
		const launcher = `import runpy, sys
sys.path.append(sys.argv.pop(1))
runpy.run_module("pip", run_name="__main__", alter_sys=True)
`
		p.Args = []string{"-I", "-S", "-B", "-c", launcher, library}
		p.ReadOnly = append(p.ReadOnly, library)
	}
	p.Args = append(p.Args, "--isolated", "--disable-pip-version-check", "install",
		"--no-index", "--no-cache-dir", "--only-binary=:all:", "--require-hashes", "--no-compile",
		"--find-links", house, "--target", "deps", "-r", lock)
	return p, nil
}

func packageDirectory(setting, name string) (string, error) {
	if !filepath.IsAbs(name) {
		return "", fmt.Errorf("%s 需要绝对目录", setting)
	}
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", fmt.Errorf("检查 %s：%w", setting, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("检查 %s：%w", setting, err)
	}
	if !info.IsDir() || resolved == "/" {
		return "", fmt.Errorf("%s 应指向文件系统根目录下的现有目录", setting)
	}
	return resolved, nil
}

func checkPackageFile(name string) error {
	info, err := os.Lstat(name)
	if err != nil {
		return fmt.Errorf("检查依赖文件：%w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("依赖文件应为普通文件：%s", name)
	}
	return nil
}

// 安装输出和脚本输出各自使用一次 Runner 的输出预算。安装日志仅在安装失败时返回。
func runWithPackages(ctx context.Context, m *sandbox.Manager, code string, streams sandbox.Streams) (result sandbox.Result, err error) {
	result.ExitCode = -1
	session, err := m.Create(ctx)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, session.Close()) }()
	if _, err := session.WriteFile(ctx, sandbox.ScriptFile, strings.NewReader(code)); err != nil {
		return result, err
	}
	var diag bytes.Buffer
	installed, err := session.Run(ctx, "install-project", nil, sandbox.Streams{Stderr: &diag})
	if err != nil {
		return result, fmt.Errorf("运行项目依赖安装：%w", err)
	}
	if installed.ExitCode != 0 {
		detail := fmt.Sprintf("项目依赖安装失败（pip 退出码 %d）", installed.ExitCode)
		if msg := strings.TrimSpace(diag.String()); msg != "" {
			detail += "\n" + msg
		}
		if installed.Truncated {
			detail += "\n安装输出已截断"
		}
		return result, errors.New(detail)
	}
	return session.Run(ctx, "python-project", nil, streams)
}
