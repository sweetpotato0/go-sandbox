package script

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/sweetpotato0/go-sandbox"
)

// wheel 和锁文件都由部署方准备。安装进程使用单独的无网络配置，
// 即使锁文件引用远程地址，也无法从沙箱访问网络。
func installProfile(python sandbox.Profile, wheelhouse, pipLibrary string) (sandbox.Profile, error) {
	house, err := packageDirectory("PythonConfig.Wheelhouse", wheelhouse)
	if err != nil {
		return sandbox.Profile{}, err
	}
	lock := filepath.Join(house, "requirements.txt")
	if err := checkPackageFile(lock); err != nil {
		return sandbox.Profile{}, err
	}
	p, err := pipProfile(python, pipLibrary, []string{house})
	if err != nil {
		return sandbox.Profile{}, err
	}
	p.Args = append(p.Args, "--no-index", "--no-cache-dir", "--only-binary=:all:", "--require-hashes", "--no-compile", "--find-links", house, "--target", "deps", "-r", lock)
	return p, nil
}

// PackageIndex 指定由业务服务选择的在线包索引与安装时的出口。URL 留空使用 PyPI。
type PackageIndex struct {
	URL              string
	RequirementsFile string                // 部署方维护的 requirements 文件的绝对路径。
	Network          sandbox.NetworkPolicy // 索引和 wheel 所在站点都需要授权。
	CAFile           string                // 内部源使用的 PEM 根证书文件。留空使用运行时证书。
	RequireHashes    bool                  // 强制 pip 对全部依赖执行哈希检查。
}

func projectInstallProfile(python sandbox.Profile, config PythonConfig) (sandbox.Profile, error) {
	if config.Index == nil {
		if config.Wheelhouse == "" {
			return sandbox.Profile{}, errors.New("python-project 需要配置 Python.Wheelhouse 或 Python.Index")
		}
		return installProfile(python, config.Wheelhouse, config.PipLibrary)
	}
	if config.Wheelhouse != "" {
		return sandbox.Profile{}, errors.New("请选择 Python.Index 或 Python.Wheelhouse 作为项目依赖来源")
	}
	i := config.Index
	address := i.URL
	if address == "" {
		address = "https://pypi.org/simple"
	}
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.HasSuffix(u.Host, ":") {
		return sandbox.Profile{}, errors.New("Python.Index.URL 需要无用户信息、查询或片段的 HTTPS 索引地址")
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	permitted, err := i.Network.Permits(net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return sandbox.Profile{}, fmt.Errorf("Python.Index.Network：%w", err)
	}
	if !permitted {
		return sandbox.Profile{}, errors.New("Python.Index.Network 未授权此包索引")
	}
	lock, err := deploymentFile("Python.Index.RequirementsFile", i.RequirementsFile)
	if err != nil {
		return sandbox.Profile{}, err
	}
	read := []string{lock}
	cert := ""
	if i.CAFile != "" {
		cert, err = deploymentFile("Python.Index.CAFile", i.CAFile)
		if err != nil {
			return sandbox.Profile{}, err
		}
		read = append(read, cert)
	}
	p, err := pipProfile(python, config.PipLibrary, read)
	if err != nil {
		return sandbox.Profile{}, err
	}
	p.Network = i.Network
	p.Args = append(p.Args, "--index-url", address, "--no-cache-dir", "--only-binary=:all:", "--no-compile", "--retries", "0", "--target", "deps", "-r", lock)
	if cert != "" {
		p.Args = append(p.Args, "--cert", cert)
	}
	if i.RequireHashes {
		p.Args = append(p.Args, "--require-hashes")
	}
	return p, nil
}

func deploymentFile(setting, name string) (string, error) {
	if !filepath.IsAbs(name) {
		return "", fmt.Errorf("%s 需要绝对文件路径", setting)
	}
	if err := checkPackageFile(name); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(name)
}

func pipProfile(python sandbox.Profile, pipLibrary string, grants []string) (sandbox.Profile, error) {
	p := sandbox.Profile{
		Program:  python.Program,
		Args:     []string{"-I"},
		ReadOnly: append(slices.Clone(python.ReadOnly), grants...),
	}
	if runtime.GOOS == "darwin" {
		// pip 用 platform.mac_ver() 获取系统版本，以选择兼容的 wheel。
		p.ReadOnly = append(p.ReadOnly, "/System/Library/CoreServices/SystemVersion.plist")
	}
	// 在持有会话操作锁时独占创建目标；pip 对已有 target 会跳过同名包。
	const launcher = `import os, runpy, sys
os.environ["PIP_CONFIG_FILE"] = os.devnull
if "--index-url" in sys.argv:
    # requests 优先级高于 pip 的会话级 verify。统一使用部署者选定的 CA。
    if "--cert" in sys.argv:
        os.environ["REQUESTS_CA_BUNDLE"] = sys.argv[sys.argv.index("--cert") + 1]
    elif os.environ.get("SSL_CERT_FILE"):
        sys.argv.extend(["--cert", os.environ["SSL_CERT_FILE"]])
        os.environ["REQUESTS_CA_BUNDLE"] = os.environ["SSL_CERT_FILE"]
try:
    os.mkdir("deps")
except FileExistsError:
    sys.exit("python-project requires an unused deps directory")
library = sys.argv.pop(1)
if library:
    sys.path.append(library)
runpy.run_module("pip", run_name="__main__", alter_sys=True)
`
	var library string
	var err error
	if pipLibrary != "" {
		library, err = packageDirectory("PythonConfig.PipLibrary", pipLibrary)
		if err != nil {
			return sandbox.Profile{}, err
		}
		if err := checkPackageFile(filepath.Join(library, "pip", "__main__.py")); err != nil {
			return sandbox.Profile{}, err
		}
		p.Args = append(p.Args, "-S")
		p.ReadOnly = append(p.ReadOnly, library)
	}
	p.Args = append(p.Args, "-u", "-B", "-c", launcher, library)
	p.Args = append(p.Args, "--isolated", "--disable-pip-version-check", "install")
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

// 两路 pip 输出由 Runner 串行写入，共用安装命令的额度。保留 stderr 供错误诊断。
func installProject(ctx context.Context, session *sandbox.Session, trace io.Writer) (time.Duration, error) {
	var diag bytes.Buffer
	streams := sandbox.Streams{Stdout: trace, Stderr: &diag}
	if trace != nil {
		streams.Stderr = io.MultiWriter(&diag, trace)
	}
	installed, err := session.Run(ctx, "install-project", nil, streams)
	if err == nil && installed.ExitCode != 0 {
		err = fmt.Errorf("pip 退出码 %d", installed.ExitCode)
	}
	if installed.Truncated {
		_, writeErr := io.WriteString(streams.Stderr, "\n安装输出已截断\n")
		err = errors.Join(err, writeErr)
	}
	if err == nil {
		return installed.QueueDuration, nil
	}
	if diagnostic := strings.TrimSpace(diag.String()); diagnostic != "" {
		err = fmt.Errorf("%w\n%s", err, diagnostic)
	}
	return installed.QueueDuration, fmt.Errorf("项目依赖安装失败：%w", err)
}
