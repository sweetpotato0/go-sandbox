# 执行 Python 或 Shell 源码

`runscript` 的第一个参数选择执行方式，标准输入提供原始脚本。命令将脚本的标准输出和标准错误分别写到对应的输出流，并返回解释器退出码。示例依赖共享的 Go 子包 `example.com/go-sandbox/script`。[命令行入口](main.go) · [Python 运行配置](../../../script/python.go)

## 运行脚本

在仓库根目录执行以下命令。Linux 需要可用的 nsjail。Python 示例使用 Python 3，Shell 示例使用 `/bin/sh` 的 POSIX 语法。

```sh
cd examples/service
demo_bin="$(mktemp -d)/runscript"
go build -o "$demo_bin" ./runscript

"$demo_bin" python <<'PYTHON'
values = [2, 3, 5]
print(sum(values))
PYTHON

"$demo_bin" shell <<'SHELL'
printf 'hello\n'
printf 'diagnostic\n' >&2
exit 7
SHELL
echo "$?"
```

Python 示例输出 `10`。Shell 示例向标准输出写入 `hello`，向标准错误写入 `diagnostic`，退出码为 `7`。已有脚本文件可以用 `"$demo_bin" python < task.py` 或 `"$demo_bin" shell < task.sh` 执行。

在业务服务中，把解释器和依赖目录传给 `script.New`。下例以 `packagesDir` 指向预装依赖目录，以 `wheelhouse` 指向带锁文件的 wheel 目录。这两项按需填写。每次调用只需选定模式并传入源码。

```go
e, err := script.New(script.Config{
    Python: script.PythonConfig{
        PackagesDir: packagesDir,
        Wheelhouse:  wheelhouse,
    },
})
if err != nil {
    return err
}
defer e.Close()

result, err := e.Run(ctx, "python-project", source, sandbox.Streams{
    Stdout: stdout,
    Stderr: stderr,
})
```

库通过 `error` 返回启动、依赖安装、取消和超时错误。执行完成后，使用 `result.ExitCode` 判断脚本是否成功，使用 `result.Truncated` 检查输出是否完整。服务关闭时应检查 `e.Close()` 返回的错误。每次运行会创建独立工作区，并在结束时回收。若需取回生成的文件，可用 `Manager.Create` 创建会话，在 `Session.Run` 后用 `Session.ReadFile` 读取，再调用 `Session.Close`。[会话与文件接口](../../../README.md#托管一个完整的沙箱会话)

## 准备 Python 依赖

以下两种部署方式均以纯 Python 包 `packaging==24.2` 为例。先在可联网的构建环境下载 wheel。锁文件固定发行版本和 wheel 的 SHA-256。若依赖还引用其他包，也要锁定它们的版本和哈希，并备齐与目标 Python、操作系统和架构兼容的 wheel。

```sh
export SANDBOX_WHEELHOUSE="$(mktemp -d)"
chmod 755 "$SANDBOX_WHEELHOUSE"
cat > "$SANDBOX_WHEELHOUSE/requirements.txt" <<'LOCK'
packaging==24.2 --hash=sha256:09abb1bccd265c01f4a3aa3f7a7db064b36514d2cba19a2f694fe6150451a759
LOCK
python3 -m pip download --only-binary=:all: --require-hashes \
  -r "$SANDBOX_WHEELHOUSE/requirements.txt" -d "$SANDBOX_WHEELHOUSE"
```

### 部署时安装一次

在与运行环境兼容的构建镜像中安装依赖，将产物目录随服务交付。普通 `python` 模式可以读取该目录，多个任务可以共享只读文件，适用于资源较少的容器。

```sh
export SANDBOX_PYTHON_PACKAGES="$(mktemp -d)"
chmod 755 "$SANDBOX_PYTHON_PACKAGES"
python3 -m pip install --no-index --only-binary=:all: --require-hashes --no-compile \
  --find-links "$SANDBOX_WHEELHOUSE" -r "$SANDBOX_WHEELHOUSE/requirements.txt" \
  --target "$SANDBOX_PYTHON_PACKAGES"

"$demo_bin" python <<'PYTHON'
from packaging.version import Version
print(Version("2.10") > Version("2.9"))
PYTHON
```

运行结果为 `True`。正式部署时，将包放在工作区之外的镜像目录或管理员维护的只读卷中。Python 按标准库优先的顺序搜索模块。需要在初始化时执行 `.pth` 文件或加载额外动态库的包，还需相应的运行时配置。

### 每次执行时离线安装

将 wheel 与 `requirements.txt` 放在管理员维护的目录中，并将 `SANDBOX_WHEELHOUSE` 指向该目录。Linux 上启动 nsjail 的进程需要能够遍历父目录，并读取 wheel 和锁文件。此模式需要当前解释器可以加载 pip。

```sh
"$demo_bin" python-project <<'PYTHON'
from packaging.version import Version
print(Version("2.10") > Version("2.9"))
PYTHON
```

执行器在私有会话内调用 pip，使用 `--no-index --only-binary=:all: --require-hashes` 从本地安装到 `deps/`，然后执行源码并输出 `True`。缺少 wheel 或哈希不匹配时，执行器会在启动脚本前返回安装错误。会话关闭时一并回收工作区和安装的依赖。[安装实现](../../../script/packages.go)

## 部署参数

命令行示例从环境变量构造 `script.PythonConfig`。使用 Go 库时，直接设置下表中的字段。

| 命令行环境变量 | Go 字段 | 用途 |
| --- | --- | --- |
| `SANDBOX_PYTHON` | `Program` | 受信 Python 可执行文件的绝对路径。Linux 默认使用 `/usr/bin/python3`，macOS 自动查找 Xcode 或 Command Line Tools 的 Python framework。 |
| `SANDBOX_PYTHON_READONLY` | `ReadOnly` | 解释器需要的额外只读路径。命令行在 Linux 和 macOS 上使用冒号分隔，Go API 使用字符串切片。自定义 Python 时按其安装布局授权标准库和动态库。 |
| `SANDBOX_PYTHON_PACKAGES` | `PackagesDir` | 预装依赖的绝对目录，供 `python` 模式读取。 |
| `SANDBOX_WHEELHOUSE` | `Wheelhouse` | 含 wheel 和带哈希的 `requirements.txt` 的受信绝对目录，供 `python-project` 离线安装依赖。 |
| `SANDBOX_PIP_LIBRARY` | `PipLibrary` | 可选。指定含 `pip/__main__.py` 的专用绝对目录，用于安装阶段。默认通过当前解释器的 `-I -m pip` 加载 pip。 |

这些执行模式默认断网。部署方选择解释器和只读授权，子进程使用独立环境。默认并发数为 1，队列容量为 2。每条命令最多执行 15 秒，源码和两路输出合计分别限于 64 KiB。`python-project` 的安装阶段和执行阶段各使用一次命令预算。Linux 部署可通过 cgroup v2 限制 CPU、内存和进程数，并用卷配额限制磁盘。例如，委派相应控制器后，可配置 `sandbox.Limits{CPUPercent: 50, MemoryBytes: 256 << 20, PIDs: 32}`。macOS 后端不支持这些硬配额，取消离线任务时按进程组回收。[平台和资源限制](../../../README.md#平台后端)
