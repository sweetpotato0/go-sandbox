# go-sandbox

在 Linux 和 macOS 的 Go 服务中执行 Python、POSIX Shell 及预先配置的命令。沙箱限制文件和网络访问，同一执行器内的任务共享并发和排队额度。

## 从另一个 Go 服务导入

需要 Go 1.25 或更新版本。在业务项目的 Go 模块根目录运行以下命令，Go 会将解析到的版本写入项目的 `go.mod`：

```sh
go get github.com/sweetpotato0/go-sandbox@main
```

根包的 Go 包名为 `sandbox`，提供工作区、命令、网络策略及输出流。执行上游传来的 Python 或 Shell 源码时使用 `script` 子包：

```go
import (
    "github.com/sweetpotato0/go-sandbox"
    "github.com/sweetpotato0/go-sandbox/script"
)
```

### 执行固定命令

克隆本仓库后，可以用独立的业务服务示例验证当前宿主的沙箱后端。[独立服务示例](examples/service/main.go)

```sh
cd examples/service
go run .
```

示例创建私有会话，上传输入文件，连续执行两个命令，从工作区读回结果，然后销毁会话。如果服务已经有自己的工作目录，可以直接调用 `Runner.Run`：

```go
runner, err := sandbox.New(sandbox.Config{
    Profiles: map[string]sandbox.Profile{
        "read": {Program: "/bin/cat", Args: []string{"input.txt"}},
    },
})
if err != nil {
    return err
}
defer runner.Close()

result, err := runner.Run(ctx,
    sandbox.Request{Profile: "read", Workspace: workspace},
    sandbox.Streams{Stdout: stdout, Stderr: stderr},
)
```

`Workspace` 是服务已经授权的绝对目录。子进程在此处工作，写入直接保留。分配独立的工作目录可隔离不同任务的文件。宿主应控制这些目录的父目录、工具链和配置。程序从固定 profile 中选择。若 profile 设置 `AllowArgs: true`，调用方可以通过 `Request.Args` 追加逐项传递的参数。对 shell、解释器和编译工具开放参数也会允许执行它们支持的代码。工具链依赖可在 `Profile.ReadOnly` 中显式授权。

## 在 Go 服务中执行 Python 或 Shell 源码

在服务启动时创建一个 `script.Executor` 供各个请求共用。业务服务将执行模式、源码和输出流传入 `Run`。每次调用会获得独立工作区，结束后自动回收。

```go
e, err := script.New(script.Config{})
if err != nil {
    return err
}
defer e.Close()

var stdout, stderr bytes.Buffer
source := "print(sum([2, 3, 5]))"
result, err := e.Run(ctx, "python", source, sandbox.Streams{
    Stdout: &stdout,
    Stderr: &stderr,
})
if err != nil {
    return err
}
if result.ExitCode != 0 {
    return fmt.Errorf("Python 退出码 %d：%s", result.ExitCode, stderr.String())
}
// stdout.String() 为 "10\n"。输出被截断时，result.Truncated 为 true。
```

`shell` 使用 `/bin/sh`。`python` 使用标准库，也可以通过 `PythonConfig.PackagesDir` 读取预装的共享依赖。`python-project` 在每个工作区首次使用时安装项目依赖，支持本地 `PythonConfig.Wheelhouse` 或在线 `PythonConfig.Index`。一个 Go 服务可以共用一个执行器，默认同时运行 1 条命令，允许 2 条排队，每条限时 15 秒。源码上限和两路输出的合计上限各为 64 KiB。

命令行示例从标准输入读取源码，也可以直接重定向已有的脚本文件。

```sh
cd examples/service
printf '%s\n' 'print(sum([2, 3, 5]))' | go run ./runscript python
printf '%s\n' 'echo hello' | go run ./runscript shell
```

[解释器配置、在线或离线安装与部署示例](examples/service/runscript/README.md)

### 在本机 macOS 复用已有的 Python 包

在 Mac 上直接运行 Go 服务时，默认沙箱解释器使用 Xcode 或 Command Line Tools 的 Python。标准库（例如 `json`、`csv`）可以直接导入。对于这个解释器下通过 `pip install --user` 安装的包，用 `/usr/bin/python3 -m site --user-site` 找到宿主包目录，将它作为只读的 `PackagesDir`，以 `python` 模式执行。授权范围包含该目录下的所有包和文件。

下例适用于 pandas 和 NumPy 已经安装在 Apple Python 用户目录的 Mac。从仓库根目录执行，可以看到解释器版本、实际加载路径和计算结果：

```sh
cd examples/service
SANDBOX_PYTHON_PACKAGES="$(/usr/bin/python3 -m site --user-site)" \
SANDBOX_TRACE=1 go run ./runscript python <<'PY'
import sys, sysconfig
from pathlib import Path

# 部分 Mac 的 pandas 依赖 Xcode 自带的 six。把它所在的目录加入搜索路径。
sys.path.append(str(Path(sysconfig.get_path("stdlib")) / "site-packages"))
import pandas as pd

print(sys.version.split()[0], pd.__version__)
print(pd.__file__)
print(pd.Series([2, 3, 5]).sum())
PY
```

脚本应打印宿主 pandas 的路径以及结果 `10`。执行过程无需联网或调用 pip，工作区回收后宿主的包仍然保留。示例中的路径追加只影响 Python 的模块查找范围，Xcode 标准库目录已由默认后端授权只读。依赖都在同一用户目录的包（例如独立安装的 NumPy）可直接导入。

业务服务直接引用 Go 库时，把上面查询到的绝对路径传给 `script.PythonConfig{PackagesDir: packagesDir}`。该目录需要与沙箱解释器版本和 CPU 架构兼容；使用 Homebrew 或虚拟环境中的原生扩展时，先核对两边的 Python。运行在 Docker Desktop 的 Linux 服务应使用镜像内的 Linux 版包。[业务镜像预装示例](#让业务镜像自带-pandas任务离线运行)

### 让业务镜像自带 pandas，任务离线运行

对于每个任务都需要的 pandas、NumPy，可在构建镜像时安装一次。示例 Dockerfile 将完整依赖目录复制到业务镜像的 `/opt/sandbox-python`，保留业务镜像原有的启动命令。将 `my-service:base` 替换为你自己的镜像标签。示例假设该镜像基于 Ubuntu 24.04，含 `/usr/bin/python3`（3.12）、所需系统动态库和可运行的 `nsjail`。构建阶段和运行阶段应使用相同的 Python 次版本、发行版和 CPU 架构，以便加载 pandas、NumPy 的原生扩展。[Dockerfile](examples/service/runscript/pandas/Dockerfile) · [示例 requirements.txt](examples/service/runscript/pandas/requirements.txt)

```sh
# 从仓库根目录构建。新增或升级常用库时，修改 requirements.txt 并重新构建。
docker build --build-arg SERVICE_IMAGE=my-service:base \
  -t my-service:with-pandas examples/service/runscript/pandas
```

服务启动时创建并复用执行器，执行上游源码时选择 **`python`** 模式。下面用脚本打印实际加载的文件，预期位于 `/opt/sandbox-python/pandas/`。此配置默认断网。

```go
engine, err := script.New(script.Config{
    Python: script.PythonConfig{PackagesDir: "/opt/sandbox-python"},
})
if err != nil {
    return err
}
defer engine.Close()

source := "import pandas as pd\nprint(pd.__file__)\nprint(pd.Series([2, 3, 5]).sum())"
result, err := engine.RunWithTrace(ctx, "python", source, sandbox.Streams{
    Stdout: os.Stdout, Stderr: os.Stderr,
}, os.Stderr)
if err != nil {
    return err
}
if result.ExitCode != 0 {
    return fmt.Errorf("脚本退出码 %d", result.ExitCode)
}
```

多个任务共用同一份只读依赖。任务返回时，各自的工作区会被清理，镜像中的包保留。使用示例 CLI 时，设置 `SANDBOX_PYTHON_PACKAGES=/opt/sandbox-python` 并执行 `runscript python` 即可。业务项目直接引用 Go 库时，应显式设置上面的 `PackagesDir` 字段。`python-project` 用于单独安装项目依赖，它的包搜索路径包括会话内的 `deps/` 和已开启的内置库。

### 在线安装 pandas 并执行脚本

下例使用 Python 3.9–3.12 和 pip，从 PyPI 安装 pandas 与 NumPy，然后用 pandas 对订单金额按地区求和。Linux 需要将 `nsjail` 和 `sandbox-net` 放在服务进程的 `PATH` 中。[平台后端](#平台后端)

从克隆后的仓库根目录运行。只给 pip 开通 PyPI 的索引和文件下载域名，脚本离线处理数据：

```sh
cd examples/service
SANDBOX_PIP_REQUIREMENTS="$PWD/runscript/pandas/requirements.txt" \
SANDBOX_PIP_ALLOW='pypi.org:443,files.pythonhosted.org:443' \
SANDBOX_MAX_DURATION=3m \
go run ./runscript python-project < runscript/pandas/sample.py
```

预期输出为 `{'east': 35, 'west': 7}`。要运行自己的源码，可把最后的输入文件换成 `task.py`。[依赖文件](examples/service/runscript/pandas/requirements.txt) · [示例脚本](examples/service/runscript/pandas/sample.py)

当业务在运行时选择镜像，可用 `SANDBOX_PIP_INDEX_URL` 指定镜像的 HTTPS simple 索引地址，留空使用公共 PyPI。若下载站或重定向目标无法预先列举，将上例的 `SANDBOX_PIP_ALLOW` 改为 `'*'` 即可。脚本继续离线处理数据。

如果 pip 和脚本都需要访问任意目标，在 `examples/service` 目录运行以下命令。两个 `'*'` 分别给安装和执行阶段开放出站代理，可连接服务容器或宿主可达的 TCP 目标，包括内网。脚本应使用支持 HTTP 代理或 HTTPS CONNECT 的客户端。

```sh
SANDBOX_PIP_ALLOW='*' SANDBOX_SCRIPT_ALLOW='*' \
SANDBOX_PIP_REQUIREMENTS="$PWD/runscript/pandas/requirements.txt" \
SANDBOX_MAX_DURATION=3m \
go run ./runscript python-project < runscript/pandas/sample.py
```

在业务服务中，`requirementsPath` 是部署方维护的依赖文件的绝对路径，`indexURL` 由服务在运行时选择。

```go
egress := sandbox.NetworkPolicy{AllowAll: true}
cfg := script.Config{
    MaxDuration: 3 * time.Minute,
    Python: script.PythonConfig{
        Index: &script.PackageIndex{
            URL:              indexURL,
            RequirementsFile: requirementsPath,
            Network:          egress,
        },
    },
    Network: map[string]sandbox.NetworkPolicy{
        "python-project": egress,
    },
}
```

只给 pip 联网时，省略上例的 `cfg.Network`。若脚本只访问特定 API，可将 `"python-project"` 的策略设为 `sandbox.NetworkPolicy{Allow: []string{"api.example.com:443"}}`，并填入实际主机和端口。将 `cfg` 传给 `script.New` 后，用 `engine.Run(ctx, "python-project", source, streams)` 执行源码。同一会话内安装成功的依赖可供后续步骤复用。[完整 Go 配置与部署选项](examples/service/runscript/README.md#在线安装-pandas包源由宿主选择)

### 查看 pip 安装、脚本执行和工作区回收

从仓库根目录运行以下命令。终端会实时显示 pip 的下载和安装日志、依赖目录、脚本退出码和清理结果。重定向后的 `result.txt` 只包含脚本的标准输出。

```sh
cd examples/service
SANDBOX_TRACE=1 SANDBOX_PIP_ALLOW='*' \
SANDBOX_PIP_REQUIREMENTS="$PWD/runscript/pandas/requirements.txt" \
SANDBOX_MAX_DURATION=3m \
go run ./runscript python-project < runscript/pandas/sample.py > result.txt
cat result.txt
```

下面是一次实际运行的日志节选，临时路径已简写。最后一行成功后，宿主上的这个目录已删除。

```text
[sandbox] 工作区 …/go-sandbox-sessions-…/<会话ID>
[pip] 安装目录 …/go-sandbox-sessions-…/<会话ID>/deps
Collecting pandas==2.2.3
  Downloading pandas-2.2.3-cp39-cp39-macosx_11_0_arm64.whl (11.3 MB)
…
[sandbox] 执行 python-project
[sandbox] 脚本退出码 0
[sandbox] 已删除工作区 …/go-sandbox-sessions-…/<会话ID>
```

每次运行的日志都会给出**宿主工作区绝对路径**。pip 将 pandas 及其依赖安装到该工作区的 `deps/` 子目录，安装成功后才运行脚本。要从脚本内核实导入路径，可执行 `import pandas; print(pandas.__file__)`，Linux 沙箱内通常显示 `/workspace/deps/pandas/__init__.py`。上例的 `result.txt` 在宿主当前目录，工作区清理后仍可读取，内容为 `{'east': 35, 'west': 7}`。

业务服务可以逐次指定日志写入器。下面的 `engine` 使用上节的 pip 配置，`source` 是上游提供的脚本。

```go
var stdout, stderr bytes.Buffer
result, err := engine.RunWithTrace(ctx, "python-project", source, sandbox.Streams{
    Stdout: &stdout,
    Stderr: &stderr,
}, os.Stderr)
if err != nil {
    return err
}
if result.ExitCode != 0 {
    return fmt.Errorf("脚本退出码 %d：%s", result.ExitCode, stderr.String())
}
```

- **执行一次**用 `engine.Run` 或 `engine.RunWithTrace`。两者都会在返回前尝试删除工作区，安装或脚本失败也会清理。`[sandbox] 已删除工作区` 表示清理成功，随工作区写入的脚本、依赖和产物一起删除。需要长期保留的结果，可从输出流写入业务存储。
- **跨步骤复用**用 `engine.NewSession(ctx)`，再多次调用 `session.RunWithTrace`。同一会话首次成功安装后复用 `deps/`。文件产物用 `session.ReadFile` 导出，再调用 `session.Close()` 并检查错误。会话到期或执行器关闭也会触发回收。清理失败可通过执行器的 `PendingCleanup()` 查看。

### 同一业务任务连续执行 Python 和 Shell

业务服务启动时设置 `script.PythonConfig{Builtins: true}`，两种 Python 模式即可直接导入 `jmespath` 查询 JSON，或导入 `tabulate` 生成表格。这两个纯 Python wheel 共约 54 KiB，随 Go 程序分发，同一个执行器下的会话共享只读副本。执行机需要支持 zlib 的 Python 3.9 或以上版本。[版本、校验值和许可证](script/builtinwheels/README.md)

每个任务用 `e.NewSession(ctx)` 创建会话。先用 `s.WriteFile` 上传输入，再用 `s.Run(ctx, "python", source, streams)` 或 `s.Run(ctx, "shell", source, streams)` 依次执行上游给出的源码。每一步检查 `err` 和 `result.ExitCode`，最后用 `s.ReadFile` 取回产物并调用 `s.Close()`。各步共享工作区文件，每次执行都使用新进程。

订单报表示例从标准输入接收 JSON。Python 筛选已付款订单并生成表格，Shell 添加标题，Go 从同一工作区读回 Markdown。可在仓库根目录运行：

```sh
cd examples/service
printf '%s\n' '[{"id":"A17","paid":true,"total":30},{"id":"B42","paid":false,"total":90}]' | go run ./report
```

输出只包含订单 `A17`。[完整 Go 接入示例](examples/service/report/main.go)

同一会话一次接受一个操作，重叠调用返回 `sandbox.ErrBusy`。`MaxSessions` 可独立限制工作区数量，默认等于命令并发数加排队名额。`MaxLifetime` 默认 15 分钟，从会话创建时计算。`MaxFileBytes` 限制单次传输，默认 8 MiB。执行器使用工作区根目录的 `script` 写入当前源码，`python-project` 使用 `deps/` 存放本会话依赖，请将业务文件写在其他路径。服务退出时调用 `e.Close()` 并检查清理错误。

## 托管一个完整的沙箱会话

服务启动时创建一个 `Runner` 和一个 `Manager`。同一服务内的会话共用执行队列和并发预算。用 `Manager.Create` 为每项业务创建一个空的私有工作区。命令之间保留文件，每次执行都启动新进程。下面假设 `runner` 配置了名为 `read` 的 profile，执行 `/bin/cat input.txt`。

```go
manager, err := sandbox.NewManager(runner, sandbox.ManagerOptions{})
if err != nil {
    return err
}
defer manager.Close()

session, err := manager.Create(ctx)
if err != nil {
    return err
}
defer session.Close()
_, err = session.WriteFile(ctx, "input.txt", strings.NewReader("hello\n"))
if err != nil {
    return err
}
result, err := session.Run(ctx, "read", nil, sandbox.Streams{Stdout: stdout})
if err != nil {
    return err
}
if result.ExitCode != 0 {
    return fmt.Errorf("read exited with code %d", result.ExitCode)
}
```

- **文件**：用 `WriteFile`、`ReadFile` 传输工作区中的相对路径。上传使用同目录临时文件和原子替换，中途失败会保留原文件。传输只接受普通文件，拒绝符号链接、多硬链接和 FIFO。自定义流需要让阻塞的读写能够响应取消。
- **容量**：默认最多 8 个会话，绝对生命周期 15 分钟，单次文件传输上限 8 MiB。同一会话的命令和文件操作串行，重叠调用返回 `ErrBusy`。空闲会话占一个会话名额，只有执行命令才占 runner 的执行名额。总磁盘用量由文件系统或卷的配额限制。
- **关闭**：可通过 `Lookup(id)` 找到本 manager 的活跃会话。到期或 `Close()` 会取消正在执行的操作、等待收尾并删除其工作区。正式服务应检查关闭错误，并先关闭 manager，再关闭 runner。
- 工作区删除失败时，当前会话继续占用名额。管理器复用会话定时器，在 1、2、4 秒后重试。服务可用 `Manager.PendingCleanup()` 或 `script.Executor.PendingCleanup()` 查看各会话 ID、尝试次数和文件系统错误，修复存储后用 `RetryCleanup(id)` 立即重试。
- **重启**：需要自动清理异常退出遗留的工作区时，配置 `ManagerOptions.BaseDir`，指定服务账号拥有、其他账号不可写的现有目录，使用支持 flock 的本地文件系统。启动时检查目录标记和实例锁，只回收已退出实例的工作区。会话 ID 随进程结束失效。若使用默认系统临时目录，正常退出会清理；进程被强制结束后的残留由宿主临时目录清理策略处理。
- **隔离范围**：给 base 目录分配独立位置，放在所有外部任务的可写工作区和额外读授权之外。每个 HTTP bearer 的持有者都能访问服务的全部会话；对多个用户开放时，由上层服务绑定用户与会话 ID 并授权。

## 给指定命令开通网络

在服务端为需要联网的 profile 设置 `Network.Allow`。每项都是精确的 `主机:端口`，可以填域名、IPv4 或带方括号的 IPv6。空列表保持断网。下面的配置允许一个命令读取公共 HTTPS 页面，另一个命令向内网服务提交数据：

```go
runner, err := sandbox.New(sandbox.Config{
    MaxConcurrent: 1,
    MaxDuration:   15 * time.Second,
    Profiles: map[string]sandbox.Profile{
        "fetch": {
            Program: "/usr/bin/curl",
            Args:    []string{"-q", "-fsS", "--max-time", "10", "https://example.com/"},
            Network: sandbox.NetworkPolicy{Allow: []string{"example.com:443"}},
        },
        "submit": {
            Program: "/usr/bin/curl",
            Args:    []string{"-q", "-fsS", "--noproxy", "", "--max-time", "10",
                "--data-binary", "@input.json", "-H", "Content-Type: application/json",
                "http://orders.internal:8080/import"},
            Network: sandbox.NetworkPolicy{Allow: []string{"orders.internal:8080"}},
        },
    },
})
if err != nil {
    return err
}
defer runner.Close()
```

将 `orders.internal:8080` 换成业务服务进程能解析、连接的地址。在已有会话里用 `session.WriteFile` 上传 `input.json`，再用 `session.Run(ctx, "submit", nil, streams)` 提交。容器中白名单里的 `127.0.0.1` 指运行 Go 服务的网络命名空间。

### 五个可运行的例子

从仓库根目录运行。前三个会自己启动本地 HTTP 服务，后两个需要宿主能访问公网并安装 PEM CA 证书包。

```sh
cd examples/service
go run ./network local-get       # 沙箱 GET，本地服务回显
go run ./network local-post      # 沙箱 POST，本地服务收到 hello
go run ./network denied          # 未授权端口返回 403，目标收到 0 次请求
go run ./network https-get       # 校验证书，读取 example.com
go run ./network https-download  # 下载到工作区，然后用 Session.ReadFile 读回
```

HTTP API 使用相同的 profile。调用方只需传 `{"profile":"download"}`，目标和权限由服务启动配置决定。[Go 示例源码](examples/service/network/main.go) · [HTTP 会话与异步任务示例](cmd/sandboxd/README.md#network-profiles)

### 连接与授权如何工作

1. `Runner` 取得并发名额后，为这次联网命令创建有独立凭据的 HTTP 代理，把地址写入子进程的 `http_proxy`、`https_proxy` 及大写变量。每次最多同时处理 16 条客户端连接，任务退出或取消时关闭连接。离线命令和等待执行的命令都不启动代理。
2. macOS Seatbelt 只授权这次代理所在的回环 TCP 端口。联网命令以单进程运行，可以用 `exec` 替换当前程序。依赖子进程的联网工具链需要 Linux 后端。Linux 保留独立网络命名空间，由 `sandbox-net` 在其中监听回环地址，再通过已继承的控制通道把监听描述符交给 Go 服务。业务命令执行前关闭控制通道。目标 DNS 解析和拨号都在运行 Go 服务的网络环境中完成。需要跳过 DNS 搜索后缀时，在请求和授权中使用带末尾点的绝对域名。
3. 普通 HTTP 按请求目的地转发，HTTPS 使用 CONNECT，由客户端校验服务器证书。连接授权粒度是主机和端口，CONNECT 可以向获准端点传输任意 TCP 数据。路径、HTTP 方法和 TLS 隧道里的内容由目标服务控制。跟随跨站重定向时，下一个目的地也要有授权。
4. 使用支持 HTTP 代理的客户端。部分客户端会自动直连回环地址，示例用 `curl --noproxy ''` 强制走代理。客户端若依赖系统钥匙串，可以改用显式 PEM CA 文件，并通过 `Profile.ReadOnly` 授权读取。当前接口支持出站代理访问，入站服务发布和通用 UDP 不在支持范围内。

### 通过脚本接口配置网络与工作卷

在服务启动时创建一个供请求共享的执行器。以下配置只允许 Python 通过代理访问一个 HTTPS 端点，Shell 保持离线，项目安装从部署方准备的 wheelhouse 读取依赖。工作卷的父目录须预先创建、归服务账户所有，其他账户不可写。卷的磁盘配额由部署方配置。

```go
engine, err := script.New(script.Config{
    BaseDir:       workspaceVolume,
    MaxConcurrent: 1,
    MaxQueued:     2,
    Network: map[string]sandbox.NetworkPolicy{
        "python": {Allow: []string{"api.example.com:443"}},
    },
    Python: script.PythonConfig{Builtins: true, Wheelhouse: wheelhouse},
})
```

容器上线前可以执行 `engine.Check(ctx, "python")`。每个任务使用 `engine.Run` 或 `engine.NewSession`；服务退出时调用 `engine.Close()` 并检查清理结果。[脚本配置、完整错误处理与就绪检查](examples/service/runscript/README.md)

## 在小容器内执行 Go 测试

服务端确定受信的工具链路径，例如用 `runtime.GOROOT()` 取得当前服务的工具链目录，或在部署配置中指定它。以下 profile 对包的构建并行度和测试并行度都设为 1：

```go
goTest := sandbox.Profile{
    Program: "/usr/bin/env",
    Args: []string{
        "GOMAXPROCS=1", "GOPROXY=off", "GOSUMDB=off",
        "GOTOOLCHAIN=local", "CGO_ENABLED=0", "GOROOT=" + goRoot,
        filepath.Join(goRoot, "bin", "go"), "test", "-p=1", "-parallel=1", "./...",
    },
    ReadOnly: []string{goRoot},
}
```

新任务的默认缓存随私有临时目录一起回收。带有外部依赖的项目需要提前 vendor 依赖，或配置一个显式授权的只读依赖缓存。

## 资源和错误

| 配置 | 默认值 | 行为 |
|---|---|---|
| MaxConcurrent | 1 | 每个 runner 同时执行的任务数 |
| MaxQueued | 4 | 队满返回 ErrBusy，设为 -1 可关闭等待 |
| MaxDuration | 2 分钟 | 取得执行名额后开始计时，调用者的 context 同时覆盖等待和执行 |
| MaxOutputBytes | 1 MiB | 两路输出共享额度，超限时继续排空并设置 Result.Truncated |
| Limits | 未设置 | 可在 Linux 请求 MemoryBytes、CPUPercent 和 PIDs 硬上限 |

`Result.QueueDuration` 记录这次调用在执行队列里的实际等待时间，项目依赖安装与运行脚本的等待时间相加。用 `errors.Is` 区分 `ErrQueueFull`（执行队列已满）、`ErrSessionCapacity`（工作区名额已满）和 `ErrSessionBusy`（当前会话有操作在进行）。三个错误都匹配 `ErrBusy`。

用 `errors.Is` 区分 `ErrBusy`、`ErrClosed`、`context.Canceled` 和 `context.DeadlineExceeded`。进程退出后读取 `Result.ExitCode`，启动或后端故障通过 `error` 返回。两个输出 writer 的写入会串行执行，调用方应使用能及时返回的 writer。

同一 runner 的并发额度覆盖所有使用它的 goroutine。容器里有多个业务进程时，应在部署层计算总额度。Linux 上 100 个 CPU 百分点表示一核；从单并发开始，再根据代表性任务的 CPU 和峰值内存调整。工作区及临时文件使用宿主磁盘，磁盘容量由部署侧的卷配额控制。

## 平台后端

- **macOS** 使用系统的 `/usr/bin/sandbox-exec` 和默认拒绝的 Seatbelt profile。系统运行库、授权工作区、私有临时目录和显式读路径按策略可见，默认禁止网络连接。取消会终止任务所在进程组；自行离开该组的进程不在这项回收保证内。配置硬资源上限会返回 `ErrUnsupportedLimit`。Apple 已将此启动器标记为弃用。
- **Linux** 需要在受信 PATH 中安装 `nsjail`，宿主允许建立用户、PID、网络和挂载命名空间。工作目录挂载在 `/workspace`，私有临时目录在 `/tmp`；跨平台命令应使用工作目录相对路径。受限容器可能在启动第一个任务时拒绝创建命名空间。每任务硬配额需要宿主委派相应的 cgroup v2 控制器，可用服务环境变量 `SANDBOX_CGROUP_ROOT` 指向已经启用这些控制器的可写委派目录。当前 Linux 后端支持 amd64 和 arm64。
- **Linux 联网部署** 还需在 Linux 上从仓库根目录执行 `CGO_ENABLED=0 go install ./cmd/sandbox-net`，把该程序所在目录加入服务进程的受信 `PATH`。将它与 `nsjail` 放在部署方控制、所有沙箱工作区之外的位置。缺少辅助程序时联网任务启动失败。容器继续沿用外层网络路由、DNS 和资源限额。
- 两端都使用独立的子进程环境。主服务持有的环境变量不会整份传入。通过固定 profile 授权的程序、工具链和工作区属于部署方选择的信任范围。

需要远程提交时，可启动使用同一个 Runner 的 [HTTP 服务](cmd/sandboxd/README.md)。直接导入库时只需根包。

## 验证

快速运行两个模块的测试和静态检查：

```sh
go test -race ./... && go vet ./...
(cd examples/service && go test -race ./... && go vet ./...)
```

完整门禁在相同版本的源码上分别从 macOS 和 Linux 采集。两台机器各运行一条采集命令，把生成的两个 JSON 放在同一台机器，再运行检查。GitHub Actions 对每次推送和拉取请求执行同样的检查。[工作流](.github/workflows/coverage.yml)

```sh
# macOS
python3 tools/coverage_gate.py collect --race darwin.json
# Linux
python3 tools/coverage_gate.py collect --race linux.json
# 收齐两份报告后
python3 tools/coverage_gate.py check darwin.json linux.json
```

门禁核算两个模块在 Linux 与 macOS 构建中所有被 Go 插桩的生产语句。共享语句按源码位置计一次，平台文件分别计入；每条语句至少实际执行一次才通过。测试、命令行启动、非零退出及子进程故障测试的原始计数均参与汇总。有遗漏时输出文件、源码位置和语句数。测试覆盖率描述已执行的代码范围，功能行为由断言验证。

Linux 验证使用 Go 1.26.3、nsjail 3.4、静态编译的 `sandbox-net`、`curl`、带 pip 的 Python 及 strace。隔离测试需要在允许创建命名空间的 Linux 环境运行；专用 cgroup v2 委派目录通过 `SANDBOX_TEST_CGROUP_ROOT` 指定。存储故障用例在独立测试进程中运行，需要具备跟踪其系统调用的权限。macOS 需要 Seatbelt、Xcode 或命令行工具提供的 Python 与 clang。

### 两核 Linux 的 Python 依赖开销

在 Ubuntu arm64 虚拟机上通过 CPU 亲和性限定两个逻辑核，执行器并发数为 1。三个基准使用相同的 `tabulate 0.9.0` 和同一条导入语句，各运行 7 次。每组独立启动测试进程。

| 模式 | 单次耗时中位数 | 子进程最大 RSS |
|---|---:|---:|
| 内置 wheel，独立工作区 | 79 ms | 16 MiB |
| 新会话离线 pip 安装并运行 | 598 ms | 41 MiB |
| 复用已安装的会话 | 72 ms | 41 MiB |

内存读数为整组测试的子进程高水位，复用组也包含首次 pip 安装。它不代表整台容器的总内存。常用包可选内置库或部署时预装；同一任务多次使用项目依赖时，共享会话可省去重复安装。基准命令在仓库根目录运行，按部署环境准备与离线测试相同的 pip。

```sh
for mode in builtin fresh session; do
  go test ./script -run '^$' -bench "^BenchmarkDependency$/^${mode}$" -benchtime=7x
done
```
