package script

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/sweetpotato0/go-sandbox"
)

// PythonConfig 由调用方指定 Python 解释器及其可读取的依赖。
type PythonConfig struct {
	Program     string        // 解释器的绝对路径。留空时查找当前平台的系统 Python。
	ReadOnly    []string      // 解释器运行所需的额外只读路径，每项均为绝对路径。
	PackagesDir string        // 预装依赖的绝对目录，优先于内置库。
	Builtins    bool          // 向两种 Python 模式提供内置的 jmespath 和 tabulate。
	Index       *PackageIndex // 可选在线索引，安装阶段单独使用其网络策略。
	Wheelhouse  string        // 项目依赖的绝对目录，包含 wheel 文件和带哈希的 requirements.txt。
	PipLibrary  string        // 包含 pip 包的绝对目录。留空时使用解释器自带的 pip。
}

func pythonBaseProfile(config PythonConfig) (sandbox.Profile, error) {
	return pythonProfileFor(config, runtime.GOOS, []string{
		"/Applications/Xcode.app/Contents/Developer/Library/Frameworks/Python3.framework/Versions",
		"/Library/Developer/CommandLineTools/Library/Frameworks/Python3.framework/Versions",
	})
}

// 选择执行平台的解释器。Apple 工具链可以来自完整 Xcode 或命令行工具。
func pythonProfileFor(config PythonConfig, platform string, appleVersions []string) (sandbox.Profile, error) {
	p := sandbox.Profile{Program: config.Program}
	if p.Program == "" {
		switch platform {
		case "linux":
			p.Program = "/usr/bin/python3"
		case "darwin":
			var err error
			p, err = applePython(appleVersions)
			if err != nil {
				return sandbox.Profile{}, err
			}
		default:
			return sandbox.Profile{}, fmt.Errorf("无法在 %s 上自动查找 Python 解释器", platform)
		}
	}
	if !filepath.IsAbs(p.Program) {
		return sandbox.Profile{}, errors.New("PythonConfig.Program 需要绝对路径")
	}
	info, err := os.Stat(p.Program)
	if err != nil {
		return sandbox.Profile{}, fmt.Errorf("检查 Python 解释器：%w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return sandbox.Profile{}, fmt.Errorf("Python 解释器需要可执行文件：%s", p.Program)
	}
	for _, name := range config.ReadOnly {
		if !filepath.IsAbs(name) {
			return sandbox.Profile{}, fmt.Errorf("Python 只读授权需要绝对路径：%q", name)
		}
		resolved, err := filepath.EvalSymlinks(name)
		if err != nil {
			return sandbox.Profile{}, fmt.Errorf("检查 Python 只读授权：%w", err)
		}
		if resolved == "/" {
			return sandbox.Profile{}, errors.New("Python 只读授权不能覆盖文件系统根目录")
		}
		p.ReadOnly = append(p.ReadOnly, name)
	}
	// -I 忽略用户环境，-S 跳过 site 初始化，-B 禁止写入字节码缓存。
	p.Args = []string{"-I", "-S", "-B", sandbox.ScriptFile}
	return p, nil
}

// 仅在脚本使用部署方预装依赖时授权该目录。项目模式自行装入会话内的依赖。
func withPreinstalled(p sandbox.Profile, dir string, wheels ...string) (sandbox.Profile, error) {
	if dir != "" {
		if _, err := packageDirectory("PythonConfig.PackagesDir", dir); err != nil {
			return sandbox.Profile{}, err
		}
		p.ReadOnly = append(slices.Clip(p.ReadOnly), dir)
		wheels = append([]string{dir}, wheels...)
	}
	return scriptWithPackages(p, wheels...), nil
}

// 目录和脚本作为独立参数传入。先载入标准库，再追加依赖目录，
// 保持脚本作为 __main__ 运行，并向脚本传递普通文件执行时的参数。
func scriptWithPackages(p sandbox.Profile, packages ...string) sandbox.Profile {
	if len(packages) == 0 {
		return p
	}
	const launcher = `import os, runpy, sys
*packages, script = sys.argv[1:]
sys.path.extend(os.path.abspath(path) for path in packages)
sys.argv = [script]
runpy.run_path(script, run_name="__main__")
`
	p.Args = append([]string{"-I", "-S", "-B", "-c", launcher}, packages...)
	p.Args = append(p.Args, sandbox.ScriptFile)
	return p
}

// Apple 的 bin/python3 是启动器。直接调用 framework 中的解释器，
// 只需授权这个版本的动态库和标准库，避免开放整个开发工具目录。
func applePython(versionsDirs []string) (sandbox.Profile, error) {
	for _, versions := range versionsDirs {
		root, err := filepath.EvalSymlinks(filepath.Join(versions, "Current"))
		if err != nil {
			continue
		}
		dylib := filepath.Join(root, "Python3")
		stdlib := filepath.Join(root, "lib", "python"+filepath.Base(root))
		exe := filepath.Join(root, "Resources", "Python.app", "Contents", "MacOS", "Python")
		library, err := os.Stat(dylib)
		if err != nil || !library.Mode().IsRegular() {
			continue
		}
		dir, err := os.Stat(stdlib)
		if err != nil || !dir.IsDir() {
			continue
		}
		info, err := os.Stat(exe)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			continue
		}
		return sandbox.Profile{Program: exe, ReadOnly: []string{dylib, stdlib}}, nil
	}
	return sandbox.Profile{}, errors.New("未找到完整的 Apple Python framework，请设置 PythonConfig.Program 和 PythonConfig.ReadOnly")
}
