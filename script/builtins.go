package script

import (
	"embed"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"example.com/go-sandbox"
)

//go:embed builtinwheels/*.whl
var builtinWheels embed.FS

// 同一执行器的 Python 进程通过 zipimport 直接读取这些纯 Python wheel。
type pythonBuiltins struct {
	dir     string
	wheels  []string
	mu      sync.Mutex
	removed bool
}

func preparePythonBuiltins(source fs.FS) (*pythonBuiltins, error) {
	dir, err := os.MkdirTemp("", "go-sandbox-wheels-")
	if err != nil {
		return nil, err
	}
	b := &pythonBuiltins{dir: dir}
	if err := b.copyWheels(source); err != nil {
		return nil, errors.Join(err, b.close())
	}
	return b, nil
}

// 将构建时打包的 wheel 快照写入执行器专属目录。
func (b *pythonBuiltins) copyWheels(source fs.FS) error {
	entries, err := fs.ReadDir(source, "builtinwheels")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		data, err := fs.ReadFile(source, "builtinwheels/"+name)
		if err != nil {
			return err
		}
		path := filepath.Join(b.dir, name)
		if err := os.WriteFile(path, data, 0400); err != nil {
			return err
		}
		b.wheels = append(b.wheels, path)
	}
	return nil
}

func (b *pythonBuiltins) close() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.removed {
		return nil
	}
	if err := os.RemoveAll(b.dir); err != nil {
		return err
	}
	b.removed = true
	return nil
}

// 安装程序只读取锁文件、wheelhouse 和 pip。执行脚本时才加入内置库和部署方的依赖。
func pythonProfiles(config PythonConfig, profiles map[string]sandbox.Profile) (*pythonBuiltins, error, error) {
	base, err := pythonBaseProfile(config)
	if err != nil {
		return nil, err, err
	}
	var bundle *pythonBuiltins
	var wheels []string
	execution := base
	if config.Builtins {
		bundle, err = preparePythonBuiltins(builtinWheels)
		if err != nil {
			return nil, err, err
		}
		execution.ReadOnly = append(slices.Clip(execution.ReadOnly), bundle.dir)
		wheels = bundle.wheels
	}
	plain, pythonErr := withPreinstalled(execution, config.PackagesDir, wheels...)
	if pythonErr == nil {
		profiles["python"] = plain
	}
	if config.Wheelhouse == "" {
		return bundle, pythonErr, errors.New("python-project 需要配置 Python.Wheelhouse")
	}
	install, projectErr := installProfile(base, config.Wheelhouse, config.PipLibrary)
	if projectErr == nil {
		profiles["install-project"] = install
		profiles["python-project"] = scriptWithPackages(execution, append([]string{"deps"}, wheels...)...)
	}
	return bundle, pythonErr, projectErr
}
