# 执行 Python 或 Shell 源码

`runscript` 的第一个参数选择执行方式，标准输入提供原始脚本。命令将脚本的标准输出和标准错误分别写到对应的输出流，并返回解释器退出码。示例依赖共享的 Go 子包 `github.com/sweetpotato0/go-sandbox/script`。[命令行入口](main.go) · [Python 运行配置](../../../script/python.go)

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

库通过 `error` 返回启动、依赖安装、取消和超时错误。执行完成后，使用 `result.ExitCode` 判断脚本是否成功，使用 `result.Truncated` 检查输出是否完整。服务关闭时应检查 `e.Close()` 返回的错误。`e.Run` 会在返回前回收工作区。若要保留文件供下一段脚本使用，调用 `e.NewSession(ctx)`，通过会话运行多段源码，用 `ReadFile` 读取产物并 `Close`。[跨 Python 与 Shell 的报表示例](../report/main.go)

通过 Go 库运行任务时，`result.Signal` 返回操作系统确认的终止信号编号，正常退出时为 0。例如程序主动 `exit 137` 会得到 `ExitCode=137, Signal=0`。实际收到 SIGKILL 则为 `Signal=9`，原有 `ExitCode` 在 Linux 上为 137，在 macOS 上为 -1。示例 CLI 对两者都返回 shell 约定的 137。超时和取消请先检查 Go 的 `error`。

## 观察执行过程

将 `SANDBOX_TRACE=1` 加在命令前，标准错误会显示宿主工作区、当前阶段、退出状态和清理结果。`python-project` 还会输出安装到的 `deps/` 目录，以及 pip 在安装期间写出的日志。业务结果可以从标准输出单独读取。pip 每次安装的两路输出共用 `MaxOutputBytes` 配额，脚本执行另有相同额度。Go 调用方通过 `Executor.RunWithTrace` 或 `Session.RunWithTrace` 的末尾参数指定用于记录过程的 `io.Writer`。[在线安装 pandas 并观察工作区回收](../../../README.md#查看-pip-安装脚本执行和工作区回收)

一次性运行结束时会回收工作区和其中的依赖。需要读取文件产物或复用依赖时，使用显式会话，在调用 `Close` 前通过 `ReadFile` 取回文件。

## 启动时验证执行环境

在进程开始接收任务前，可以对实际使用的模式调用 `e.Check(ctx, "shell")`、`e.Check(ctx, "python")` 或 `e.Check(ctx, "python-project")`。探针经正常的执行队列运行一个固定短脚本，检查解释器的输出，并在返回前关闭临时会话。如配置了网络白名单，沙箱会启动对应的本地代理；业务目标的可达性由调用该目标的业务请求验证。`python-project` 探针会在临时工作区安装一次锁定依赖，适合部署验收。可用 `context.WithTimeout` 限制探测的排队与执行总时间。

## 直接导入内置库

服务设置 `script.PythonConfig{Builtins: true}` 后，普通 Python 脚本和带项目依赖的脚本都可以导入以下两个模块。命令行示例用环境变量开启。执行时无需联网或安装 pip。

```sh
SANDBOX_PYTHON_BUILTINS=1 "$demo_bin" python <<'PYTHON'
import jmespath
from tabulate import tabulate

jobs = [{"name": "export", "done": True}, {"name": "sync", "done": False}]
names = jmespath.search("[?done].name", jobs)
print(tabulate([[name] for name in names], headers=["Finished"], tablefmt="github"))
PYTHON
```

输出表格包含一行 `export`。开启内置库需要可加载 zlib 的 Python 3.9 或以上版本。[内置包版本和许可证](../../../script/builtinwheels/README.md)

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

### 在工作区首次使用时离线安装

将 wheel 与 `requirements.txt` 放在管理员维护的目录中，并将 `SANDBOX_WHEELHOUSE` 指向该目录。Linux 上启动 nsjail 的进程需要能够遍历父目录，并读取 wheel 和锁文件。此模式需要当前解释器可以加载 pip。

```sh
"$demo_bin" python-project <<'PYTHON'
from packaging.version import Version
print(Version("2.10") > Version("2.9"))
PYTHON
```

执行器在私有会话内调用 pip，使用 `--no-index --only-binary=:all: --require-hashes` 从本地安装到 `deps/`，然后执行源码并输出 `True`。缺少 wheel 或哈希不匹配时，执行器会在启动脚本前返回安装错误。会话关闭时一并回收工作区和安装的依赖。[安装实现](../../../script/packages.go)

每次运行命令行示例或调用 `e.Run` 都会创建新会话。业务服务通过 `e.NewSession(ctx)` 连续运行多段 `python-project` 源码时，成功安装一次即可复用。如果 pip 安装失败，同一会话仍可读回文件；修复依赖后创建新会话重试。内置包默认关闭，启用后，部署方提供的同名包优先。

## 在线安装 pandas，包源由宿主选择

业务在创建执行器时传入 HTTPS 索引地址；地址留空使用公共 PyPI。包索引可能把 wheel 放在另一台文件服务器上。下载站不固定时，`NetworkPolicy{AllowAll: true}` 允许代理连接任意宿主可达的主机和 TCP 端口，包括内网。安装使用 `Python.Index.Network`，执行脚本使用 `Config.Network` 中对应的模式。只配置前者时，模型脚本仍离线。两者都开启时，使用代理的 Python HTTP 客户端可以在脚本运行时访问网络。

```go
egress := sandbox.NetworkPolicy{AllowAll: true}
cfg := script.Config{
    MaxDuration: 3 * time.Minute,
    Python: script.PythonConfig{Index: &script.PackageIndex{
        URL:              os.Getenv("PIP_INDEX_URL"),
        RequirementsFile: requirementsPath, // 宿主服务管理的绝对路径
        Network:          egress,
    }},
    Network: map[string]sandbox.NetworkPolicy{
        "python-project": egress, // 给已安装依赖的脚本开通出站
        "python":         egress,
        "shell":          egress,
    },
}
engine, err := script.New(cfg)
if err != nil {
    return err
}
defer engine.Close()
result, err := engine.Run(ctx, "python-project", source, sandbox.Streams{Stdout: stdout, Stderr: stderr})
```

以下命令从仓库根目录开始，安装 pandas、NumPy 和所需的 wheel，再读取 CSV 并按地区求和。示例版本用于 Python 3.9–3.12；PyPI 和镜像需要提供与目标解释器、架构和系统相容的 wheel。

```sh
cd examples/service
SANDBOX_PIP_ALLOW='*' \
SANDBOX_SCRIPT_ALLOW='*' \
SANDBOX_PIP_REQUIREMENTS="$PWD/runscript/pandas/requirements.txt" \
SANDBOX_MAX_DURATION=3m \
go run ./runscript python-project < runscript/pandas/sample.py
```

预期输出为 `{'east': 35, 'west': 7}`。只给 pip 联网时，省略 `SANDBOX_SCRIPT_ALLOW` 即可。切换包源时设置 `SANDBOX_PIP_INDEX_URL` 为镜像的 HTTPS simple 地址；内部 CA 可通过 `SANDBOX_PIP_CA` 指定 PEM 文件。已知只需公共 PyPI 时，可以设置 `SANDBOX_PIP_ALLOW='pypi.org:443,files.pythonhosted.org:443'`。在线模式支持普通 requirements；需要锁定全部依赖时使用 `RequireHashes: true` 和带 SHA-256 的完整锁文件。

每个新工作区在首次使用 `python-project` 时安装一次，复用同一会话可以复用已安装的 pandas。DNS 和出站 TCP 连接由 Go 服务所在机器发起，容器的网络策略、DNS 与证书信任仍需允许访问所选源。沙箱提供 HTTP 正向代理及 HTTPS CONNECT，原始套接字、UDP 和入站端口沿用平台的隔离策略。

## 工作卷、出口和排队

在业务服务启动时把受信任的工作卷及各脚本模式允许访问的主机交给执行器。例如采用以下配置，指定服务账号拥有的绝对目录，并对 Python 脚本开放一个 HTTPS 目标。

```go
config := script.Config{
    BaseDir: "/var/lib/my-service/sandboxes",
    MaxConcurrent: 1,
    MaxQueued: 2,
    Network: map[string]sandbox.NetworkPolicy{
        "python": {Allow: []string{"api.example.com:443"}},
    },
}
```

预先创建 `BaseDir`，保证其他账号无写权限，使用支持 flock 的本地文件系统。会话工作区与每条命令的临时文件都写入该卷，容量由卷配额约束。新执行器在相同目录启动时会回收已退出实例留下的工作区和命令临时目录。`shell`、`python`、`python-project` 各自使用对应的出口白名单。离线 pip 安装单独执行。macOS 开通网络后，请用 `exec` 运行需要联网的外部命令。[网络策略](../../../README.md#给指定命令开通网络)

`result.QueueDuration` 记录该次调用实际在命令队列中的等待总时间，包括本次发生的依赖安装阶段。直接获得名额的命令返回零。使用 `errors.Is` 区分 `sandbox.ErrQueueFull`（命令队列已满）、`sandbox.ErrSessionCapacity`（工作区已用完）、`sandbox.ErrSessionBusy`（本会话已有操作）。三者均可用 `sandbox.ErrBusy` 匹配。安装在排队期间超时或被取消后，可以用新的 context 在原会话重试。

## 部署参数

命令行示例从环境变量构造 `script.PythonConfig`。使用 Go 库时，直接设置下表中的字段。

| 命令行环境变量 | Go 字段 | 用途 |
| --- | --- | --- |
| `SANDBOX_PIP_INDEX_URL` | `Python.Index.URL` | 运行时选用的 HTTPS simple 索引地址，留空使用公共 PyPI。 |
| `SANDBOX_PIP_REQUIREMENTS` | `Python.Index.RequirementsFile` | 部署方维护的在线安装依赖文件的绝对路径。 |
| `SANDBOX_PIP_ALLOW` | `Python.Index.Network` | 安装阶段可达的主机和端口，逗号分隔。单独的 `*` 允许任意目标。 |
| `SANDBOX_PIP_CA` | `Python.Index.CAFile` | 私有 HTTPS 索引的 PEM CA 文件绝对路径。 |
| `SANDBOX_SCRIPT_ALLOW` | `Config.Network` | 命令行示例的脚本出口，语法同安装白名单，默认离线。 |
| `SANDBOX_MAX_DURATION` | `Config.MaxDuration` | 每条命令的时限，例如 `3m`。 |
| `SANDBOX_TRACE` | `RunWithTrace` 的最后一个参数 | 设为 `1` 将执行过程和实时 pip 日志写到标准错误。 |
| `SANDBOX_PYTHON_BUILTINS` | `Builtins` | 设为 `1` 启用随 Go 库分发的 jmespath 和 tabulate。 |
| `SANDBOX_PYTHON` | `Program` | 受信 Python 可执行文件的绝对路径。Linux 默认使用 `/usr/bin/python3`，macOS 自动查找 Xcode 或 Command Line Tools 的 Python framework。 |
| `SANDBOX_PYTHON_READONLY` | `ReadOnly` | 解释器需要的额外只读路径。命令行在 Linux 和 macOS 上使用冒号分隔，Go API 使用字符串切片。自定义 Python 时按其安装布局授权标准库和动态库。 |
| `SANDBOX_PYTHON_PACKAGES` | `PackagesDir` | 预装依赖的绝对目录，供 `python` 模式读取。 |
| `SANDBOX_WHEELHOUSE` | `Wheelhouse` | 含 wheel 和带哈希的 `requirements.txt` 的受信绝对目录，供 `python-project` 离线安装依赖。 |
| `SANDBOX_PIP_LIBRARY` | `PipLibrary` | 可选。指定含 `pip/__main__.py` 的专用绝对目录，用于安装阶段。默认使用当前解释器在隔离模式下可导入的 pip。 |

这些执行模式默认断网。部署方选择解释器和只读授权，子进程使用独立环境。默认并发数为 1，队列容量为 2。每条命令最多执行 15 秒，源码和两路输出合计分别限于 64 KiB。`python-project` 的安装阶段和执行阶段各使用一次命令预算。Linux 部署可通过 cgroup v2 限制 CPU、内存和进程数，并用卷配额限制磁盘。例如，委派相应控制器后，可配置 `sandbox.Limits{CPUPercent: 50, MemoryBytes: 256 << 20, PIDs: 32}`。macOS 后端不支持这些硬配额，取消离线任务时按进程组回收。[平台和资源限制](../../../README.md#平台后端)
